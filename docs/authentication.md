# Authentication and downstream credentials

Harnest keeps request authentication, verified caller identity, and downstream
credentials connected without leaking secrets into prompts, session state,
checkpoints, logs, or model-visible tool arguments.

```text
HTTP/WebSocket request
  -> OnAuthenticate (Go lifecycle hook) / pack auth floor
  -> AuthPrincipal (user_id, claims, opaque Credentials)
  -> CredentialRequest.Principal
  -> RegisterCredentialProvider / RegisterScopedCredentialProvider
  -> trusted outbound client
```

## Declarative auth & pack floors

Zero-code agents configure server auth mode and environment variable names in
`config.yaml` / `server.yaml` using exact `${NAME}` references. An agent
made from a pack keeps the auth settings of the original. For embedded apps,
`pack.yaml` can set a minimum that the agent cannot relax:

```yaml
governance:
  auth:
    mode: jwt
    requirePQ: true
    requiredClaims:
      tenant_id: "*"
```

When `pack.yaml` specifies a non-anonymous auth mode, `governance.ApplyToDocument`
([apply.go](../internal/governance/apply.go)) installs it when omitted and
rejects any agent configuring a weaker or incompatible mode.

## Authenticate requests in Go (`sdk/go/harnest`)

In a Go-authored agent (`agent.go` or `lifecycle/*.go`), register an
authentication listener with `harnest.OnAuthenticate`:

```go
package main

import (
    "context"
    "errors"

    "github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
    harnest.OnAuthenticate(func(ctx context.Context, req harnest.AuthRequest) (*harnest.AuthPrincipal, error) {
        token := req.Headers["authorization"]
        claims, err := verifyToken(ctx, token)
        if err != nil {
            return nil, errors.New("unauthorized")
        }
        return &harnest.AuthPrincipal{
            UserID: claims.Subject,
            Claims: map[string]any{"tenant_id": claims.TenantID},
        }, nil
    }, harnest.WithOrder(10))
}
```

Multiple `OnAuthenticate` listeners form an ordered pipeline (`WithOrder`). A
later listener may enrich or replace the principal with the same `UserID`;
changing an established identity fails closed.

For HTTP agent-level identity resolution, register
`harnest.HTTPAgentPrincipal` or `harnest.HTTPAgentRuntimePrincipal`.

## Opaque `Credential` & downstream providers

`harnest.Credential` wraps a raw secret string so `String()`, `GoString()`, and
`MarshalJSON()` always emit `"[REDACTED]"`. Only explicit `cred.Reveal()`
returns the underlying secret value when constructing an outbound request.

Register a scoped provider using `harnest.RegisterScopedCredentialProvider`
(recommended) or `harnest.RegisterCredentialProvider`:

```go
package main

import (
    "context"

    "github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
    harnest.RegisterScopedCredentialProvider(func(ctx context.Context, req harnest.CredentialRequest) (harnest.Credential, error) {
        token, err := exchangeToken(ctx, req.Principal, req.Audience, req.Scopes)
        if err != nil {
            return harnest.Credential{}, err
        }
        return harnest.NewCredential(token), nil
    })
}
```

`CredentialRequest` carries `Name`, `Audience`, `Scopes`, `Framework`,
`AgentName`, `InvocationID`, `SessionID`, and `Principal` (`AuthPrincipal`). It
never contains raw request headers, cookies, prompts, or bodies.

## Accessing credentials from polyglot units

Polyglot folder units resolve scoped credentials through the runtime's reverse
host callback (`internal/goruntime/hostops`) instead of reading ambient secrets:

- **Go unit (`sdk/go/unit`):** `ctx.Credentials.Resolve(...)`
- **TypeScript / JS (`@harnest/unit`):** `await ctx.credentials.resolve(...)`
- **Python stdlib unit (`unit`):** `ctx.credentials.resolve(...)`

Never accept an audience or token as a model-generated tool argument.

## Secret and persistence boundary

- Harnest never copies principal credential maps or resolved credential values
  into prompts, session state, checkpoints, task payloads, traces, events, or
  logs.
- Private invocation bindings are revoked when each request or turn ends.
- Queued background tasks and cron jobs store authorization intent or grant
  references, not resolved credentials; resolve a fresh credential when the
  task executes.
- After trusted code calls `Reveal()`, configure HTTP client logging to redact
  `Authorization` headers.
