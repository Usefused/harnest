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

## `pack.yaml` folders

A folder with a `pack.yaml` is not a pack in the sense above, although code and wire formats still use the name. It holds rules for ADK and LangGraph apps, which cannot be made from a pack. The CLI commands that build agents do not read it. Python code passes the folder with `harnest.govern(app, pack="./company-rules")`. `Runtime(..., pack=...)` in the SDKs and `embedded.Options.Packs` in Go accept it for embedded Harnest agents too.

```yaml
apiVersion: harnest.dev/pack/v1
name: acme-guard
version: 1.0.0
title: Acme Agent Guard
description: Rules for every agent that the company runs.
packages:
  - pydantic>=2.0
  - wheels/acme_guard-1.0.0-py3-none-any.whl
governance:
  enforcement: strict        # strict | warn (defaults to strict when governance is set)
  auth:
    mode: jwt                # optional non-anonymous auth floor
  tools:
    allow: []                # optional allowlist
    deny:
      - delete_production_db
      - tools: ["wipe_ledger"]
        message: "Ledger wipe is permanently blocked."
        onDeny: end_run      # tell_model | end_run
    requireApproval:
      - tools: ["refund_*"]
        message: "Approve customer refund before execution"
        onDeny: tell_model   # tell_model | end_run
  models:
    allowedProviders: ["openai", "anthropic"]
    allowedModels: ["openai/gpt-4o", "anthropic/claude-sonnet-4-5"]
    tokenPolicy:
      maxInputTokens: 64000
  data:
    protectedStatePrefixes: ["tenant_", "billing_"]
  observability:
    requireTelemetry: true
    requireTLS: true
    disallowRemoteWithoutAuth: true
  hooks:
    before_tool:
      - id: audit_tool
        kind: python         # go | wasm | python | process
        path: hooks/audit_tool.py
        order: -1000
```

Fields correspond directly to `governance.PackManifest` and
`governance.GovernanceSpec` in [schema.go](../../internal/governance/schema.go)
and `agentir.ToolGovernanceSpec` / `agentir.ModelGovernanceSpec` in
[governance_types.go](../../internal/agentir/governance_types.go). `tools.deny`
accepts mixed plain glob strings (defaulting to `tell_model`) and rule objects
(`tools`/`tool`, `message`, `onDeny`), plus `denyRules:`.

The folder can also contain:

- `pack.py` — optional trusted Python module exporting a `GovernancePack`
  (alias `Pack`) from [sdk/python/harnest/pack.py](../../sdk/python/harnest/pack.py)
  for Python ADK and LangGraph in-process governance:
  - `@pack.adk_plugin` / `add_adk_plugin` — attaches ADK `BasePlugin`s pinned
    immediately behind `HarnestPlugin`.
  - `@pack.langgraph_callbacks` / `add_langgraph_callback` — injects LangChain
    callback handlers ahead of user callbacks.
  - `@pack.langgraph_middleware` / `add_langgraph_middleware` — wraps or mutates
    compiled LangGraph graphs.
  - `require_package(...)` — merges required PEP 508 specs or local `.whl` /
    directory paths verified at runtime (`strict` raises `PolicyDeniedError`,
    `warn` logs).
- `hooks/` — polyglot pack-owned lifecycle hooks (`go`, `wasm`, `python`, or
  generic `process` executable) executed ahead of agent hooks
  (`DefaultPackHookOrder = -1000`). Valid phases cover every canonical runtime
  hook phase (`authenticate`, `before_invoke`, `after_invoke`, `before_model`,
  `after_model`, `before_tool`, `after_tool`, HTTP/MCP/session/feedback phases,
  and `online_eval`).
- `tools/` — Pack-contributed tools exposed to embedded agents and over
  `SidecarProtocol v1` (`pack_tools` in `sidecar.hello`, callable via
  `pack.tool_call`).
- `wheels/` — Python `.whl` files that `packages:` refers to, advertised via `pack_details[].wheels_dir`.

## Non-relaxable composition (`internal/governance`)

Multiple packs compose deterministically in order via `governance.Compose`
([compose.go](../../internal/governance/compose.go)):

