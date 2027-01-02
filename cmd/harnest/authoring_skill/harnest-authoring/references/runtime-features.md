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
- Any hook or tool can ask the decision model with `harnest.Decide(ctx, input,
  harnest.Predicate(name, question))`, also `Choice` and `Score` (`decide`,
  `predicate`, `choice`, `score` in Python and TypeScript). Put users' text in
  the input, never in a question.
- Harnest stores no memory. `Capture` says what a memory is, `Save` writes it to
  the project's own store, and `Load` returns what the agent should know. Connect
  either one or both; without them the feature is idle. Both need `spec.auth` to
  identify the user. To judge what is saved, wrap `ExtractMemory` in `Extract`.
- Prompts sent by a schedule have the role `schedule` in every step's messages.
  Memory takes no facts from them and does not count them as turns.

## Scheduled tasks

Scaffold a fixed schedule with `harnest add cron daily-report --schedule "0 9 * * 1-5"`.
Cron expressions use five numeric UTC fields (wildcards, lists, ranges, steps).
Cron units run under `cron/<name>.{go,ts,js,py}` and execute through the loop
runtime worker when serving. Configure persistent storage in `config.yaml` for
schedules that must survive restart, and keep task side effects idempotent.

### Dynamic jobs

For jobs without an LLM, use a graph with only unit nodes. Start a run with a
session ID and create tasks or schedules inside a unit. The graph session
owns its jobs. Deleting it removes them. Keep the runtime running for cron
ticks. Fixed cron handlers can also run independently of graph requests.

In a custom tool, validate the request and choose a task, schedule and limits.
A task needs only its ordinary registration. Pass its IR ID as a string or
pass the task object directly. A Node tool can schedule a Python task by ID.

```python
await ctx.cron.create(
    name="payment-reminder", target=send_reminder, schedule="0 9 * * *",
    arguments={"email": email, "message": message}, max_runs=1,
)
```

To reuse a task with bound inputs, create it once. Creation never runs the
handler. Attach it to one or more schedules, or use `await reminder.run()`
to execute it explicitly and get the result. Each schedule keeps its own
run limit. Use `ctx.tasks.defer` for fire-and-forget work by task ID.

```python
reminder = await ctx.tasks.create(
    name="payment-reminder", target=send_reminder,
    arguments={"email": email, "message": message},
    durable=True, idempotency_key=f"payment-{payment_id}",
)
await ctx.cron.create(
    name="morning", target=reminder, schedule="0 9 * * *", max_runs=1,
)
```

The Node helper also returns a handle with `.run()`. Go uses
`ctx.TaskCreate(ctx, harnest.TaskRequest{...})`, `handle.Run(ctx)` and
`harnest.CronRequest{Target: handle, ...}`. For declared tasks, call their
existing handler directly with the context and inputs.
Durable bindings require a registered handler, persistent sessions and
a configured work storage path. Bound inputs are saved locally. Keep
secrets out of them. A run interrupted after an external effect can replay
with the same invocation ID. Use that ID to deduplicate effects.

Python accepts an `@task` object or a sync or async function with `()`,
`(ctx)` or `(ctx, args)`. Node takes the same options as an object and
supports a task definition or `(ctx, args) => ...`. In Go use
`ctx.CronCreate(ctx, harnest.CronRequest{Name: "daily", Target: sendReminder, Schedule: "0 9 * * *", MaxRuns: 1})`.
A Go target can be a task ID, registered `*harnest.TaskDef`, `func()` or
`func(*harnest.Ctx, map[string]any) error`. Use `harnest.NewTask(fn)` for
a local callback with a typed input.

An inline function stays in the current serving worker. Use the new tick
context inside it. Worker exit or restart loses the job, including with
durability enabled. For restarts use registered tasks and persistent storage.
Per-call exec workers must use named targets.

