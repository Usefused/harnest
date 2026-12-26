# Packs and branded CLIs: how they work inside

A Harnest pack is a declarative governance, project-lifecycle, and distribution folder (`pack.yaml` plus optional `pack.go`, `pack.py`, polyglot hooks, tools, wheels, and coding-IDE skills) that lets a company enforce non-relaxable policies across standalone Harnest Loop agents, embedded `Runtime` apps, and existing Google ADK / LangGraph applications. A pack can also be stamped onto a standalone branded CLI binary (for example `acme`) using pure Go with zero Python build tooling.

## An agent as a pack

This is the main way to make a company CLI. It needs no `pack.yaml`; the rest of this page covers that older format, which still governs ADK and LangGraph apps, adds Studio screens and defines company commands.

1. `harnest init support-agent --pack` writes `pack: true` next to `kind: Agent`. `serve`, `run` and `test` treat the agent like any other.
2. `harnest compile support-agent --output ./dist/acme` calls `compilePackAgent` ([pack_agent.go](../../cmd/harnest/pack_agent.go)). It builds the agent once to check it, then stamps its files and its compiled definition (`original-ir.json`) onto the Harnest executable. The CLI takes its name from the output file. It has no command that runs the original.
3. `acme init sales` ([pack_agent_project.go](../../cmd/harnest/pack_agent_project.go)) writes `config.yaml`, `agent-card.yaml`, the package lists (`package.json`, `pyproject.toml`) and `harnest-packs.lock`, which names the pack, its version, the CLI and the digest of the original.

**Loading.** `engine.LoadBundle` asks a `SourceResolver` ([source.go](../../engine/source.go)) for the complete agent. For an agent made from a pack, the CLI combines both folders into a temporary one, which it deletes when the process ends. `Bundle.Directory` is that copy. `Bundle.ProjectDir` is the team's folder: local data, `.harnest/`, file watching and Studio edits use it. Code that writes or stores anything must use `ProjectDir`.

**Enforcement** happens in two places in [internal/packagent/](../../internal/packagent/compose.go):

- `Compose` works on files. A team can add resources and fill in empty settings. It cannot reuse a resource name in any language, set root files, `lifecycle/` or `extensions/`, or call hook registrations from a Go tool file.
- `Verify` works on the compiled agent. It compares every tool, agent, skill, hook and lifecycle feature with `original-ir.json`, so a Python function that takes the name of an original tool is found whatever its file is called.

Standard `harnest` refuses an agent made from a pack. A CLI with another digest asks for `acme upgrade`, so a team decides when its agent changes. The original is not in the team's folder, but it is not secret: `acme show` prints it, and anyone with the CLI can extract it.

**Go.** The CLI contains the original's Go code as a finished program for its platform (`stageOriginalGoApp` in [pack_agent_goapp.go](../../cmd/harnest/pack_agent_goapp.go)). A team needs Go only when it adds Go files, because both sides then become one program. A compiled folder is complete: any Harnest can run it, without Go or the company CLI.

**Limits.** TypeScript files of the original are still bundled by the team, which needs Node and esbuild. For a dependency that both sides use, the original's Go version wins, while npm and Python packages come from the team's own lists.

## What a pack.yaml folder is

A pack is one directory rooted by `pack.yaml` (`apiVersion: harnest.dev/pack/v1`):