- **Enforcement:** `strict` always overrides `warn`.
- **Auth:** incompatible non-anonymous auth modes fail closed; `requirePQ` ORs
  to stricter; `requiredClaims` unions.
- **Tools:** `deny` overrides `requireApproval`, which overrides `allow`.
  Later packs cannot remove a deny or approval rule introduced by an earlier
  pack. Model, provider and tool names must match an alternative
  from every contributing allowlist, including groups of glob patterns.
- **Models** use the same allowlist checks at compile time and runtime.
  Compile-time validation (`applyModelsFloor` in
  [apply.go](../../internal/governance/apply.go)) fails closed when a native
  model violates pack allowlists.
- **Output policy:** stricter suppression flags win across composed packs.
- **Data & observability:** `protectedStatePrefixes` union, runtime permissions
  intersect, and `requireTelemetry` / `requireTLS` /
  `disallowRemoteWithoutAuth` act as non-relaxable floors.
- **Hooks:** pack hooks are staged into `_harnest_pack_hooks` and appended in
  deterministic pack order ahead of agent-level hooks.

## Where the rules apply

1. **Sidecar (`harnest sidecar`):** `internal/sidecar/policy.go` loads and
   composes the folders that an SDK passes with `--governance`, an option of this
   hidden command only, and enforces them on:
   - `policy.before_invoke`, `policy.after_invoke`
   - `policy.before_model`, `policy.after_model`
   - `policy.before_tool`, `policy.after_tool` (including `modified_args` and
     `rewritten_result`)
   - `pack.tool_call` (for Pack-contributed tools)
   - `sidecar.hello` returns `pack_details` (`dir`, `packages`, `has_pack_py`,
     `enforcement`, `wheels_dir`) so Python code can load `pack.py`
     and check required packages.
   - `loop.init` / `loop.run` / `loop.resume` / `loop.host_call` for embedded
     `Runtime` apps (including reverse `unit.resume` calls).
2. **In-app ADK & LangGraph governance:** unified `harnest.Runtime(target, pack=...)`,
   `harnest.govern`, `harnest.adk.govern`, and `harnest.langgraph.govern` share
   one governance path invoking the same `policy.*` RPCs over `SidecarProtocol v1`.
3. **Embedded Go apps:** `embedded.Start` applies `Options.Packs` with `governance.ApplyToDocument`.

## Where to change it

| To change | Edit | Test in |
| --- | --- | --- |
| `pack: true` and the company CLI built from it | [cmd/harnest/pack_agent.go](../../cmd/harnest/pack_agent.go) | `cmd/harnest/pack_agent_test.go` |
| Creating, loading and upgrading a team's agent | [cmd/harnest/pack_agent_project.go](../../cmd/harnest/pack_agent_project.go) | `cmd/harnest/pack_agent_test.go` |
| Finding, checking and staging the `studio/` folder | [cmd/harnest/pack_agent_studio.go](../../cmd/harnest/pack_agent_studio.go) | `cmd/harnest/pack_agent_studio_test.go` |
| What `studio.yaml` can contain | [internal/studio/setup.go](../../internal/studio/setup.go) | `internal/studio/setup_test.go` |
| What a team may add to an original, and the lock | [internal/packagent/](../../internal/packagent/compose.go) | `internal/packagent/packagent_test.go` |
| Writing and reading the CLI's payload | [internal/packbinary/](../../internal/packbinary/binary.go) | `internal/packbinary/binary_test.go` |
| `pack.yaml` rules | [internal/governance/schema.go](../../internal/governance/schema.go), [load.go](../../internal/governance/load.go) | `internal/governance/governance_test.go` |
| How rules combine and apply | [compose.go](../../internal/governance/compose.go), [apply.go](../../internal/governance/apply.go), [evaluator.go](../../internal/governance/evaluator.go) | `internal/governance/governance_test.go` |
| Python `pack.py` plugins & package checks | [sdk/python/harnest/pack.py](../../sdk/python/harnest/pack.py) | `sdk/python/tests/test_sidecar_and_govern.py` |
| Sidecar enforcement | [internal/sidecar/policy.go](../../internal/sidecar/policy.go), [internal/sidecar/embedded_loop.go](../../internal/sidecar/embedded_loop.go) | `internal/sidecar/server_test.go` |
