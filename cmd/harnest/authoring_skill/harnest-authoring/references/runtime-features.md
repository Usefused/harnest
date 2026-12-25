# Scheduling, evaluations, and AG-UI

These runtime contracts apply to all Harnest Loop agents.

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
or `--eval-output FILE` to save the structured JSON report.

## AG-UI clients

The serving runtime exposes `POST /agui` as an SSE bridge to the same
invocation coordinator used by `/responses`. Send `threadId`, `runId`,
`messages`, `state`, `tools`, and `context`. Set `server.agui: true` or `false`
in `config.yaml` to control the transport. Rebuild and restart after changing
server configuration.

## Hooks and TLS

- Declare private non-model-visible callbacks in `hooks/` (`kind: "hook"` via
  `harnest.NewHook` in Go or `from unit import hook` in Python units).
- Enable HTTPS or mutual TLS via `server.tls` (`certFile`, `keyFile`, `caCerts`,
  `clientAuth`) in `config.yaml`.
- Pass `--watch-stdin` (or `HARNEST_WATCH_STDIN=1`) to `harnest-agent serve` so
  an embedded runtime exits cleanly on stdin EOF.
