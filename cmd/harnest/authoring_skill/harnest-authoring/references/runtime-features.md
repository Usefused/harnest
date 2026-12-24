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
- Prompts sent by a schedule have the role `schedule` in every step's messages.
  Memory takes no facts from them and does not count them as turns.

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

`Judge` in `lifecycle/evals_improvement` is the evaluator for live runs and for
`--evals`. Keep `JudgeRun` to use Harnest's, or call the project's own package
there and return `scores` from 0 to 1, with optional `reasons`. `source` is `run`
or `test`; tests also have `expected`. `PassScore` decides what fails a case. For
a language without an SDK, set `Units: {"judge": "hook_name"}` and serve the hook
from `spec.units`. Packages named under `spec.evaluation` cannot be loaded.

`DailyLimit` caps evaluator calls for live runs per agent and UTC day, across
servers that share the scores database. Raise `Version` when your own evaluator
changes; it is stored with every score. Runs started by a schedule are scored
too, with `scheduled` set in the step inputs, the stored score and the export;
return false from `Select` to skip them. A selected run without scores is stored
with `status` `error`, `timeout` or `budget` and a reason. Scores live in
`spec.storage.evals`: `sqlite`, or `postgres` with `urlEnv` for compiled agents.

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
  call it from yours: `harnest.CaptureWorkflow(ctx, run)` in Go,
  `await capture_workflow(ctx, run)` in Python and TypeScript (`captureWorkflow`).
- A tool can call `ctx.skills.record_outcome(False)` so its run does not count.
  Runs started by a schedule never count.
- Drafts are stored in `spec.storage.skills` (`sqlite`, `postgres`, `redis`), or
  in the sessions' database. No agent or subagent sees a draft while its
  `withheld` flag is set. Clear the flag in `harnest_learned_skills`, or run
  `harnest skills learning list`, then `approve VERSION`.
- `Scope` is `agent` (everyone shares the skills) or `user` (each signed-in user
  has their own, with their `user_id` in the row; needs `spec.auth`). Add
  `--user` to the CLI when several users have the same version.

## Hooks and TLS

- Declare private non-model-visible callbacks in `lifecycle/` (`kind: "hook"` via
  `harnest.NewHook` in Go or `from unit import hook` in Python units).
- Enable HTTPS or mutual TLS via `server.tls` (`certFile`, `keyFile`, `caCerts`,
  `clientAuth`) in `config.yaml`.
- Pass `--watch-stdin` (or `HARNEST_WATCH_STDIN=1`) to `harnest-agent serve` so
  an embedded runtime exits cleanly on stdin EOF.
