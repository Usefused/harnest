# Harnest project layout

Read this reference when adding, moving, or removing authored resources.

## Core root files

| Path | Purpose |
| --- | --- |
| `config.yaml` | Agent metadata, model settings, optional `spec.interfaces.cli`, and `server` overrides. |
| `instructions.md` | Non-empty root instructions supplied to the Harnest Loop agent. |
| `agent-card.yaml` | Public agent identity, interfaces, capabilities, and advertised A2A skills. |
| `agent.go` + `go.mod` | Optional Go agent entry point created with `harnest init --lang go`. |

## Discovered resource folders

| Path | Contract |
| --- | --- |
| `tools/<name>.{go,ts,js,py}` | Tool unit exposed to the model. Python units use stdlib-only `from unit import tool`. |
| `tasks/<name>.{go,ts,js,py}` | Queued background task unit (not model-visible). |
| `cron/<name>.{go,ts,js,py}` | Scheduled UTC five-field cron unit. |
| `lifecycle/<name>.{go,ts,js,py}` | Lifecycle hooks and private hook units, never visible to the model. Languages can be mixed. |
| `subagents/<name>/config.yaml` | Subagent with its own `instructions.md` and optional private `tools/`, `skills/`, `mcp/`. |
| `mcp/<name>.yaml` | Declarative MCP server configuration (`stdio`, `streamable_http`, or `sse`). |
| `agent-plugins/<name>/plugin.json` | Agent Plugins 1.0 manifest with optional `mcp.json` and `skills/`. |
| `skills/<skill>/SKILL.md` | Progressive internal instructions; frontmatter `name` matches `<skill>`. |
| `tests/evals/<id>.evalset.json` | Root evaluation set whose ID matches the filename. Optional `test_config.json`. |
| `tests/unit/` | Offline authored unit tests. |
| `tests/smoke/` | Explicitly enabled live model, MCP, or HTTP tests. |

## Ownership invariants

- Missing, empty, and ignored-only folders are skipped.
- Nested subagents own only their sibling resource folders; parent tools and
  skills do not leak in.
- Duplicate tool, MCP, subagent, or skill identities fail compilation.
- Public symlinks are rejected so compiled artifacts remain self-contained.
- Do not edit or commit `.harnest/` or `compiled_units/`; both are generated
  build outputs.
- Runtime `skills/` are distinct from `.agents/skills/harnest-authoring/`,
  which teaches a coding agent how to edit this project.
