# Packs and company CLIs: how they work inside

A pack is an agent that other agents are made from. A company builds and tests it like any agent, compiles it to a company CLI such as `acme`, and its teams create their own agents with that CLI. This feature is for companies with several teams.

## An agent as a pack

1. `harnest init support-agent --pack` writes `pack: true` next to `kind: Agent`. `serve`, `run` and `test` treat the agent like any other.
2. `harnest compile support-agent --output ./dist/acme` calls `compilePackAgent` ([pack_agent.go](../../cmd/harnest/pack_agent.go)). It builds the agent once to check it, then stamps its files and its compiled definition (`original-ir.json`) onto the Harnest executable. The CLI takes its name from the output file. It has no command that runs the original.
3. `acme init sales` ([pack_agent_project.go](../../cmd/harnest/pack_agent_project.go)) writes `config.yaml`, `agent-card.yaml`, the package lists (`package.json`, `pyproject.toml`) and `harnest-pack.lock`, which names the pack, its version, the CLI and the digest of the original.

**Loading.** `engine.LoadBundle` asks a `SourceResolver` ([source.go](../../engine/source.go)) for the complete agent. For an agent made from a pack, the CLI combines both folders into a temporary one, which it deletes when the process ends. `Bundle.Directory` is that copy. `Bundle.ProjectDir` is the team's folder: local data, `.harnest/`, file watching and Studio edits use it. Code that writes or stores anything must use `ProjectDir`.

**Enforcement** happens in two places in [internal/packagent/](../../internal/packagent/compose.go):

- `Compose` works on files. A team can add resources and fill in empty settings. It cannot reuse a resource name in any language, set root files, `lifecycle/` or `extensions/`, or call hook registrations from a Go tool file.
- `Verify` works on the compiled agent. It compares every tool, agent, skill, hook and lifecycle feature with `original-ir.json`, so a Python function that takes the name of an original tool is found whatever its file is called.

Standard `harnest` refuses an agent made from a pack. A CLI with another digest asks for `acme upgrade`, so a team decides when its agent changes. The original is not in the team's folder, but it is not secret: `acme show` prints it, and anyone with the CLI can extract it.

**Go.** The CLI contains the original's Go code as a finished program for its platform (`stageOriginalGoApp` in [pack_agent_goapp.go](../../cmd/harnest/pack_agent_goapp.go)). A team needs Go only when it adds Go files, because both sides then become one program. A compiled folder is complete: any Harnest can run it, without Go or the company CLI.

**Studio.** The original can have a `studio/` folder with a `studio.yaml` ([setup.go](../../internal/studio/setup.go)): screens, themes, settings of the AI builder, and files that teams can add to their agents. `harnest init --pack` writes one with commented examples.

- `harnest studio`, started in the folder of the pack agent, shows the setup to its author. JavaScript, stylesheets and AI builder settings need `--trust-ui`, because opening someone else's agent must not run its code or send an API key to its server. A mistake is printed and Studio starts without the setup.
- `harnest compile` checks the setup and stops on a mistake. It copies only the files that `studio.yaml` names, next to the agent and not inside it. New screens therefore do not ask teams to run `acme upgrade`.
- `acme studio` loads the setup in any folder and trusts it. The company's first theme and layout are used until a person saves another choice. `?safe-ui=1` in the address restores the built-in screens.

A `template` in the setup starts an agent like `acme init` does and then adds its files (`withNewAgent` in [pack_install.go](../../internal/studio/pack_install.go)), so the original stays enforced. `harnest compile` tries every template and resource on a new agent (`checkStudioResources`) and stops when one conflicts with the original.

The screens are a starting point, not a rule: a team can also open its agent with `harnest studio`.

**Limits.** TypeScript files of the original are still bundled by the team, which needs Node and esbuild. For a dependency that both sides use, the original's Go version wins, while npm and Python packages come from the team's own lists.

## Rules

`spec.rules` in `config.yaml` limits the tools and models that an agent may use. Any agent can have rules. In a pack they also apply to every agent and app that uses it.

```yaml
spec:
  rules:
    tools:
      allow: []                 # optional: only these tools
      deny:
        - wipe_*
        - tools: [close_account]
          message: Only support leads may close an account.
          onDeny: end_run       # or tell_model, the default
      requireApproval:
        - tools: ["pay_*"]
          message: Pay this invoice?
    models:
      allowedProviders: [openai, anthropic]
      allowedModels: ["gpt-*", "claude-*"]
      tokenBudget:              # for one run
        maxTotalTokens: 200000
```

