# Lifecycle features, scheduling, evaluations, and AG-UI

These runtime contracts apply to all Harnest Loop agents.

## Memory, compaction, online evals, and learned skills

`harnest init` writes `models`, `memory`, `compaction`, `evals_improvement`, and
`skills_improvement` into `lifecycle/` (Go, or Python/TypeScript with `--lang`;
none with `--minimal`).

- A file is the switch: delete it to turn the feature off. `harnest add
  lifecycle NAME` restores the default. `harnest upgrade` never adds one.
- Each feature stays idle until its model has a name and an address: set
  `SMALL_MODEL` or `DECISION_MODEL` with its own `_BASE_URL` and `_API_KEY`.
  Never point these at the agent's variables. Only providers with a public
  address of their own, such as `openai` or `anthropic`, work without a URL. `harnest serve` prints what is on and what is idle.
- Each step (`When`, `Extract`, `Save`, ...) names one function. Replace it, or
  wrap it by calling Harnest's version inside your function with the same
  context. Python and TypeScript steps take `(ctx, value)`.
- Memory stores nothing until `spec.auth` identifies each user.
- Learned skills wait for `harnest skills learning approve`.

## Scheduled tasks

Scaffold a fixed schedule with `harnest add cron daily-report --schedule "0 9 * * 1-5"`.
Cron expressions use five numeric UTC fields (wildcards, lists, ranges, steps).
Cron units run under `cron/<name>.{go,ts,js,py}` and execute through the loop
runtime worker when serving. Configure persistent storage in `config.yaml` for
schedules that must survive restart, and keep task side effects idempotent.

## Evaluation metrics

`harnest add eval NAME --metric ID` scaffolds an EvalSet in `tests/evals/` and
merges the criterion into `tests/evals/test_config.json`. Run with
`harnest test . --evals`; use `--eval-trajectory strict` for exact call order
or `--eval-output FILE` to save the structured JSON report.

## AG-UI clients

The serving runtime exposes `POST /agui` as an SSE bridge to the same
invocation coordinator used by `/responses`. Send `threadId`, `runId`,
`messages`, `state`, `tools`, and `context`. Set `server.agui: true` or `false`
in `config.yaml` to control the transport. Rebuild and restart after changing
server configuration.

## Hooks and TLS

- Declare private non-model-visible callbacks in `lifecycle/` (`kind: "hook"` via
  `harnest.NewHook` in Go or `from unit import hook` in Python units).
- Enable HTTPS or mutual TLS via `server.tls` (`certFile`, `keyFile`, `caCerts`,
  `clientAuth`) in `config.yaml`.
- Pass `--watch-stdin` (or `HARNEST_WATCH_STDIN=1`) to `harnest-agent serve` so
  an embedded runtime exits cleanly on stdin EOF.
