# Multimodal content and assets

Harnest handles multimodal agent input, tool output, and durable session-scoped
binary assets directly in the pure-Go runtime (`internal/goruntime/assets`,
`internal/goruntime/httpserver`, and `internal/goruntime/llm`).

## Supported media types & transient defaults

Incoming requests on `/responses`, `/live`, and `/agui` accept structured
content parts for `text`, `image`, `audio`, `video`, and `file`. By default,
inline base64 media is **transient** for the current turn:

```json
{
  "sessionId": "demo",
  "input": [
    { "type": "text", "text": "What is visible in this screenshot?" },
    { "type": "image", "mediaType": "image/png", "data": "<base64>" }
  ]
}
```

Transient inline bytes are sent to the immediate model call and are not copied
into session history, logs, traces, or audit records. Session message
projections retain ordering with a lightweight attachment placeholder rather than
the raw base64 payload.

| Part kind | Typical reader | Notes |
| --- | --- | --- |
| `image` | Model | JPEG, PNG, GIF, WebP |
| `audio` | Model | WAV, M4A, MP3, WebM |
| `video` | Model | MP4, WebM |
| `file` | Model (PDF/images) or authored tool | Arbitrary MIME types download with `Content-Disposition: attachment` |

## Uploading and referencing durable assets

For files larger than the inline request limit (1 MB default via
`limits.maxRequestBytes`), upload bytes through the HTTP asset endpoints:

- `POST /sessions/{sessionId}/assets` — raw request body with `Content-Type`
  header; returns an opaque session-scoped asset reference (`assetId`).
- `GET /sessions/{sessionId}/assets/{assetId}` — downloads the asset (supports
  bounded range requests).
- `HEAD /sessions/{sessionId}/assets/{assetId}` — returns asset metadata.
- `DELETE /sessions/{sessionId}/assets/{assetId}` — deletes the asset.

Pass the returned opaque reference in subsequent turn inputs so raw bytes never
inflate JSON chat payloads or LLM history.

## Custom `AssetStore` in Go (`sdk/go/harnest`)

By default, standalone runtimes install a bounded process-local asset store.
For durable production media storage (S3, GCS, Azure Blob, database), implement
`harnest.AssetStore` and register it in `agent.go` or `lifecycle/*.go`:

```go
package main

import (
    "context"

    "github.com/usefused/harnest/sdk/go/harnest"
)

type customAssetStore struct{}

func (s *customAssetStore) Put(ctx context.Context, req harnest.AssetPutRequest) (*harnest.AssetRecord, error) {
    // Store req.Data scoped to req.UserID and req.SessionID and return metadata.
    ...
}

func (s *customAssetStore) Get(ctx context.Context, assetID string) (*harnest.AssetRecord, error) {
    ...
}

func (s *customAssetStore) Delete(ctx context.Context, assetID string) error {
    ...
}

func init() {
    harnest.RegisterAssetStore(&customAssetStore{})
}
```

`AssetRecord` carries `ID`, `SessionID`, `UserID`, `Filename`, `MimeType`,
`SizeBytes`, `Data`, and `CreatedAt`. Production implementations must enforce
user-and-session ownership checks on every read and delete so an `assetId` can
never cross tenant or session boundaries.

## Accessing assets from polyglot units

Tools, tasks, and hooks access session-scoped assets through the unit context
(backed by reverse host callbacks in `internal/goruntime/hostops`):

- **Go unit (`sdk/go/unit`):** `ctx.Assets`
- **TypeScript / JS (`@harnest/unit`):** `ctx.assets`
- **Python stdlib unit (`unit`):** `ctx.assets`

Every call is automatically scoped to the active authenticated user and session;
calls outside an active invocation fail closed.

## Schema validation for tool inputs & outputs

Declare typed media/asset parameters using JSON Schema on your tool definitions:

- **Go:** struct tags / `harnest.Tool[In](name, desc, fn)`
- **TypeScript / JS (`@harnest/unit`):** `s.object({ ... })` schema builder
- **Python stdlib unit (`unit`):** type annotations inspected by the AST
  `describe` loader

Tools return lightweight asset references (`assetId`, `mime_type`, metadata)
rather than embedding large base64 blobs in model-facing JSON responses.
