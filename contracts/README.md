# Harnest Shared Wire Contract & Conformance Harness

Executable, black-box conformance suite verifying HTTP, SSE, WebSocket (`/live`), A2A, AG-UI, OpenAPI, Playground, continuation, session, asset, feedback, durability, and limit behavior against any Harnest engine (`python` v0.5.1, Go `loop`, or an external `url`).

## Layout

- `contracts/fakellm` — Scripted, deterministic OpenAI-compatible server (`POST /v1/chat/completions`, streaming SSE + non-streaming, tool calls including parallel calls, usage, error injection, turn-index and predicate matching, request recording).
- `contracts/cmd/fakellmd` — Standalone CLI wrapper around `fakellm` for manual debugging.
- `contracts/engine` — Engine launcher/attacher that copies fixtures to a temp dir, reserves a free loopback port, launches `harnest serve`, waits for `/healthz`, discovers `/agent` capabilities, and tears down cleanly.
- `contracts/fixtures/python/` — Minimal v0.5.1 managed ADK agent fixtures (`core`, `no-openapi`).
- `contracts/fixtures/loop/` — Minimal zero-code Go loop agent fixtures (`core`, `no-openapi`) with explicit `spec.framework.name: harnest`.
- `contracts/wire/` — Black-box conformance tests (`TestWIRE001_*` through `TestWIRE031_*`), citing the v0.5.1 Python source file each test guards.
- `contracts/cmd/report` — Runs `go test -json ./contracts/wire` across engines and writes `contracts/RESULTS.md`.
- `contracts/RESULTS.md` — Generated pass/fail/skip matrix and failure classifications (`loop-bug`, `loop-missing`, `contract-ambiguity`).

## Running the Suite

```bash
# Python engine (default)
HARNEST_CONTRACT_ENGINE=python \
HARNEST_CONTRACT_CLI=/path/to/harnest \
HARNEST_CONTRACT_PYTHON=.venv/bin/python \
go test -v -count=1 ./contracts/wire

# Go native loop engine (beta)
HARNEST_CONTRACT_ENGINE=loop \
HARNEST_CONTRACT_CLI=/path/to/harnest \
go test -v -count=1 ./contracts/wire

# Already-running server URL
HARNEST_CONTRACT_ENGINE=url \
HARNEST_CONTRACT_URL=http://127.0.0.1:1907 \
go test -v -count=1 ./contracts/wire

# Regenerate RESULTS.md for both engines
go run ./contracts/cmd/report \
  --cli /path/to/harnest \
  --python .venv/bin/python \
  --out contracts/RESULTS.md
```

## Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `HARNEST_CONTRACT_ENGINE` | `python` | Engine selector: `python`, `loop`, or `url`. |
| `HARNEST_CONTRACT_CLI` | `harnest` on `PATH` | Path to the `harnest` CLI binary used to launch fixtures. |
| `HARNEST_CONTRACT_PYTHON` | `<repo>/.venv/bin/python` | Python executable passed to `--python` for `python` engine runs. |
| `HARNEST_CONTRACT_URL` | *(required when `engine=url`)* | Base URL of a pre-started Harnest server. |

## Fixture Conventions

- Every fixture lives under `contracts/fixtures/<engine>/<name>/`.
- Fixtures are copied to a temporary directory before boot so SQLite databases, logs, and `.harnest/` build artifacts never dirty the repository.
- Do not hardcode `OPENAI_BASE_URL` in fixture `config.yaml` files; `engine.Start` injects `OPENAI_BASE_URL`, `OPENAI_API_BASE`, `OPENAI_API_KEY`, and `OPENAI_MODEL` pointing at the active `fakellm.Server`.
- Loop fixtures declare `spec.framework.name: harnest` explicitly and use Go unit files (`tools/*.go`, `tasks/*.go`) so they do not depend on Python tooling.

## Exported API

### `contracts/fakellm`
- `Start(script Script) *Server` — launches a scripted `httptest.Server`.
- `(*Server).URL() string` — returns `http://127.0.0.1:<port>/v1`.
- `(*Server).Requests() []Request` — returns recorded chat-completions requests in arrival order.
- `(*Server).SetScript(script Script)` / `(*Server).Reset()` / `(*Server).Close()`
- `(*Server).WaitForRequests(n int, timeout time.Duration) bool`
- Helpers: `Text`, `Sequence`, `Reply`, `Call`, `Fail`, `WhenUser`, `WhenToolResult`.

### `contracts/engine`
- `Start(t testing.TB, spec Spec) *Engine` — starts or attaches to an engine and registers cleanup.
- `Selected() string` — returns the effective engine name from `HARNEST_CONTRACT_ENGINE`.
- `(*Engine).URL(path string) string` — joins a route path onto `BaseURL`.
- `(*Engine).Logs() string` — returns captured subprocess stdout/stderr.
- `Capabilities` — flags discovered from `GET /agent` (`Framework`, `Mode`, `Endpoints`, `A2A`, `AGUI`, `Live`, `OpenAPI`, `Assets`, `Feedback`, `OnlineEval`).

## Checks

```bash
go vet ./contracts/...
go tool gocyclo -over 10 ./contracts/...
```
