# Modifying an existing Harnest project

Read this playbook before adding, moving, renaming, or deleting agent resources.
Filesystem location defines scope and ownership in the pure-Go Harnest Loop
compiler.

## Establish the edit boundary

1. Check the working tree and preserve unrelated edits. Never regenerate an
   initialized project with `harnest init`.
2. Read `config.yaml` and `instructions.md` first. Check whether `agent.go` is
   present (Go-authored agent) or omitted (zero-code YAML + Markdown agent).
3. Inventory authored files, excluding `.harnest/` and `compiled_units/`.
4. Identify the owning scope: root owns root sibling folders; a folder subagent
   at `subagents/<name>/` owns private folders beside it.
5. Search configs, units, tests, skills, and evals for the old resource name
   before any rename, move, or deletion.

Keep every authored `SKILL.md` at 400 words or fewer, including frontmatter.
Move detailed schemas and examples into that skill's linked `references/` files.

## Route the change

Prefer `harnest add tool|subagent|task|cron|eval|mcp NAME` from the agent root
(or pass `--project AGENT_DIR`). New files use the language chosen with
`harnest init --lang`.

| Intent | Location | Notes |
| --- | --- | --- |
| Change core behavior | `instructions.md` | Keep it non-empty. |
| Add Go agent/workflow wiring | `agent.go` + `go.mod` | Optional; omit for zero-code agents. |
| Add a callable tool | `tools/<name>.{go,ts,js,py}` | Python units import `from harnest.sdk import tool`. |
| Add queued background work | `tasks/<name>.{go,ts,js,py}` | Python units import `from harnest.sdk import task`. |
| Add a scheduled job | `cron/<name>.{go,ts,js,py}` | Five-field UTC schedule; Python units import `from harnest.sdk import cron`. |
| Add a lifecycle hook | `lifecycle/<name>.{go,ts,js,py}` | Any language, next to any root agent. Python imports `from harnest.sdk import lifecycle`. |
| Change memory, compaction, online evals, or learned skills | `lifecycle/<feature>.{go,py,ts}` | One file per feature; deleting it turns the feature off. |
| Add model-facing guidance | `skills/<skill>/SKILL.md` | Distinct frontmatter `name` and `description`. |
| Connect an MCP server | `mcp/<name>.yaml` | Filename supplies local identity; use `${NAME}` for secrets. |
| Reuse portable MCP/skills | `agent-plugins/<name>/plugin.json` | Agent Plugins 1.0 with optional `mcp.json` and `skills/`. |
| Add a subagent | `subagents/<name>/config.yaml` (+ `instructions.md`) | Optional private `tools/`, `skills/`, `mcp/`. |
| Add evaluations | `tests/evals/<id>.evalset.json` | Root-scoped EvalSet plus optional `test_config.json`. |
| Change model or server settings | `config.yaml` | Use exact `${NAME}` for runtime env vars. |
| Change public identity | `agent-card.yaml` | Public metadata only; not runtime wiring. |

## Validate the modification

Run focused unit tests while editing, then:

```bash
harnest units sync AGENT_DIR
harnest test AGENT_DIR
harnest compile AGENT_DIR --output AGENT_DIR/.harnest/check
```
