# Scheduling, evaluations, and AG-UI

These runtime contracts apply to all Harnest Loop agents.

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

## Learned skills

`lifecycle/skills_improvement.{go,py,ts}` turns repeated workflows into skill
drafts after each run. Deleting the file turns it off. It uses the models in
`lifecycle/models`, never the agent's own, and is idle until they are set.

- Replace a step (`Capture`, `Decide`, `Draft`, `OnProposal`) with a function,
  or name a hook in another lifecycle file. To add to Harnest's version instead,
  call it from yours: `harnest.CaptureWorkflow.Run(ctx, run)` in Go,
  `await capture_workflow(ctx, run)` in Python and TypeScript (`captureWorkflow`).
- A tool can call `ctx.skills.record_outcome(False)` so its run does not count.
- Publish a draft with `harnest skills learning list`, then `approve VERSION`.

## Hooks and TLS

- Declare private non-model-visible callbacks in `lifecycle/` (`kind: "hook"` via
  `harnest.NewHook` in Go or `from unit import hook` in Python units).
- Enable HTTPS or mutual TLS via `server.tls` (`certFile`, `keyFile`, `caCerts`,
  `clientAuth`) in `config.yaml`.
- Pass `--watch-stdin` (or `HARNEST_WATCH_STDIN=1`) to `harnest-agent serve` so
  an embedded runtime exits cleanly on stdin EOF.
