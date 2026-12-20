# Harnest Shared Wire Contract & Conformance Harness

Executable, black-box conformance suite verifying HTTP, SSE, WebSocket (`/live`), A2A, AG-UI, OpenAPI, Playground, continuation, session, asset, feedback, durability, and limit behavior against the pure-Go Harnest `loop` engine or an external `url`.

## Layout

- `contracts/fakellm` — Scripted, deterministic OpenAI-compatible server.
- `contracts/cmd/fakellmd` — Standalone CLI wrapper around `fakellm`.
- `contracts/engine` — Engine launcher/attacher that copies fixtures to a temp dir, reserves a free loopback port, launches `harnest serve`, waits for `/healthz`, discovers `/agent` capabilities, and tears down cleanly.
- `contracts/fixtures/loop/` — Zero-code Go loop agent fixtures (`core`, `no-openapi`).
- `contracts/wire/` — Black-box conformance tests (`TestWIRE001_*` through `TestWIRE031_*`).
- `contracts/cmd/report` — Runs `go test -json ./contracts/wire` and writes `contracts/RESULTS.md`.

## Running the Suite

```bash
# Go native loop engine (default)
HARNEST_CONTRACT_CLI=/path/to/harnest \
go test -v -count=1 ./contracts/wire

# Already-running server URL
HARNEST_CONTRACT_ENGINE=url \
HARNEST_CONTRACT_URL=http://127.0.0.1:1907 \
go test -v -count=1 ./contracts/wire

# Regenerate RESULTS.md
go run ./contracts/cmd/report --cli /path/to/harnest --out contracts/RESULTS.md
```

## Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `HARNEST_CONTRACT_ENGINE` | `loop` | Engine selector: `loop` or `url`. |
| `HARNEST_CONTRACT_CLI` | `harnest` on `PATH` | Path to the `harnest` CLI binary used to launch fixtures. |
| `HARNEST_CONTRACT_URL` | *(required when `engine=url`)* | Base URL of a pre-started Harnest server. |
