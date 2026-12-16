# Hatchet example

Use this adapter to call an existing Hatchet deployment. Harnest handles durable steps, timers and signals directly. The adapter is only useful when another service already runs workflows in Hatchet.

## Install

Review the example and install a project-local copy from a Harnest checkout.

```bash
harnest extensions install ./examples/extensions/hatchet --project ./my-agent
harnest env sync ./my-agent
```

Harnest validates and copies the package without importing its code. A
consumer-owned asynchronous tool can use the installed public API. Use
`durable.Agent` or `durable.Graph` to resume the run after Hatchet completes.

```python
from harnest.extensions.hatchet import hatchet
from harnest import durable


@durable.tool
async def build_report(account_id: str) -> dict:
    """Build one account report in the external workflow system."""
    return await hatchet.run_and_wait(
        "build-report", {"account_id": account_id}
    )
```

`hatchet.status(job)` reads current state and `hatchet.cancel(job)` requests
cancellation. Hatchet workers and workflow definitions remain independently
deployed; stopping Harnest does not stop them.

## Compatibility and capabilities

Current source requires Python 3.11 or newer, Harnest `>=0.3.1,<1`, and
`hatchet-sdk>=1.38,<2`. It declares `context.credentials` and
`context.continuations` so calls use invocation-scoped credentials and waits can
survive process restarts. The deployment must supply a Hatchet service
credential in `HATCHET_CLIENT_TOKEN` for startup recovery of pending waits.
The extension reads deployment settings from the process environment or token;
it disables the SDK's implicit working-directory dotenv discovery.

## Security and limitations

Keep Hatchet tokens out of source, job input, continuation results, and logs.
Grant only the required `runs:create`, `runs:read`, or `runs:cancel` scopes
through Harnest's credential resolver. Job inputs and workflow results cross the
external Hatchet boundary. The extension requires JSON mappings and limits each
encoded input or result to 1 MiB before submission or durable persistence.
Recovery uses at most 16 concurrent provider clients, and polling backs off
while retaining pending waits across transient provider outages. The adapter
does not deploy or supervise Hatchet, define workflows, manage workers, expose
tools, or replace durable Harnest session/checkpoint storage. Cancellation is a
provider request and does not imply immediate worker shutdown.

Agent Runtime Principals can cross an external continuation. Harnest persists
only a private versioned snapshot of permission names and reconstructs a fresh
opaque principal when another replica resumes the wait. Principal IDs,
credentials, and authentication claims are never stored with the continuation.

Use `run_and_wait` for work whose result is required because it verifies durable
continuation support before submission. Separate `run` and `wait` calls remain
available for fire-and-forget and existing-run workflows, but callers own the
external job if a later wait fails for another reason.

Source and issue tracking live in the
[Harnest repository](https://github.com/Usefused/harnest).
