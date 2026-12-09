package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type logsServer struct {
	mu      sync.Mutex
	batches [][]remoteEvent
	auth    []string
	status  int
}

func (s *logsServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("not gzip: %v", err)
			return
		}
		var body struct{ Events []remoteEvent }
		if err := json.NewDecoder(gz).Decode(&body); err != nil {
			t.Errorf("bad json: %v", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		if s.status != 0 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(s.status)
			return
		}
		s.batches = append(s.batches, body.Events)
		w.WriteHeader(http.StatusAccepted)
	}
}

func testRemote(t *testing.T, url string) *remoteLog {
	r := newRemoteLog(url, filepath.Join(t.TempDir(), "outbox.jsonl"))
	r.minGap = 0
	return r
}

func TestRemoteLogSendsEveryLevelWithDetails(t *testing.T) {
	ls := &logsServer{}
	srv := httptest.NewServer(ls.handler(t))
	defer srv.Close()
	r := testRemote(t, srv.URL)

	h := &CustomHandler{ui: &strings.Builder{}, mu: &sync.Mutex{}, remote: r}
	log := slog.New(h).With(tabKey, 1)
	log.Info("🚀 до загрузки настроек") // хранится в памяти до SetCode
	r.SetCode("AT-AAAA-BBBB-CCCC")
	log.Debug("шаг прокрутки", "top", 4800, "max", 9289)
	log.Warn("🔁 Повтор")
	log.Error("❌ Ошибка обработки", "file", "a.docx")

	if st, _ := r.flush(context.Background()); st != http.StatusAccepted {
		t.Fatalf("flush status %d", st)
	}
	if len(ls.batches) != 1 || len(ls.batches[0]) != 4 {
		t.Fatalf("batches: %+v", ls.batches)
	}
	got := ls.batches[0]
	if got[0].Message != "🚀 до загрузки настроек" || got[1].Component != "debug" || got[1].Level != "info" ||
		got[1].Details["top"] != "4800" || got[1].Details["tab"] != "1" || got[1].Details["session"] == "" ||
		got[2].Level != "warning" || got[3].Level != "error" || got[3].Details["file"] != "a.docx" {
		t.Fatalf("events: %+v", got)
	}
	if ls.auth[0] != "Bearer AT-AAAA-BBBB-CCCC" {
		t.Fatalf("auth %q", ls.auth[0])
	}
	if _, _, pending := r.Status(); pending != 0 {
		t.Fatalf("pending %d after 202", pending)
	}
	if _, err := os.Stat(r.outbox); !os.IsNotExist(err) {
		t.Fatalf("outbox left after send: %v", err)
	}
}

func TestRemoteLogKeepsQueueAcrossRestartAndOnErrors(t *testing.T) {
	ls := &logsServer{status: http.StatusTooManyRequests}
	srv := httptest.NewServer(ls.handler(t))
	defer srv.Close()
	r := testRemote(t, srv.URL)
	r.SetCode("AT-AAAA-BBBB-CCCC")
	r.Add(slog.LevelInfo, time.Now(), "строка", map[string]string{"id": "1"})
	r.Add(slog.LevelInfo, time.Now(), "строка", map[string]string{"id": "2"})

	if st, _ := r.flush(context.Background()); st != http.StatusTooManyRequests {
		t.Fatalf("status %d", st)
	}
	if st, more := r.flush(context.Background()); st != 0 || !more {
		t.Fatalf("429 must wait for Retry-After: st=%d more=%v", st, more)
	}

	// Перезапуск приложения: очередь читается из outbox.
	r2 := newRemoteLog(srv.URL, r.outbox)
	r2.minGap = 0
	r2.SetCode("AT-AAAA-BBBB-CCCC")
	if _, _, pending := r2.Status(); pending != 2 {
		t.Fatalf("pending after restart: %d", pending)
	}

	ls.status = http.StatusUnauthorized
	r2.flush(context.Background())
	if _, rejected, pending := r2.Status(); !rejected || pending != 2 {
		t.Fatalf("401: rejected=%v pending=%d", rejected, pending)
	}
	ls.status = 0
	r2.SetCode("AT-DDDD-EEEE-FFFF") // новый код — снова отправляем
	if st, _ := r2.flush(context.Background()); st != http.StatusAccepted || len(ls.batches) != 1 || len(ls.batches[0]) != 2 {
		t.Fatalf("after new code: st=%d batches=%+v", st, ls.batches)
	}
}

func TestRemoteLogWithoutCodeKeepsNothing(t *testing.T) {
	r := testRemote(t, "http://127.0.0.1:1")
	r.SetCode("")
	r.Add(slog.LevelError, time.Now(), "ошибка", nil)
	if _, _, pending := r.Status(); pending != 0 {
		t.Fatalf("pending %d without code", pending)
	}
	if _, err := os.Stat(r.outbox); !os.IsNotExist(err) {
		t.Fatal("outbox written without code")
	}
}

func TestRemoteLogRedactsSecretsAndBatches(t *testing.T) {
	ls := &logsServer{}
	srv := httptest.NewServer(ls.handler(t))
	defer srv.Close()
	r := testRemote(t, srv.URL)
	r.SetCode("AT-AAAA-BBBB-CCCC")
	secrets.Set("sk-ant-secret-key-1234567890")
	defer secrets.Set()
	for i := 0; i < remoteMaxBatch+5; i++ {
		r.Add(slog.LevelDebug, time.Now(), "ключ sk-ant-secret-key-1234567890", map[string]string{"key": "sk-ant-secret-key-1234567890"})
	}
	r.flush(context.Background())
	r.flush(context.Background())
	if len(ls.batches) != 2 || len(ls.batches[0]) != remoteMaxBatch || len(ls.batches[1]) != 5 {
		t.Fatalf("batches: %d", len(ls.batches))
	}
	raw, _ := json.Marshal(ls.batches)
	if strings.Contains(string(raw), "secret-key-12345") {
		t.Fatal("secret sent to the server")
	}
}
