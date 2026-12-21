# Packs and branded CLIs: how they work inside

A Harnest pack is a declarative governance and distribution folder (`pack.yaml`
plus optional polyglot hooks, tools, and skills) that lets a company enforce
non-relaxable policies across standalone Harnest Loop agents, embedded
`Runtime` apps, and in-app Google ADK / LangGraph applications. A pack can also
be stamped onto a standalone branded CLI binary (for example `acme`) using pure
Go with zero Python build tooling.

## What a pack is

A pack is one directory rooted by `pack.yaml` (`apiVersion: harnest.dev/pack/v1`):

```yaml
apiVersion: harnest.dev/pack/v1
name: acme-guard
version: 1.0.0
title: Acme Agent Guard
command: acme
governance:
  enforcement: strict        # strict | warn (defaults to strict when governance is set)
  auth:
    mode: jwt                # optional non-anonymous auth floor
  tools:
    allow: []                # optional allowlist
    deny:
      - delete_production_db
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
[governance_types.go](../../internal/agentir/governance_types.go).

A pack folder can also contain:

- `hooks/` — polyglot pack-owned lifecycle hooks (`go`, `wasm`, `python`, or
  generic `process` executable) executed ahead of agent hooks
  (`DefaultPackHookOrder = -1000`). Valid phases cover every canonical runtime
  hook phase (`authenticate`, `before_invoke`, `after_invoke`, `before_model`,
  `after_model`, `before_tool`, `after_tool`, HTTP/MCP/session/feedback phases,
  and `online_eval`).
- `tools/` — Pack-contributed tools exposed to standalone agents and over
  `SidecarProtocol v1` (`pack_tools` in `sidecar.hello`, callable via
  `pack.tool_call`).
- `skills/` — Pack-contributed progressive-disclosure skills.

## Non-relaxable composition (`internal/governance`)

Multiple packs compose deterministically in order via `governance.Compose`
([compose.go](../../internal/governance/compose.go)):

- **Enforcement:** `strict` always overrides `warn`.
- **Auth:** incompatible non-anonymous auth modes fail closed; `requirePQ` ORs
  to stricter; `requiredClaims` unions.
- **Tools:** `deny` overrides `requireApproval`, which overrides `allow`.
  Later packs cannot remove a deny or approval rule introduced by an earlier
  pack.
- **Models:** provider/model allowlists intersect/constrain agent models;
  compile-time validation (`applyModelsFloor` in
  [apply.go](../../internal/governance/apply.go)) fails closed when a native
  model violates pack allowlists.
- **Output policy:** stricter suppression flags win across composed packs.
- **Data & observability:** `protectedStatePrefixes` union, runtime permissions
  intersect, and `requireTelemetry` / `requireTLS` /
  `disallowRemoteWithoutAuth` act as non-relaxable floors.
- **Hooks:** pack hooks are staged into `_harnest_pack_hooks` and appended in
  deterministic pack order ahead of agent-level hooks.

## Runtime enforcement surfaces

1. **Standalone Harnest Loop agents:** `governance.ApplyToDocument` applies the
   composed policy directly to `agent-ir.json` before `goruntime.BuildFull`
   compiles and runs the agent (both `harnest serve/run/compile` and
   `harnest studio`).
2. **Sidecar (`harnest sidecar`):** `internal/sidecar/policy.go` loads and
   composes `--pack` directories (plus any embedded pack stamped inside a
   branded binary) and enforces them on:
   - `policy.before_invoke`, `policy.after_invoke`
   - `policy.before_model`, `policy.after_model`
   - `policy.before_tool`, `policy.after_tool` (including `modified_args` and
     `rewritten_result`)
   - `pack.tool_call` (for Pack-contributed tools)
   - `loop.init` / `loop.run` / `loop.resume` for embedded `Runtime` apps
3. **In-app ADK & LangGraph governance:** `harnest.adk.govern` and
   `harnest.langgraph.govern` invoke the same `policy.*` RPCs over
   `SidecarProtocol v1`.

## Stamped branded CLI binaries

`harnest pack init|validate|build` lives entirely in pure Go
([cmd/harnest/pack.go](../../cmd/harnest/pack.go) and
[cmd/harnest/pack_binary.go](../../cmd/harnest/pack_binary.go)):

```bash
harnest pack init acme --output ./acme-pack
harnest pack validate ./acme-pack
harnest pack build ./acme-pack --output ./dist
```

`harnest pack build` stages the validated pack payload and stamps it onto a
base `harnest` executable (or `--base-binary`) as an appended payload via
[internal/packbinary](../../internal/packbinary/binary.go). On macOS,
`stripMachOSignatureBytes` and `signStampedPackBinary` handle Mach-O signature
updates automatically.

On startup, a stamped binary:

1. Materializes its embedded payload into a content-addressed cache
   (`HARNEST_PACK_CACHE` or the user cache directory).
2. Rebrands the root command name (`manifest.Command`), title, and version, and
   propagates `HARNEST_CLI_NAME` to child processes.
3. Prepends its embedded pack directory ahead of any explicit `--pack` flags
   (`prependEmbeddedPack`), so governance rules cannot be omitted.
4. Attaches embedded pack extensions via `HARNEST_PACK_EXTENSIONS`.

## Where to change the pack system

| To change | Edit | Test in |
| --- | --- | --- |
| `pack.yaml` schema fields | [internal/governance/schema.go](../../internal/governance/schema.go), [internal/agentir/governance_types.go](../../internal/agentir/governance_types.go) | `internal/governance/governance_test.go` |
| Loading & content digests | [internal/governance/load.go](../../internal/governance/load.go) | `internal/governance/governance_test.go` |
| Composition precedence rules | [internal/governance/compose.go](../../internal/governance/compose.go) | `internal/governance/governance_test.go` |
| IR application & hook staging | [internal/governance/apply.go](../../internal/governance/apply.go) | `internal/governance/governance_test.go` |
| Runtime policy evaluation | [internal/governance/evaluator.go](../../internal/governance/evaluator.go), [internal/goruntime/wire_governance.go](../../internal/goruntime/wire_governance.go) | `cmd/harnest/governance_e2e_test.go` |
| CLI subcommands & binary stamping | [cmd/harnest/pack.go](../../cmd/harnest/pack.go), [cmd/harnest/pack_binary.go](../../cmd/harnest/pack_binary.go), [internal/packbinary/](../../internal/packbinary/) | `cmd/harnest/pack_binary_test.go` |
| Sidecar enforcement | [internal/sidecar/policy.go](../../internal/sidecar/policy.go), [internal/sidecar/embedded_loop.go](../../internal/sidecar/embedded_loop.go) | `internal/sidecar/server_test.go` |
