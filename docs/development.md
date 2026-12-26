# Harnest development standards

These rules apply to the pure-Go Harnest CLI, compiler, loop runtime, Harnest
Studio, and polyglot unit SDKs.

## Design and implementation

- Keep cyclomatic complexity at 10 or below for every Go function and method
  (`go tool gocyclo -over 10 cmd engine internal schemas`).
- Keep one source of truth for shared behavior. Separate domain policy from I/O,
  process, network, database, and serialization concerns.
- Give every Go source file a doc comment directly above its `package` clause
  whose first sentence says what the file owns.
- Add a concise comment to every new or modified function (including test
  helpers) and to every new or modified decision-logic statement explaining
  intent, rationale, or invariants.
- Emit privacy-safe OTEL audit telemetry for durable user- or agent-triggered
  runtime mutations without logging prompts, payloads, results, or credentials.

## Playground and Studio controls

- Use native `select` and `option` elements enhanced by `internal/playground`'s
  shared `selects.js` / `selects.css`.
- Harnest Studio lives under `internal/studio/` with embedded Loop-native assets
  under `internal/studio/assets/`. Browser tests live under `studio/tests/` and
  run with `node --test studio/tests/*.test.mjs`.
- Each part of Studio has its own file on both sides. `internal/studio/routes.go` lists
  every address and the file that serves it. In the UI pack, `app.js` opens projects and
  files, and each other screen is a module such as `capabilities.js`, `terminal.js` or
  `builder.js`. A new module also needs an entry under `assets` in the pack's `pack.yaml`.

## Quality gates

Run before submitting changes:

```bash
make quality
```

`make test-parity` requires all three SDK toolchains and esbuild. CI sets `HARNEST_REQUIRE_PARITY=1`
for the same checks in `make quality` and type-checks the Node SDK with the Studio TypeScript compiler.
Run `python3 scripts/sdk_contract.py` to refresh generated options after an IR schema change.

`make quality` checks JSON schemas, Go tests (`go test ./...`), Go/Node/Python
SDK tests (including Python runtime and governance tests), Studio and Playground JS tests,
`gocyclo -over 10`, `gofmt`, `go vet`, skill word limits (`<= 400` words),
and `scripts/codebase_map.py --check`.
