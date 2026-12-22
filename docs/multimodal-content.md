# Multimodal content and assets

Harnest handles multimodal agent input, tool output, and durable session-scoped
binary assets directly in the pure-Go runtime (`internal/goruntime/assets`,
`internal/goruntime/httpserver`, and `internal/goruntime/llm`).

## Supported media types & transient defaults

Default chat agents on `/responses`, `/live`, and `/agui` accept structured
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

Supported media stays available to model calls throughout the current request,
including steps after tool calls. Each step can send the media to the configured
model and incur input tokens. History, traces and approval checkpoints retain
ordered attachment metadata without the bytes. A resumed request or later turn
needs a fresh attachment reference to access the data again.

When a message includes a CSV, the default agent gets a temporary `read_csv`
tool for that message's files. It can inspect headers and the record count,
request selected columns by position, or calculate a sum and rank groups
locally. Only requested results go to the model. The built-in tool exposes a
receipt to hooks, the Playground and saved history. Values the model includes
in its answer remain part of the conversation.

The reader expects comma-separated UTF-8 text with a header and consistent
record widths. It supports quoted fields and a UTF-8 BOM. Records are limited
to 256 columns and 1 MiB. Pages contain up to 200 rows and 32 KiB of JSON.
Sums cover all records, accept plain decimals and support up to 200 groups.
Invalid data or oversized results produce an error instead of a partial total.

An authored `read_csv` takes precedence and keeps its own output and approval
rules. Authored tools can access other inline files through a temporary ID
during the invocation. Their output can enter the transcript, so return only
the information needed for the task. Agents with an explicit input schema
continue to use their own JSON contract.

| Part kind | Typical reader | Notes |
| --- | --- | --- |
| `image` | Model | JPEG, PNG, GIF, WebP |
| `audio` | Model | WAV, M4A, MP3, WebM |
| `video` | Model | MP4, WebM |
| `file` | Model (PDF/images), built-in CSV reader or authored tool | Arbitrary MIME types download with `Content-Disposition: attachment` |

## Uploading and referencing durable assets

For files larger than the inline request limit (1 MB default via
`limits.maxRequestBytes`), upload bytes through the HTTP asset endpoints:

- `POST /sessions/{sessionId}/assets` accepts raw bytes with a `Content-Type`
  header and returns a session-scoped `assetId`. Supply `X-Asset-Filename` or a
  `Content-Disposition` filename to preserve the basename.
- `GET /sessions/{sessionId}/assets/{assetId}` — downloads the asset (supports
  bounded range requests).
- `HEAD /sessions/{sessionId}/assets/{assetId}` — returns asset metadata.
- `DELETE /sessions/{sessionId}/assets/{assetId}` — deletes the asset.

Pass `{"type":"file","assetId":"<assetId>"}` as an input part in the same
session. Harnest resolves the stored type and filename. To show the media
again, include its ID explicitly on the next turn. The Playground uploads
selected files when you send a message and uses these references.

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
