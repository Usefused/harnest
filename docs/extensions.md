# Extensions and lifecycle hooks

Harnest provides two complementary mechanisms for cross-cutting behavior:

1. **Lifecycle hooks** — ordered callbacks registered in Go (`sdk/go/harnest`),
   polyglot `lifecycle/` files, or, for embedded apps, `governance.hooks` in `pack.yaml`.
2. **Harnest Extensions** — reusable packages under `extensions/<name>/`
   (`extension.yaml` with `extension.go` or `extension.py`) that bundle tools, MCP servers,
   subagents, capabilities, and lifecycle hooks.

`harnest extensions init` uses the language of the project it runs in, and Go
in a folder without code, such as a new pack. A Python scaffold
exports `extension:extension` from `extension.py`. The Go compiler reads the
manifest and discovers the declared contribution folders without importing
the Python module. Python units use the host interpreter.

## Go lifecycle hooks (`sdk/go/harnest`)

Register listeners on `DefaultRegistry()` (via package-level functions) in
`agent.go` or `lifecycle/*.go`. Use `harnest.WithOrder(n)` to control execution
order (lower runs first; `pack.yaml` hooks default to `-1000` so rules always run
ahead of agent hooks):

| Phase group | Functions |
| --- | --- |
| Auth | `OnAuthenticate`, `HTTPAgentPrincipal`, `HTTPAgentRuntimePrincipal` |
| Turn / invocation | `BeforeAgent`, `AfterAgent`, `OnEvent`, `OnAgentError` |
| Model | `BeforeModel`, `AfterModel`, `AfterModelMutator`, `OnModelError` |
| Tools | `BeforeTool`, `AfterTool`, `OnToolError` |
| MCP | `BeforeMCP`, `AfterMCP`, `OnMCPError` |
| HTTP | `HTTPScope`, `BeforeHTTP`, `AfterHTTP`, `OnHTTPError` |
| Sessions | `BeforeCreateSession`, `BeforeListSessions`, `OnSessionCreated` |
| Feedback & eval | `BeforeFeedback`, `AfterFeedback`, `OnFeedbackError`, `OnlineEval` |

Example mutating model requests and tool calls in Go:

```go
package main

import (
    "context"

    "github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
    harnest.BeforeModel(func(ctx context.Context, mc harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
        return req.
            HideTools("admin_reset").
            AppendDirective("Cite policy IDs in every answer."), nil
    }, harnest.WithOrder(10))

    harnest.BeforeTool(func(ctx context.Context, tc *harnest.ToolHookContext) error {
        // Rewrite arguments, override output, or call tc.Finish(...) to short-circuit.
        return nil
    })
}
```

## Hooks in the `lifecycle/` folder

`lifecycle/` is the only folder for hooks. Files in different languages can sit
side by side, and none of them has to match the root agent's language:

- **Go (`github.com/usefused/harnest/sdk/go/harnest`):** register listeners in
  `init()`, for example `harnest.BeforeModel(fn)`.
- **TypeScript / JS (`@harnest/unit`):** `export default lifecycle.beforeModel(fn)`
- **Python (`harnest`):** `@lifecycle.before_model`

Choose the project's language once, with `harnest init --lang`. Every
`harnest add` command then writes that language. Files in another language are
yours to write by hand.

The folder also accepts private hooks that no phase calls by itself; the host
invokes them by name. Declare them with `harnest.NewHook` or
`harnest.NewHookFunc` in Go, `@hook` in Python, `hook()` in TypeScript, or as a
`.yaml` or `.wasm` unit.

Earlier versions also read `hooks/`. The compiler now stops with an error if
hook files are left there, and `harnest upgrade` moves them.

## Go Harnest Extensions (`extensions/<name>/`)

Create a reusable extension using `harnest.NewExtension(name, version)`:

```go
package billingext

import "github.com/usefused/harnest/sdk/go/harnest"

func New() *harnest.Extension {
    return harnest.NewExtension("billing", "0.1.0").
        Capabilities("content.tools").
        ContributeTools(
            harnest.Tool("get_invoice", "Fetch invoice details.", getInvoice),
        )
}
```

Register it with `harnest.RegisterExtension(billingext.New())`. Extensions can
contribute tools (`ContributeTools`), MCP servers (`NewMCPServer`), subagents,
declared peer dependencies (`Requires`), and lifecycle hook functions.

Declarative extensions under `extensions/<name>/` may also ship `extension.yaml`,
`mcp/*.yaml`, and `skills/*/SKILL.md` discovered automatically by
`internal/agentir`.

## Providers & runtime policies in Go

`sdk/go/harnest/providers.go` exposes registration functions for runtime
backends and policies:

- **Stores:** `RegisterSessionStore`, `RegisterProtectedStateKeys`,
  `RegisterAssetStore`, `RegisterMemoryStore`, `RegisterDurabilityStore`,
  `RegisterDurabilityCodec`, `RegisterCustomStore`
- **Credentials & skills:** `RegisterCredentialProvider`,
  `RegisterScopedCredentialProvider`, `RegisterSkillSource`
- **Background work:** `RegisterSmallModel(m)`, `RegisterDecisionModel(m)`,
  `RegisterSkillsImprovement(cfg)`
- **Output policy & telemetry:** `RegisterOutputPolicy(harnest.OutputPolicy{...})`,
  `RegisterTelemetryExporter(exp)`, `ConfigureFeedback(cfg)`
- **Server & lifecycle:** `RegisterServerConfig(cfg)`,
  `RegisterHTTPRoute(pattern, handler)`, `RegisterResource(name, res)`
- **Sandboxes:** `RegisterSandbox(cfg)`, `RegisterSandboxProvider(name, fn)`

### Output policy

`harnest.OutputPolicy` controls which internal execution signals become public
events (defaults are privacy-safe):

- `ToolActivity` (`true`)
- `SubagentMessages` (`false`)
- `Thinking` (`false`)
- `DecisionResults` (`false`)
- `AgentMetadataMode` (`""` | `"normalized"` | `"suppress"` | `"raw"`)

In embedded apps, `governance.output` in `pack.yaml` can set stricter limits that the agent cannot relax.

### Managed resources

Implement `harnest.ManagedResource` (`Start(ctx)` / `Close(ctx)`) and pass it to
`harnest.RegisterResource(name, res)` for deterministic startup before serving
and graceful shutdown on exit.

### Telemetry exporters

Implement `harnest.SpanExporter` (`ExportSpans(ctx, spans)` / `Shutdown(ctx)`)
and register it via `harnest.RegisterTelemetryExporter(exp)`. Standard OTLP
endpoints configured in the environment remain additive.

## Company hooks

For agents that teams create with a company CLI, put the hooks in the agent that
the company compiles. They run in every agent made from it, and teams cannot
change them.

For embedded `Runtime` apps and in-app ADK/LangGraph governance, declare
`governance.hooks` in `pack.yaml` with `kind: go`, `wasm`, `python`, or
`process`. `internal/governance/apply.go` stages them under
`_harnest_pack_hooks` with `DefaultPackHookOrder = -1000` so they run ahead of
agent hooks. See [codebase/packs.md](codebase/packs.md).
