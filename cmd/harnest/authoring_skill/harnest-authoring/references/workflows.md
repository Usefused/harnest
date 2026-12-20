# Authoring workflows

Read this reference when initializing, validating, testing, compiling, serving,
or running a Harnest Loop agent.

## Diagnose installation

Harnest ships as a single native Go executable containing the CLI, compiler,
loop runtime, and Harnest Studio. Run `harnest doctor` to inspect available
build toolchains (`go`, `node`, host `python3` for optional Python units) and
runtime status.

## Initialize and add resources

```bash
harnest init support-agent                   # zero-code: config.yaml + instructions.md
harnest init support-agent --lang go         # Go agent: adds agent.go + go.mod
harnest init minimal-agent --minimal
cd minimal-agent
harnest add tool lookup-ticket
harnest add tool fetch-order --lang py       # stdlib-only unit SDK (from unit import tool)
harnest add subagent researcher
harnest add cron daily-report --schedule "0 9 * * 1-5"
harnest doctor
```

`init` refuses a non-empty destination. Use `--minimal` for core files only or
`--example` for ignored starter samples. Use `harnest units sync` after adding
or updating unit manifests/dependencies.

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
harnest compile support-agent --output .harnest/support-agent
harnest run support-agent "Summarize the open incidents"
printf '%s\n' 'Continue' | harnest run support-agent --session incident-session
harnest serve support-agent
harnest studio --workspace support-agent
```

- `harnest compile` builds a standalone native executable bundling the loop
  runtime and compiled units.
- `harnest run` executes one turn locally without binding an HTTP port; use
  `--output text|json|ndjson` and `--session`.
- `harnest serve` exposes `/healthz`, `/agent`, `/sessions`, `/responses`,
  `/approvals/{id}`, `/agui`, and the embedded Playground at `/`.
- `harnest studio` starts the Go-native Harnest Studio server on loopback with a
  private launch token.
