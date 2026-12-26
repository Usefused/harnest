# Authoring workflows

Read this reference when initializing, validating, testing, compiling, serving,
or running a Harnest Loop agent, embedding `Runtime`, or attaching in-app
governance to Google ADK or LangGraph.

## Diagnose installation

Harnest ships as a single native Go executable containing the CLI, compiler,
loop runtime, sidecar server, and Harnest Studio. Run `harnest doctor` to
inspect available build toolchains (`go`, `node`, host `python3` for optional
Python units) and runtime status.

## Workflow A — Standalone folder agents

```bash
harnest init support-agent                   # config.yaml + instructions.md + Go lifecycle files
harnest init support-agent --lang go         # Go agent: adds agent.go + go.mod
harnest init minimal-agent --minimal
cd minimal-agent
harnest add tool lookup-ticket
harnest add tool fetch-order --lang py       # stdlib-only unit SDK (from unit import tool)
harnest add subagent researcher
harnest add cron daily-report --schedule "0 9 * * 1-5"
harnest units sync
harnest doctor
```

`init` refuses a non-empty destination. Use `--minimal` for core files only or
`--example` for ignored starter samples. Run `harnest units sync` after adding
or updating unit manifests or dependencies. Use `harnest upgrade` to apply
`pack.go` schema migrations safely (tracked in `harnest-packs.lock`),
`harnest pack` to initialize/validate/build/run company packs, and
`harnest skills show|install --governance <dir>` to manage pack coding skills.

### Share one agent as a company CLI

```bash
harnest init support-agent --pack                    # config.yaml gets pack: true
harnest serve support-agent                          # test it like any agent
harnest compile support-agent --output ./dist/acme   # company CLI, not a runnable agent
acme init sales                                      # a team's agent; the original stays in acme
acme show sales                                      # every file of the complete agent and its origin
acme upgrade sales                                   # move to the original in a newer acme
```

In an agent made with a company CLI, add tools, skills, subagents, MCP servers,
tasks, cron jobs, and settings that the original leaves empty. Do not create
`instructions.md`, `agent.*`, `lifecycle/` or `extensions/`; the build refuses
them. Raise `version` in the original's `agent-card.yaml` for each release.

## Workflow B — Embedded `Runtime` (Go, Node/TS & Python)

Go hosts embed the Harnest Loop runtime directly in-process with zero
subprocesses or TCP ports:

- **Go (`harnest.dev/harnest/embedded`):** `embedded.Start(ctx, agent, embedded.Options{Registry: reg, Name: "...", Packs: []string{...}})`,
  `rt.Run(...)`, `rt.Resume(...)`, `rt.Handler()`, `rt.RoundTripper()`,
  `rt.Close()`.

For Node/TS and Python, install the pure-source SDK offline from the `harnest`
binary (stamps the binary path automatically so you never run `harnest sidecar`
manually):

```bash
harnest sdk install node                      # @harnest/unit + @harnest/sdk
harnest sdk install python                    # unit + harnest + dist-info
```

Use `harnest sdk export node|python --output DIR` to vendor source copies.

- **Node/TS (`@harnest/unit`):** `Runtime.start(rootAgent, { pack })` (`pack`
  optional), `rt.run(...)`, `rt.stream(...)`, `rt.resume(...)`, `rt.close()`.
- **Python (`harnest`):** `Runtime(root, pack=...)` (`pack` optional),
  `await rt.run(...)`, `await rt.stream(...)`, `await rt.resume(...)`.

## Workflow C — In-app ADK & LangGraph governance

Python ADK and LangGraph apps keep running their own runner directly:

```bash
harnest sdk install python
```

- **Unified Python API:** `harnest.govern(app_or_graph, pack="./company-pack")`
  and `harnest.Runtime(app_or_graph, pack="./company-pack")` share the same
  governance path and load optional `pack.py` (`GovernancePack`) plugins and
  required `packages`.
- **Google ADK (`harnest.adk`):** `govern(app, pack="./company-pack")` (also
  accepts `Runner` or `BaseAgent`/`LlmAgent`; pins `HarnestPlugin` at
  `plugins[0]`).
- **LangGraph (`harnest.langgraph`):**
  `govern(builder, pack="./company-pack").compile(checkpointer=checkpointer)` or
  `govern(compiled_graph, pack="./company-pack")`.

## Validate and test

```bash
harnest test support-agent
harnest test support-agent --no-output
harnest test support-agent --smoke
harnest test support-agent --evals
harnest test support-agent --evals --eval-output eval-result.json
harnest test support-agent --evals --eval-trajectory strict
```

- The default lane compiles and runs unit tests offline.
- `--smoke` runs live-runtime tests and may consume credentials and tokens; use
  only when authorized.
- `--evals` executes root `tests/evals/*.evalset.json` through the built-in
  `harnest` evaluation runner.
- `--eval-trajectory strict` enforces exact tool call order instead of default
  `business` matching.

## Compile, run, serve, and Studio

Enable local CLI execution in `config.yaml`:

```yaml
spec:
  interfaces:
    cli: true
```

```bash
harnest compile support-agent --output ./dist/agent --format executable
harnest run support-agent "Summarize the open incidents"
printf '%s\n' 'Continue' | harnest run support-agent --session incident-session
harnest serve support-agent --reload
harnest studio --workspace support-agent
```

- `harnest compile --format executable` emits a single self-contained native
  binary (`agent serve` / `agent run`, supporting `--server-config` and
  `--watch-stdin`).
- `harnest run` executes one turn locally without binding an HTTP port; use
  `--output text|json|ndjson` and `--session`.
- `harnest serve` exposes `/healthz`, `/agent`, `/sessions`, `/responses`,
  `/approvals/{id}`, `/agui`, and the embedded Playground at `/` (default
  `http://127.0.0.1:1907`).
- `harnest studio` starts the Go-native Harnest Studio server on loopback with a
  private launch token.
