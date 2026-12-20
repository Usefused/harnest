---
name: harnest-authoring
description: Build, modify, test, or review Harnest agents and source, including folders, Go and YAML authoring, polyglot units (Go, TypeScript, JavaScript, Python), MCP, skills, evals, compilation, running, and serving.
---

# Harnest authoring

Produce agents on the pure-Go Harnest Loop engine. Never edit `.harnest/`.

## Modify safely

1. Preserve unrelated changes. Never run `init` over existing work. Use
   `--minimal` for core files or `--example` for samples. Add `--lang go` for
   a Go `agent.go` project; omit it for zero-code (`config.yaml` +
   `instructions.md`). Prefer `harnest add tool|subagent|task|cron|eval|mcp NAME`
   from the agent root when adding one supported resource.
2. Put capabilities beside their owning scope (root or `subagents/<name>/`).
   Harnest discovers tools, tasks, cron jobs, hooks, MCP servers, Agent Plugins,
   skills, and subagents by folder convention; nested agents do not inherit
   parent resources.
3. Author units in Go (`sdk/go`), TypeScript/JavaScript (`sdk/node`), or
   stdlib-only Python (`sdk/python/unit` using `from unit import tool|task|cron|hook`).
   Run `harnest units sync` after changing unit manifests or dependencies.
4. Put agent, model, storage, and optional `server` settings in `config.yaml`;
   use exact `${NAME}` references for startup environment values. Put public
   identity in `agent-card.yaml`. Keep secrets out of source, skills, and logs.
5. Describe each tool argument's semantic role; expose pagination and ordering
   as typed arguments rather than prompt hints. Invalid resources fail
   compilation.

## Load guidance

- Read [references/folder-edits.md](references/folder-edits.md) before changing
  structure or capability ownership.
- Read [references/layout.md](references/layout.md) for path contracts.
- Read [references/workflows.md](references/workflows.md) for installation,
  tests, evals, compilation, and serving.
- Read [references/runtime-features.md](references/runtime-features.md) for
  scheduling, evals, and AG-UI.
- Use `$harnest-authentication` for auth or credential changes.
- Read [references/quality.md](references/quality.md) when contributing to
  Harnest source.

## Finish with evidence

Run focused tests, then `harnest test AGENT_DIR`; compile after structural
changes. Use strict evals for exact tool calls and smoke only for authorized
live calls. Report checks run, live calls, and remaining requirements.
