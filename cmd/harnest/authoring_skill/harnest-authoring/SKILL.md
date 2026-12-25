---
name: harnest-authoring
description: Build, modify, test, or review Harnest agents and source, including folders, Go and YAML authoring, polyglot units (Go, TypeScript, JavaScript, Python), embedded Runtime, ADK/LangGraph governance, MCP, skills, evals, compilation, running, and serving.
---

# Harnest authoring

Build agents on the pure-Go Harnest Loop engine. Never edit `.harnest/`.

## Choose a workflow

- **Standalone folder agent:** `harnest init my-agent` (`config.yaml`,
  `instructions.md`, Go lifecycle files), or `--lang go` for `agent.go` (`sdk/go/harnest`). Add
  polyglot units in Go, TS/JS (`@harnest/unit`), stdlib-only Python (`unit`),
  or WASM; run `harnest units sync` after manifest changes.
- **Embedded `Runtime`:** run `harnest sdk install node|python` offline, then
  embed a native Harnest Loop with `Runtime.start(agent, { pack })` or
  `Runtime(root, pack=...)`.
- **In-app ADK / LangGraph governance:** run `harnest sdk install python`, keep
  your own runner, and wrap with `harnest.adk.govern(...)` or
  `harnest.langgraph.govern(...)`.

## Modify safely

1. Preserve unrelated changes. Never run `init` over existing work. Use
   `--minimal` for core files or `--example` for samples. Prefer
   `harnest add tool|subagent|task|cron|eval|mcp NAME` from the agent root.
2. Put capabilities beside their owning scope (root or `subagents/<name>/`).
   Harnest discovers tools, tasks, cron jobs, hooks, `mcp/<name>.yaml`,
   `agent-plugins/`, skills, and subagents by folder convention; nested agents
   do not inherit parent resources.
3. Put agent, model, storage, and `server` settings in `config.yaml` using
   exact `${NAME}` env references. Put public identity in `agent-card.yaml`.
   Keep secrets out of source, skills, and logs.
4. Describe each tool argument's semantic role; expose pagination and ordering
   as typed arguments. Invalid resources fail compilation.

## Load guidance

- [references/folder-edits.md](references/folder-edits.md) — folder ownership.
- [references/layout.md](references/layout.md) — path contracts.
- [references/workflows.md](references/workflows.md) — CLI, SDK, test, eval,
  compile, serve, and Studio workflows.
- [references/runtime-features.md](references/runtime-features.md) — scheduling,
  evals, and AG-UI.
- `$harnest-authentication` — auth or credential changes.
- [references/quality.md](references/quality.md) — contributing to Harnest.

## Finish with evidence

Run focused tests, then `harnest test AGENT_DIR`; compile after structural
changes. Use strict evals for exact tool calls and `--smoke` only for
authorized live calls. Report checks run, live calls, and remaining gaps.