Model access is off by default. Use `harnest add cron digest --dynamic --task send_digest --agent-managed`
to expose a task through `manage_cron`. Use `--dynamic --agent-turn` to
schedule a future prompt in the original conversation, and add `--agent-managed`
to allow the model to schedule one. Custom tools can use the same declarations
without `--agent-managed`. Set `prompt` for future turns and `arguments` for tasks.

The model can create, list, inspect, pause, resume, update limits or timing,
and cancel its own jobs in this session. Grant `cron.manage` when enforcing
agent principal permissions. Tool-created jobs remain separate. Scheduled turns
run without saved credentials or claims, cannot pause for approval and append
their answer to the originating session. Persist both session storage and the
durability path for restarts. Keep secrets out of prompts and arguments.

## Evaluation metrics

`harnest add eval NAME --metric ID` scaffolds an EvalSet in `tests/evals/` and
merges the criterion into `tests/evals/test_config.json`. Run with
`harnest test . --evals`; use `--eval-trajectory strict` for exact call order
or `--eval-output FILE` to save the structured JSON report. `--metric custom`
writes a scorer to `lib/` in the project's language, for `Judge` to call.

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
`spec.storage.evals` (`sqlite` or `memory`), or forward to your own database
via `lifecycle.customStore` / a custom `Judge`.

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
- To create a skill for another reason than repetition, return `Facts` (`facts`)
  from `Capture`, up to 2000 bytes of JSON and no personal data. `Decide` gets
  them in `in.Workflow` and in the latest 20 runs of each group, and sets `Create`.
- A tool can call `ctx.skills.record_outcome(False)` so its run does not count.
  Runs started by a schedule never count.
- Drafts are stored in `spec.storage.skills` (`sqlite` or `memory`), or
  in the sessions' SQLite database when omitted. No agent or subagent sees a draft while its
  `withheld` flag is set. Clear the flag in `harnest_learned_skills`, or run
  `harnest skills learning list`, then `approve VERSION`.
- `OnProposal: harnest.ReleaseSkill` gives a draft to the agent from the next turn
  without a person. Prefer a function that calls `ReleaseSkill` only when the
  project's rule allows it and `SaveProposal` otherwise (`release_skill`,
  `save_proposal` in Python; `releaseSkill`, `saveProposal` in TypeScript).
- `Scope` is `agent` (everyone shares the skills) or `user` (each signed-in user
  has their own, with their `user_id` in the row; needs `spec.auth`). Add
  `--user` to the CLI when several users have the same version.

## User feedback

- HTTP servers mount `/responses/{responseId}/feedback`,
  `/sessions/{sessionId}/feedback`, and `/feedback/inbox` by default. Persist
  votes across restarts with `spec.storage.feedback` (`sqlite`, or `postgres`
  with `urlEnv`).
- Embedded native runtimes running turns directly via `Run` / `Resume` without
  HTTP expose programmatic feedback methods on `Runtime`:
  - Go: `rt.GetFeedback`, `rt.SubmitFeedback`, `rt.DeleteFeedback` (using `res.RunID`)
  - Python: `await rt.get_feedback`, `await rt.submit_feedback`, `await rt.delete_feedback` (using `res.run_id`)
  - Node/TS: `await rt.getFeedback`, `await rt.submitFeedback`, `await rt.deleteFeedback` (using `res.run_id`)
- Both paths share the same feedback form validation, ownership checks,
  optimistic revision locking (`ExpectedRevision` / `expected_revision` / `expectedRevision`),
  durable storage, outbox, and `BeforeFeedback` / `AfterFeedback` / `OnFeedbackError` hooks.

## Hooks and TLS

- Declare private non-model-visible callbacks in `lifecycle/` (`kind: "hook"` via
  `harnest.NewHook` in Go or `from harnest.sdk import hook` in Python units).
- Enable HTTPS or mutual TLS via `server.tls` (`certFile`, `keyFile`, `caCerts`,
  `clientAuth`) in `config.yaml`.
- Pass `--watch-stdin` (or `HARNEST_WATCH_STDIN=1`) to `harnest-agent serve` so
  an embedded runtime exits cleanly on stdin EOF.
