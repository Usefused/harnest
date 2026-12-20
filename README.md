# Harnest by [Fused](https://usefused.com)

**Build agents for production.**

Harnest is a production harness for Google ADK and LangGraph agents. It gives you a shared structure for building, testing, packaging, and serving agents. Focus on the workflows your agent needs to deliver.

**[Explore an interactive Harnest project →](https://usefused.com/docs/harnest/overview#explore-a-harnest-project)**

Click through the project’s files, see real code, and discover where tools, skills, MCP connections, and runtime capabilities fit.

Start with a small agent, connect your tools and model, and use the same workflow to test, build, and serve it.

[Build your first agent](https://usefused.com/docs/harnest/get-started/install)

## Install

Install the CLI on macOS or Linux. It does not require a preinstalled Python.

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  sh
harnest doctor
```

On x64 Windows, download the MSI from [Harnest releases](https://github.com/Usefused/harnest/releases/latest) and double-click it. Choose the file ending in `windows_amd64.msi`. The installer sets up the CLI and runtime and adds Harnest to your user PATH. Open a new terminal and run `harnest doctor`. On ARM64, use the [Windows ZIP installation](https://usefused.com/docs/harnest/reference/installation-and-releases#windows-zip-installation).

See [installation options](https://usefused.com/docs/harnest/reference/installation-and-releases) for version pinning and CI.

## Build your first agent

```bash
harnest init support-agent --framework adk
cd support-agent
```

`harnest init` defaults to Python (`adk`). Prefer LangGraph? Use `--framework langgraph` instead. To opt into the beta Go `harnest-loop` engine (zero-code `config.yaml` + `instructions.md`, or `--lang go` for `agent.go` + `go.mod`), pass `--framework harnest`. Harnest sets up the Python environment and creates `harnest-runtime.lock` during initialization for Python projects.

Set `OPENAI_MODEL` and `OPENAI_BASE_URL` in `config.yaml` to your OpenAI-compatible model and endpoint. Supply `OPENAI_API_KEY` through the runtime environment if your provider requires it. See [Configure a model](https://usefused.com/docs/harnest/build/models-and-libraries/configure-a-model).

Write the agent’s instructions in `instructions.md` and add the capabilities your use case needs. Harnest discovers and wires managed tools, skills, and MCP connections from the project structure.

```bash
harnest test .
harnest serve . --reload
```

Open the [local playground](http://127.0.0.1:1907/) to try your agent. These commands prepare the project environment automatically.

Prefer a visual workspace? Run `harnest studio --workspace /path/to/agents` to build and edit agents in Harnest Studio.

## Bring your existing agents

Use **managed mode** for portable agent behavior, or **advanced mode** to keep direct control of ADK or LangGraph while adopting Harnest’s packaging, tests, and serving.

```bash
harnest init migrated-agent --framework adk --mode advanced
```

Follow the [migration guide](https://usefused.com/docs/harnest/get-started/migrate) to bring your code into Harnest. To change frameworks within a managed project, use the [framework switching checklist](https://usefused.com/docs/harnest/runtime/adk-and-langgraph#switch-frameworks).

## Upgrade Harnest

Run the installer again to update the CLI and managed runtime. Then run `harnest upgrade .` in each agent directory to preview project changes. After reviewing the plan, run [`harnest upgrade . --apply`](https://usefused.com/docs/harnest/get-started/upgrade#2-update-each-project) to apply changes and refresh the runtime environment, even when no source changes are needed.

## Take it to production

Keep the same agent code as you add persistent storage, authentication, approvals, and telemetry. Harnest provides the runtime interfaces; you configure the services and deployment your application needs.

[Prepare for production](https://usefused.com/docs/harnest/runtime/serving/production) · [Read the documentation](https://usefused.com/docs/harnest)

Built and maintained by [Fused](https://usefused.com). Licensed under [Apache 2.0](LICENSE).
