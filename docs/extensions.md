# Extensions and lifecycle hooks

Harnest provides two complementary mechanisms for cross-cutting behavior:

1. **Lifecycle hooks** — ordered callbacks registered in Go (`sdk/go/harnest`),
   or in polyglot `lifecycle/` files.
2. **Harnest Extensions** — reusable packages under `extensions/<name>/`
   (`extension.yaml` with `extension.go` or `extension.py`) that bundle tools, MCP servers,
   subagents, capabilities, and lifecycle hooks.

`harnest extensions init` uses the language of the project it runs in, and Go
in a folder without code. A Python scaffold
exports `extension:extension` from `extension.py`. The Go compiler reads the
manifest and discovers the declared contribution folders without importing
the Python module. Python units use the host interpreter.

## Go lifecycle hooks (`sdk/go/harnest`)

Register listeners on `DefaultRegistry()` (via package-level functions) in
`agent.go` or `lifecycle/*.go`. Use `harnest.WithOrder(n)` to control execution
order (lower runs first). The rules in `config.yaml` always run before every hook:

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
- **TypeScript / JS (`@harnest/sdk`):** `export default lifecycle.beforeModel(fn)`
- **Python (`harnest.sdk`):** `@lifecycle.before_model`

Choose the project's language once, with `harnest init --lang`. Every
`harnest add` command then writes that language. Files in another language are
yours to write by hand.

The folder also accepts private hooks that no phase calls by itself; the host
invokes them by name. Declare them with `harnest.NewHook` or
`harnest.NewHookFunc` in Go, `@hook` in Python, `hook()` in TypeScript, or as a
`.wasm` unit.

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

`harnest.Lifecycle` (and `reg.Lifecycle()`) provides the unified registration
surface for phase hooks, background features, typed portable providers, and
runtime policies:

- **Stores:** `Lifecycle.SessionStore`, `Lifecycle.AssetStore`,
  `Lifecycle.MemoryStore`, `Lifecycle.DurabilityStore`,
  `Lifecycle.DurabilityCodec`, `Lifecycle.CustomStore`,
  `Lifecycle.ProtectedStateKeys` (native Go interface registrars such as
  `RegisterSessionStore` and `RegisterMemoryStore` also live in `providers.go`)
- **Models, credentials & skills:** `Lifecycle.ModelProvider`,
  `Lifecycle.ModelLifecycle`, `Lifecycle.Credentials`, `Lifecycle.SkillSource`
- **Background work:** `Lifecycle.SmallModel(m)`, `Lifecycle.DecisionModel(m)`,
  `Lifecycle.Memory(cfg)`, `Lifecycle.Compaction(cfg)`,
  `Lifecycle.EvalsImprovement(cfg)`, `Lifecycle.SkillsImprovement(cfg)`
- **Output policy & telemetry:** `Lifecycle.OutputPolicy(harnest.OutputPolicy{...})`,
  `Lifecycle.Telemetry(hooks)`, `Lifecycle.ConfigureFeedback(cfg)`
- **Server, sandboxes & resources:** `Lifecycle.ServerConfig(cfg)`,
  `Lifecycle.HTTPRoute(pattern, fn)`, `Lifecycle.Resource(name, hooks)`,
  `Lifecycle.Sandbox(cfg)`, `Lifecycle.SandboxProvider(name, fn)`

### Output policy

`harnest.OutputPolicy` controls which internal execution signals become public
events (defaults are privacy-safe):

- `ToolActivity` (`true`)
- `SubagentMessages` (`false`)
- `Thinking` (`false`)
- `DecisionResults` (`false`)
- `AgentMetadataMode` (`""` | `"normalized"` | `"suppress"` | `"raw"`)

### Managed resources

Implement `harnest.ManagedResource` (`Start(ctx)` / `Close(ctx)`) and pass it to
`harnest.RegisterResource(name, res)` for deterministic startup before serving
and graceful shutdown on exit.

### Telemetry exporters

Implement `harnest.SpanExporter` (`ExportSpans(ctx, spans)` / `Shutdown(ctx)`)
and register it via `harnest.RegisterTelemetryExporter(exp)`. Standard OTLP
endpoints configured in the environment remain additive.

## Company hooks

Put hooks that every team needs in the agent that your company compiles as a
pack. They run in every agent that teams create with the company CLI, where teams
cannot change them, and in ADK and LangGraph apps that add the pack with
`govern(app, pack="acme")`. See [frameworks.md](frameworks.md).
