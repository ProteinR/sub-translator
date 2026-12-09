package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Журнал на сервер (apps service владельца, https://dist.memruk.dev, приложение
// loka-translator; контракт — docs/APPS_API.md сервиса, `POST /v2/{app}/logs`).
//
// Уходит весь журнал, включая отладочные строки: проблемы бывают и без ошибок
// (прогон «завершён», а часть строк не собрана), и разбирать их надо по шагам.
// Сервер хранит логи Loka 3 дня.
//
//   - Каждая строка — событие в очереди; очередь лежит в data/logs/outbox.jsonl
//     (до remoteMaxOutbox, старые выпадают), пока сервер её не примет.
//   - Пачки ≤ 200 событий, gzip, не чаще раза в remoteMinGap (сервер отвечает 429
//     чаще 10 с); после ошибки — через ~3 с.
//   - Без кода доступа ничего не копится и не уходит. 401 — код отозван: ждём новый.
//   - Секреты вырезаются здесь (secrets.Redact), сервер вырезает ещё раз.

const (
	remoteLogsURL     = "https://dist.memruk.dev/v2/loka-translator/logs"
	remoteMaxBatch    = 200
	remoteMaxBatchB   = 200_000 // несжатый JSON: с запасом до лимита сервера 256 KiB
	remoteMaxOutbox   = 4 << 20
	remoteMaxMessage  = 2000
	remoteMaxDetail   = 1000
	remoteMaxDetails  = 7000 // сервер режет details больше 8 KiB целиком
	remoteSendEvery   = 15 * time.Second
	remoteMinGap      = 11 * time.Second
	remoteErrorDelay  = 3 * time.Second
	remotePreCodeKeep = 300 // строки до загрузки настроек (версия, старт) — в памяти
)

type remoteEvent struct {
	OccurredAt string            `json:"occurredAt"`
	Level      string            `json:"level"`
	Component  string            `json:"component"`
	Message    string            `json:"message"`
	Details    map[string]string `json:"details,omitempty"`
}

type remoteLog struct {
	mu          sync.Mutex
	url         string
	outbox      string // "" — только в памяти
	client      *http.Client
	code        string
	codeKnown   bool // SetCode уже вызывался (настройки загружены)
	rejected    bool // сервер ответил 401 на этот код
	queue       []remoteEvent
	sizes       []int
	bytes       int
	nextAllowed time.Time
	minGap      time.Duration
	session     string
	kick        chan struct{}
	now         func() time.Time
}

var remote = newRemoteLog(remoteLogsURL, filepath.Join(logsDir, "outbox.jsonl"))

func newRemoteLog(url, outbox string) *remoteLog {
	if v := os.Getenv("LOKA_LOGS_URL"); v != "" {
		url = v
	}
	r := &remoteLog{url: url, outbox: outbox, client: &http.Client{Timeout: 30 * time.Second},
		minGap: remoteMinGap, kick: make(chan struct{}, 1), now: time.Now}
	r.session = r.now().Format("2006-01-02 15:04:05")
	return r
}

// SetCode — код доступа из настроек (при запуске и при каждом сохранении).
func (r *remoteLog) SetCode(code string) {
	code = strings.TrimSpace(code)
	r.mu.Lock()
	defer r.mu.Unlock()
	first := !r.codeKnown
	r.codeKnown = true
	if code == r.code && !first {
		return
	}
	r.code, r.rejected = code, false
	if code == "" {
		r.queue, r.sizes, r.bytes = nil, nil, 0
		r.writeOutboxLocked()
		return
	}
	if first {
		// Строки, записанные до загрузки настроек, — после сохранённой очереди.
		pending := r.queue
		r.queue, r.sizes, r.bytes = nil, nil, 0
		r.loadOutboxLocked()
		for _, e := range pending {
			r.appendLocked(e, true)
		}
	}
	r.nextAllowed = time.Time{}
	r.kickLocked()
}

// Add ставит строку журнала в очередь.
func (r *remoteLog) Add(level slog.Level, t time.Time, msg string, attrs map[string]string) {
	e := remoteEvent{OccurredAt: t.UTC().Format(time.RFC3339Nano), Level: "info", Component: "app",
		Message: truncateRunes(secrets.Redact(msg), remoteMaxMessage)}
	switch {
	case level >= slog.LevelError:
		e.Level = "error"
	case level >= slog.LevelWarn:
		e.Level = "warning"
	case level < slog.LevelInfo:
		e.Component = "debug"
	}
	if e.Message == "" {
		e.Message = "(пусто)"
	}
	e.Details = map[string]string{"session": r.session}
	total := 0
	for k, v := range attrs {
		v = truncateRunes(secrets.Redact(v), remoteMaxDetail)
		if total += len(k) + len(v); total > remoteMaxDetails {
			e.Details["truncated"] = "true"
			break
		}
		e.Details[k] = v
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case !r.codeKnown:
		r.appendLocked(e, false)
		if len(r.queue) > remotePreCodeKeep {
			r.dropFirstLocked(len(r.queue) - remotePreCodeKeep)
		}
		return
	case r.code == "":
		return
	}
	r.appendLocked(e, true)
	if e.Level == "error" {
		go func() {
			time.Sleep(remoteErrorDelay)
			r.mu.Lock()
			r.kickLocked()
			r.mu.Unlock()
		}()
	}
}

func (r *remoteLog) appendLocked(e remoteEvent, persist bool) {
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	r.queue = append(r.queue, e)
	r.sizes = append(r.sizes, len(line)+1)
	r.bytes += len(line) + 1
	if r.bytes > remoteMaxOutbox {
		n := 0
		for b := r.bytes; b > remoteMaxOutbox && n < len(r.queue); n++ {
			b -= r.sizes[n]
		}
		r.dropFirstLocked(n)
		if persist {
			r.writeOutboxLocked()
		}
		return
	}
	if persist && r.outbox != "" {
		if f, err := os.OpenFile(r.outbox, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
}

func (r *remoteLog) dropFirstLocked(n int) {
	for _, s := range r.sizes[:n] {
		r.bytes -= s
	}
	r.queue = append([]remoteEvent(nil), r.queue[n:]...)
	r.sizes = append([]int(nil), r.sizes[n:]...)
}

func (r *remoteLog) kickLocked() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Run отправляет очередь, пока жив ctx.
func (r *remoteLog) Run(ctx context.Context) {
	t := time.NewTicker(remoteSendEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.kick:
		}
		for {
			st, more := r.flush(ctx)
			if st == http.StatusUnauthorized {
				slog.Warn("⚠️ Сервер журналов не принял код доступа: проверьте его в настройках")
			}
			if !more || st < 200 || st >= 300 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(r.minGap):
			}
		}
	}
}

// flush отправляет одну пачку, если можно. Возвращает HTTP-статус (0 — не отправлялось
// или сеть недоступна) и остались ли события в очереди.
func (r *remoteLog) flush(ctx context.Context) (int, bool) {
	r.mu.Lock()
	if r.code == "" || r.rejected || len(r.queue) == 0 || r.now().Before(r.nextAllowed) {
		more := len(r.queue) > 0
		r.mu.Unlock()
		return 0, more
	}
	n, size := 0, 0
	for n < len(r.queue) && n < remoteMaxBatch && (n == 0 || size+r.sizes[n] <= remoteMaxBatchB) {
		size += r.sizes[n]
		n++
	}
	batch := append([]remoteEvent(nil), r.queue[:n]...)
	code := r.code
	r.nextAllowed = r.now().Add(r.minGap)
	r.mu.Unlock()

	status, retryAfter := r.post(ctx, code, batch)

	r.mu.Lock()
	defer r.mu.Unlock()
	if code != r.code {
		return status, len(r.queue) > 0 // код сменили, пока шёл запрос
	}
	switch {
	case status >= 200 && status < 300, status == 400, status == 413, status == 422:
		// 400/413/422: эту пачку сервер не примет никогда — не повторяем вечно.
		r.dropFirstLocked(min(n, len(r.queue)))
		r.writeOutboxLocked()
	case status == http.StatusTooManyRequests:
		r.nextAllowed = r.now().Add(max(retryAfter, time.Second))
	case status == http.StatusUnauthorized:
		r.rejected = true
	default: // сеть, 5xx — повтор позже
		r.nextAllowed = r.now().Add(remoteSendEvery)
	}
	return status, len(r.queue) > 0
}

func (r *remoteLog) post(ctx context.Context, code string, batch []remoteEvent) (int, time.Duration) {
	body, err := json.Marshal(map[string]any{"events": batch})
	if err != nil {
		return 400, 0
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(body)
	_ = w.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, &gz)
	if err != nil {
		return 0, 0
	}
	req.Header.Set("Authorization", "Bearer "+code)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("X-App-Version", AppVersion)
	req.Header.Set("X-OS-Version", osVersionOnce())
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	var retry time.Duration
	if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil {
		retry = time.Duration(s) * time.Second
	}
	return resp.StatusCode, retry
}

// Status — для панели: задан ли код, принимает ли его сервер, сколько ждёт отправки.
func (r *remoteLog) Status() (configured, rejected bool, pending int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.code != "", r.rejected, len(r.queue)
}

func (r *remoteLog) loadOutboxLocked() {
	if r.outbox == "" {
		return
	}
	f, err := os.Open(r.outbox)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e remoteEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Message != "" {
			r.appendLocked(e, false)
		}
	}
}

func (r *remoteLog) writeOutboxLocked() {
	if r.outbox == "" {
		return
	}
	if len(r.queue) == 0 {
		_ = os.Remove(r.outbox)
		return
	}
	var buf bytes.Buffer
	for _, e := range r.queue {
		if line, err := json.Marshal(e); err == nil {
			buf.Write(line)
			buf.WriteByte('\n')
		}
	}
	_ = os.MkdirAll(filepath.Dir(r.outbox), 0o755)
	_ = writeFileAtomic(r.outbox, buf.Bytes(), 0o600)
}

var osVersionOnce = sync.OnceValue(macOSVersion)

func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// attrMap — атрибуты строки журнала для Details.
func attrMap(attrs []slog.Attr, r slog.Record) map[string]string {
	m := map[string]string{}
	add := func(a slog.Attr) bool {
		m[a.Key] = fmt.Sprint(a.Value.Any())
		return true
	}
	for _, a := range attrs {
		add(a)
	}
	r.Attrs(add)
	return m
}