Rules only restrict: a denied tool stays blocked when it is also allowed. [rules.go](../../internal/agentir/rules.go) defines them, [validate_rules.go](../../internal/agentir/validate_rules.go) checks them, and `checkModelRules` stops the build when the agent's own model is not allowed. `rules.Evaluator` ([internal/rules/](../../internal/rules/rules.go)) runs ahead of all hooks, so no hook can allow what a rule blocks. A team can add rules in an agent made from a pack where the original has none.

## ADK, LangGraph, and live embedded apps

An app that runs its own turns (ADK or LangGraph) or embeds a live in-memory Harnest agent (`embedded.Start(..., embedded.Options{Pack: "acme"})`, Python `Runtime(agent, pack="acme")`, or Node `Runtime.start(agent, { pack: "acme" })`) cannot be compiled from a folder, so the company CLI lends it the original ([../frameworks.md](../frameworks.md) shows ADK/LangGraph use):

1. `govern(app, pack="acme")` or a live embedded host with `Pack`/`pack` starts `acme sidecar`. `sidecarPack` ([sidecar.go](../../cmd/harnest/sidecar.go)) builds the original as `serve` does, in a temporary folder, with the Go program from the CLI and without the original's schedules. Databases with a relative path are placed in the app's working directory.
2. `Runtime.Guest()` ([guest.go](../../internal/goruntime/guest.go)) is the root agent without its turn loop: instructions with the skill index, tool schemas, and `CallTool`. Subagents and skills are tools here, as in the Loop.
3. [internal/sidecar/pack.go](../../internal/sidecar/pack.go) answers `sidecar.hello` with that content. For each step that the app reports (`policy.*`) it runs the same hook chain as a Harnest agent, with the same payload. A tool that declares its own approval is reported as `require_approval`.
4. For live embedded Harnest agents across Go, Python, and TypeScript, [internal/embeddedapp/pack.go](../../internal/embeddedapp/pack.go) attaches the Pack's instructions, tools, `spec.rules`, and lifecycle hooks directly into `goruntime` ahead of the embedding app's own hooks.
5. `GovernanceCore` ([governance.py](../../sdk/python/harnest/governance.py)) is the Python client for ADK and LangGraph. Its connection lives on a background event loop, so synchronous and asynchronous code of any thread can share it. `run_blocking` finishes the same coroutines for synchronous callers.
6. [adk.py](../../sdk/python/harnest/adk.py) is an ADK plugin that runs first, and adds the tools to the root agent. [langgraph.py](../../sdk/python/harnest/langgraph.py) gives the graph object a subclass whose `stream` and `astream` mark the current run. Wrappers around LangChain's `BaseTool.run` and `BaseChatModel._generate_with_cache` act only while such a run is active, so models and tools are found wherever a node creates them.

The company CLI itself still refuses `loop.*` requests directly; embedded Python and TypeScript apps run `harnest sidecar` and pass `pack` in `loop.init`.

## Where to change it

| To change | Edit | Test in |
| --- | --- | --- |
| `pack: true` and the company CLI built from it | [cmd/harnest/pack_agent.go](../../cmd/harnest/pack_agent.go) | `cmd/harnest/pack_agent_test.go` |
| Creating, loading and upgrading a team's agent | [cmd/harnest/pack_agent_project.go](../../cmd/harnest/pack_agent_project.go) | `cmd/harnest/pack_agent_test.go` |
| Finding, checking and staging the `studio/` folder | [cmd/harnest/pack_agent_studio.go](../../cmd/harnest/pack_agent_studio.go) | `cmd/harnest/pack_agent_studio_test.go` |
| What `studio.yaml` can contain | [internal/studio/setup.go](../../internal/studio/setup.go) | `internal/studio/setup_test.go` |
| What a team may add to an original, and the lock | [internal/packagent/](../../internal/packagent/compose.go) | `internal/packagent/packagent_test.go` |
| Writing and reading the CLI's payload | [internal/packbinary/](../../internal/packbinary/binary.go) | `internal/packbinary/binary_test.go` |
| What `spec.rules` can contain | [internal/agentir/rules.go](../../internal/agentir/rules.go), [schemas/config.schema.json](../../schemas/config.schema.json) | `cmd/harnest/rules_test.go` |
| How rules decide | [internal/rules/](../../internal/rules/rules.go) | `internal/rules/rules_test.go` |
| What apps get from the original | [internal/goruntime/loop/guest.go](../../internal/goruntime/loop/guest.go), [internal/sidecar/pack.go](../../internal/sidecar/pack.go) | `internal/sidecar/pack_test.go`, `cmd/harnest/pack_agent_apps_test.go` |
| ADK and LangGraph adapters | [sdk/python/harnest/adk.py](../../sdk/python/harnest/adk.py), [langgraph.py](../../sdk/python/harnest/langgraph.py) | `sdk/python/tests/test_pack_adk.py`, `test_pack_langgraph.py` |
