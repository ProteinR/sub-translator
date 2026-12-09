# Loka Translator — guide for agents

Translates subtitle/script strings in Lokalise projects with the Anthropic API (Claude). Made for
Kristina's Lokalise translation orders. UI and logs are in Russian.

## How it works
- One macOS app window (`Loka Translator.app`, bundle id `com.proteinr.loka-translator`): the
  "Панель" tab is the control panel served by the Go server on `127.0.0.1:8080`, plus one
  WKWebView tab per worker thread. No Playwright/Chromium.
- Go ↔ page bridge: `webkit_darwin.m/.go` (Cocoa window, `callAsyncJavaScript`), `browser.go`
  (`browserTab.Call(op, args)` runs `window.__loka[op]` from `lokalise.js`).
- `lokalise.js` — everything that touches Lokalise DOM: scan rows (`.row-key[data-id]`,
  `.key-translation[data-is-base]`), scroll the document, open a cell, write via the CodeMirror 5
  API (`.CodeMirror`.CodeMirror.setValue), click `button.save.btn-primary`, confirm the saved
  `data-lokalise-editor-value`. Bump `VERSION` there when changing it.
- `lokalise.go` — collection, retries, batching pipeline; `anthropic.go` — API client; `runner.go`
  — run orchestration; `server.go` — HTTP API; `updater.go` — GitHub Releases updates.
- Data: `~/Library/Application Support/Loka Translator/data` for the bundled app (config with the
  API key, `tm.jsonl`, logs). Never print or commit config files.
- Telegram: one message per run (`board.go`): the list of projects ⬜ → 🔄 N/M → ✅/❌, edited at
  most every 3 s and finished with the outcome (done, stopped, budget), with cost and tokens. No
  per-project messages. If any project failed, the log archive is sent right away as a reply to it.
- After inserting, `verifyAndRefill` scrolls the project again and compares every inserted cell with
  the model's translation; empty or different cells are inserted again (`verifyRounds`), then the
  project fails with the list of cells. `verify_test.go` has a fake Lokalise page for such tests.
- Logs: the panel shows Info and above; the file `data/logs/<date>/<time>.log` also gets Debug lines
  (marked `·`): every scanned row with each target cell's state, scroll steps, every inserted cell,
  rejected translations, Lokalise page JS errors. `[N]` is the worker thread. Use `logOf(ctx)` in
  code that runs per project. «Отправить логи» in the panel (`logsend.go`) zips logs and error
  snapshots for the last hours (keys masked, scripts stripped) and sends them to the Telegram chat
  from the settings, or saves to Downloads.

- Server journal (`remotelog.go`, since 3.7.0): with an access code in the settings (`logsCode`,
  issued in Hub → Приложения → Loka Translator) every log line, Debug included, goes to the
  owner's apps service (`https://dist.memruk.dev/v2/loka-translator/logs`, server
  `~/development/services/amzn-tester-dist`, kept 3 days). Queue in `data/logs/outbox.jsonl`,
  batches of ≤ 200 every ≥ 11 s, secrets cut out before sending; 401 = code revoked.
  `LOKA_LOGS_URL` points it at a local server. Read a run there before asking for an archive.

## Working on it
- Tests: `cd src && go vet ./... && go test ./...`.
- Run: `src/build-app.sh <dir>` and open the app. `LOKA_DEBUG=1` adds `POST /api/debug/eval`
  (`{"tab":1,"url":…}` / `{"tab":1,"js":"return window.__loka.state()"}`, header
  `X-Loka-Request: 1`) to inspect a live Lokalise page; right-click → Inspect Element also works.
- Writing into a real Lokalise project changes a client's data: only when the owner asks.
- Release: `scripts/release.sh X.Y.Z "notes"` from a clean, pushed `main` (tests, version bump,
  universal build, tag, `gh release`). Installed apps offer the update with one button.
