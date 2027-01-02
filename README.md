# Harnest by [Fused](https://usefused.com)

**Build agents for production.**

Harnest is a pure-Go CLI, compiler, loop runtime, and visual Studio for building, testing, packaging, and serving AI agents with polyglot unit support (Go, TypeScript/JavaScript, and stdlib-only Python units).

[Build your first agent](https://usefused.com/docs/harnest/get-started/install) · [Documentation](https://usefused.com/docs/harnest)

## Install

Install the single-binary CLI on macOS or Linux:

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  sh
harnest doctor
```

On x64 Windows, download the MSI from [Harnest releases](https://github.com/Usefused/harnest/releases/latest) or see [installation options](https://usefused.com/docs/harnest/reference/installation-and-releases).

## Build your first agent

```bash
harnest init support-agent
cd support-agent
```

`harnest init` creates a Harnest Loop agent from `config.yaml` and `instructions.md`, with compaction, online evals, learned skills and hooks for your own memory as short Go files in `lifecycle/`. They stay off until you connect a small and a decision model with `SMALL_MODEL`, `DECISION_MODEL` and their `_BASE_URL`. Harnest stores no memory itself: you say what a memory is, and your own `Save` and `Load` keep it. Use `--lang py` or `--lang ts` for another language, or `--minimal` for no code. Add `--lang go` to scaffold `agent.go` and `go.mod`. You choose the language once: every `harnest add` command and `harnest extensions init` follow it.

Set `OPENAI_MODEL` and `OPENAI_BASE_URL` in `config.yaml` to your OpenAI-compatible model and endpoint, and supply `OPENAI_API_KEY` via your runtime environment when required. Add tools, tasks, cron jobs, subagents, skills, MCP servers, or evaluations with `harnest add`.

```bash
harnest units sync
harnest test .
harnest serve . --reload
```

Open the [local playground](http://127.0.0.1:1907/) to try your agent, or launch the Go-native Harnest Studio:

```bash
harnest studio --workspace /path/to/agents
```

Compile to a standalone native executable with `harnest compile . --output ./dist/agent --format executable`.

Built and maintained by [Fused](https://usefused.com). Licensed under [Apache 2.0](LICENSE).