```yaml
apiVersion: harnest.dev/pack/v1
name: acme-guard
version: 1.0.0
title: Acme Agent Guard
description: Company governance, lifecycle templates, and coding-IDE skills.
command: acme
skills:
  - skills/acme-standards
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

A pack folder can also contain:

- `pack.go` — optional pure-Go project lifecycle and command definitions built
  on `github.com/usefused/harnest/sdk/go/pack` ([sdk/go/pack/](../../sdk/go/pack/pack.go))
  and executed offline by [internal/packengine/](../../internal/packengine/compiler.go):
  - `Initialize(func(*Context) (*ChangePlan, error))` — scaffolds defaults/CI/config
    during `harnest upgrade --governance ...` on a new agent (or `<command> init --option key=value`).
  - `Migration(from, to, func(*Context) (*ChangePlan, error))` — upgrades
    existing agent repos safely via `harnest upgrade` (BFS shortest migration
    chain across registered versions).
  - `Command(name, help, func(*CommandContext) error)` — registers company CLI
    subcommands invoked via `harnest pack run PACK <cmd>` or directly as
    `<command> <cmd>` on a stamped binary (reserved built-in CLI names are
    rejected).
  - `AddSkills(...)` / `AddPackages(...)` — code-first declarations merged with
    `pack.yaml`.
  - Declarative `ChangePlan` operations (`Files().WriteText|FromTemplate|FromFile|Delete`,
    `YAML().Set|RenameKey`) with `IfMissing` / `Managed` ownership tracked in
    `harnest-packs.lock` via SHA-256 digests (`CREATE` / `UPDATE` / `DELETE` /
    `REVIEW`). User-modified files or YAML keys are never overwritten; upgrades
    emit `REVIEW` warnings instead.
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
- `tools/` — Pack-contributed tools exposed to standalone agents and over
  `SidecarProtocol v1` (`pack_tools` in `sidecar.hello`, callable via
  `pack.tool_call`).
- `skills/` — kebab-case coding-IDE skill folders containing `SKILL.md`,
  merged into `harnest skills show|install --governance ...` and stamped binaries.
- `wheels/` — optional bundled Python `.whl` assets referenced by `packages:`;
  staged into `<cache>/wheels/` on stamped binary extraction and advertised via
  `pack_details[].wheels_dir`.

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

## An agent keeps its packs

`harnest-packs.lock` names the packs an agent was created with. `requireLockedPacks`
([pack_required.go](../../cmd/harnest/pack_required.go)) runs before every build
(`compile`, `test`, `run`, `serve`) and fails when a named pack is neither embedded
in the CLI nor passed with `--governance`. It compares names only, so a newer pack can
build an agent that has not been upgraded yet.

- `harnest upgrade --governance PATH`, and `init` in a company CLI, record every pack with a
  `pack.go`, and every pack with governance rules. A pack with neither, such as a Studio theme, is not recorded.
- A pack without `pack.go` is recorded with `schemaVersion: 0`. If it gains a
  `pack.go` later, `harnest upgrade` runs its `Initialize` hook.
- Studio passes its packs to the commands it starts (`withPackArgs` in
  [jobs.go](../../internal/studio/jobs.go)).

This prevents accidents, not tampering: anyone who can edit the project can also
remove the entry from the lock.

## Runtime enforcement surfaces

1. **Standalone Harnest Loop agents:** `governance.ApplyToDocument` applies the
   composed policy directly to `agent-ir.json` before `goruntime.BuildFull`
   compiles and runs the agent (both `harnest serve/run/compile` and
   `harnest studio`).
2. **Sidecar (`harnest sidecar`):** `internal/sidecar/policy.go` loads and
   composes `--governance` directories (plus any embedded pack stamped inside a
   branded binary) and enforces them on:
   - `policy.before_invoke`, `policy.after_invoke`
   - `policy.before_model`, `policy.after_model`
   - `policy.before_tool`, `policy.after_tool` (including `modified_args` and
     `rewritten_result`)
   - `pack.tool_call` (for Pack-contributed tools)
   - `sidecar.hello` returns `pack_details` (`dir`, `packages`, `has_pack_py`,
     `enforcement`, `wheels_dir`) so Python SDKs auto-load stamped-binary
     `pack.py` plugins and verify required packages even when `pack=` is omitted.
   - `loop.init` / `loop.run` / `loop.resume` / `loop.host_call` for embedded
     `Runtime` apps (including reverse `unit.resume` calls).
3. **In-app ADK & LangGraph governance:** unified `harnest.Runtime(target, pack=...)`,
   `harnest.govern`, `harnest.adk.govern`, and `harnest.langgraph.govern` share
   one governance path invoking the same `policy.*` RPCs over `SidecarProtocol v1`.

## Stamped branded CLI binaries

`harnest pack init|validate|run|build`, `harnest upgrade --governance`,
and `harnest skills --governance` live entirely in pure Go
([cmd/harnest/pack.go](../../cmd/harnest/pack.go),
[cmd/harnest/pack_binary.go](../../cmd/harnest/pack_binary.go), and
[cmd/harnest/upgrade.go](../../cmd/harnest/upgrade.go)):

```bash
harnest pack init acme --go --output ./acme-pack
harnest pack validate ./acme-pack
harnest pack run ./acme-pack whoami ./sales
harnest pack build ./acme-pack --output ./dist
```

`harnest pack build` stages the validated pack payload (precompiling Go hooks
into `_prebuilt_hooks/` and `pack.go` into `_prebuilt_pack_runner`, staging
`wheels/*.whl`, and recording `skills`, `commands`, `requirements`, and
`protectedPackages`) and stamps it onto a base `harnest` executable (or
`--base-binary`) as an appended payload via
[internal/packbinary](../../internal/packbinary/binary.go). On macOS,
`stripMachOSignatureBytes` and `signStampedPackBinary` handle Mach-O signature
updates automatically.

On startup, a stamped binary:

1. Materializes its embedded payload into a content-addressed cache
   (`HARNEST_PACK_CACHE` or the user cache directory).
2. Rebrands the root command name (`manifest.Command`), title, and version,
   registers custom `pack.go` subcommands, and propagates `HARNEST_CLI_NAME` to
   child processes.
3. Prepends its embedded pack directory ahead of any explicit `--governance` flags
   (`prependEmbeddedPack`), so governance rules cannot be omitted.
4. Leaves out the `pack` command group. Only standard `harnest` creates and builds packs.
5. Merges embedded pack `skills` into `<command> skills show|install`.
6. Attaches embedded pack extensions via `HARNEST_PACK_EXTENSIONS`.

## Where to change the pack system

| To change | Edit | Test in |
| --- | --- | --- |
| `pack.yaml` schema fields | [internal/governance/schema.go](../../internal/governance/schema.go), [internal/agentir/governance_types.go](../../internal/agentir/governance_types.go) | `internal/governance/governance_test.go` |
| Loading, `skills`/`packages` checks & digests | [internal/governance/load.go](../../internal/governance/load.go) | `internal/governance/governance_test.go` |
| Composition precedence rules | [internal/governance/compose.go](../../internal/governance/compose.go) | `internal/governance/governance_test.go` |
| IR application & hook staging | [internal/governance/apply.go](../../internal/governance/apply.go) | `internal/governance/governance_test.go` |
| `pack: true` and the company CLI built from it | [cmd/harnest/pack_agent.go](../../cmd/harnest/pack_agent.go) | `cmd/harnest/pack_agent_test.go` |
| What a team may add to an original | [internal/packagent/](../../internal/packagent/compose.go) | `internal/packagent/packagent_test.go` |
| Which builds need a pack | [cmd/harnest/pack_required.go](../../cmd/harnest/pack_required.go) | `cmd/harnest/pack_required_test.go` |
| Runtime policy evaluation | [internal/governance/evaluator.go](../../internal/governance/evaluator.go), [internal/goruntime/wire_governance.go](../../internal/goruntime/wire_governance.go) | `cmd/harnest/governance_e2e_test.go` |
| Pure-Go `pack.go` SDK & runner protocol | [sdk/go/pack/](../../sdk/go/pack/pack.go) | `sdk/go/pack/pack_test.go` |
| `pack.go` compiler, lock & apply engine | [internal/packengine/](../../internal/packengine/compiler.go) | `internal/packengine/packengine_test.go` |
| Python `pack.py` plugins & package checks | [sdk/python/harnest/pack.py](../../sdk/python/harnest/pack.py) | `sdk/python/tests/test_sidecar_and_govern.py` |
| CLI subcommands, `upgrade` & binary stamping | [cmd/harnest/pack.go](../../cmd/harnest/pack.go), [cmd/harnest/pack_binary.go](../../cmd/harnest/pack_binary.go), [cmd/harnest/upgrade.go](../../cmd/harnest/upgrade.go), [internal/packbinary/](../../internal/packbinary/) | `cmd/harnest/pack_binary_test.go` |
| Sidecar enforcement | [internal/sidecar/policy.go](../../internal/sidecar/policy.go), [internal/sidecar/embedded_loop.go](../../internal/sidecar/embedded_loop.go) | `internal/sidecar/server_test.go` |
