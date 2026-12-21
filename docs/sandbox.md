# Sandbox implementation contract

Sandboxes are optional, explicitly assigned execution capabilities invoked by
authored tools. Only submitted code executes inside the sandbox; the tool's own
process and the Harnest server are not isolated by a sandbox declaration.

## Where sandboxes live

- **Native Go runtime:** `internal/goruntime/sandbox/` implements the sandbox
  executor interface and includes `DockerExecutor`, which executes commands via
  the `docker` CLI using IR resource limits and staged input files.
- **Go SDK (`sdk/go/harnest`):** `RegisterSandbox(SandboxConfig)` declares a
  named sandbox profile in IR, and `RegisterSandboxProvider(name, fn)` registers
  a custom same-process execution backend.
- **Polyglot unit SDKs (`sdk/go/unit`, `@harnest/unit`, `sdk/python/unit`):**
  tools call the assigned sandbox through the unit context (routed over
  `internal/goruntime/hostops` `sandbox.run`), receiving exit status, stdout,
  stderr, and output files.

## Registering a sandbox profile or custom provider in Go

```go
package main

import (
    "context"

    "github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
    harnest.RegisterSandbox(harnest.SandboxConfig{
        Name:     "calculations",
        Provider: "custom",
    })

    harnest.RegisterSandboxProvider("custom", func(ctx context.Context, req harnest.SandboxRequest) (harnest.SandboxResult, error) {
        return harnest.SandboxResult{
            Status:   "ok",
            ExitCode: 0,
            Stdout:   "computed result",
        }, nil
    })
}
```

`SandboxRequest` carries `Name`, `Code`, `Files` (`[]unit.SandboxFile`),
`TimeoutSeconds`, `SessionID`, and `CallID`. `SandboxResult` returns `Status`,
`ExitCode`, `Stdout`, `Stderr`, and `Files`.

## Explicit assignment & least privilege

- Named sandboxes never create model-callable tools automatically. An authored
  tool decides what code to run, validates inputs, and chooses which fields of
  `SandboxResult` to return to the model.
- Sandbox assignments never inherit silently across subagents; each agent lists
  only the sandboxes it is permitted to invoke.
- `SandboxFile` carries bytes or base64 data — never host filesystem paths.
  Providers own path sanitization and artifact cleanup.
- Calls outside an active invocation or for an unassigned sandbox name fail
  closed.

## Provider responsibilities

Custom sandbox backends own:

1. Filesystem, process, and tenant isolation.
2. CPU, memory, and execution-time enforcement (`TimeoutSeconds`).
3. Bounded stdout/stderr capture and explicit status reporting (nonzero exit
   codes fail even with empty stderr; timeouts and output overflows report
   distinct statuses).
4. Network and credential policy enforcement (including DNS rebinding, redirect
   re-checks, and private-network blocking when configured).
5. Cleanup of ephemeral containers/workspaces after completion or cancellation.

`config.yaml` permissions and pack `governance.data.permissions` describe
policy floors and cannot substitute for an enforcing sandbox backend.
