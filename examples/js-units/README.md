# JS units

A helpdesk agent mixing Python with TypeScript tools, a task, and a cron job:

| File | Language | Shows |
| --- | --- | --- |
| `tools/lookup_ticket.py` | Python | An ordinary tool |
| `tools/issue_credit.ts` | TypeScript | Pausing mid-call for human approval, reading a secret from `process.env`, queuing a task after success |
| `tools/close_ticket.ts` | TypeScript | An async tool with a declared approval Harnest asks before every call |
| `tools/resolve_ticket.ts` | TypeScript | Calling the Python `lookup_ticket` and TypeScript `close_ticket` tools and a custom store through Harnest; the call waits while a human approves the close |
| `lifecycle/notes.py` | Python | The `ticket_notes` custom store the TypeScript tool calls |
| `models/ticket.py` | Python | Pydantic models; Harnest generates `Ticket` and `Resolution` for TypeScript in `@harnest/unit/models` |
| `tasks/notify_customer.ts` | TypeScript | A queued task that queues a Python task |
| `tasks/log_contact.py` | Python | A Python task a TypeScript unit defers |
| `cron/daily_digest.ts` | TypeScript | A scheduled job that owns its own task |
| `lib/tickets.ts` | TypeScript | Code shared by the TypeScript units |

Node.js 18 or newer must be on `PATH`. Harnest bundles the units with the
agent's esbuild into one file, so `node_modules` is only needed to build.

```bash
harnest units sync   # writes .harnest/sdk/node, which package.json installs
npm install          # installs esbuild and @harnest/unit for your editor
harnest test .
harnest serve .
```

JavaScript units run in `serve` mode by default (one Node process for all
calls); set `spec.units.node.mode: exec` in `config.yaml` to start one per call.

## Run the demo without an API key

`demo/run_demo.py` compiles the agent, serves it with Harnest's runtime, and
drives three conversations through the HTTP API against `demo/scripted_model.py`,
a local stand-in for the LLM. The tools, approvals, and queued tasks are real:

```bash
npm install                                   # after `harnest units sync`
python demo/run_demo.py                       # from an environment where harnest is importable
```
