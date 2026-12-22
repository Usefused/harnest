// Package wire exercises chat uploads, provider delivery and attachment privacy through a running native CLI.
package wire

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/contracts/engine"
	"harnest.dev/harnest/contracts/fakellm"
)

const (
	chatPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	chatPDF = "%PDF-1.4\n1 0 obj << /Type /Pages /Count 1 >> endobj\n2 0 obj << /Type /Page >> endobj\n%%EOF\n"
	chatCSV = "branch,units,internal_header\r\n\"Pine, East\",17,private-canary\r\nQuarry,23,private-canary\r\n"
)

// TestChatAttachments verifies the actual model wire format and the absence of replay on every transport.
func TestChatAttachments(t *testing.T) {
	// Each case gets a fresh conversation and a fresh capture of provider requests.
	for _, transport := range []string{"json", "stream", "agui", "live"} {
		// Exercise the same mixed content in each transport envelope.
		t.Run(transport, func(t *testing.T) {
			eng, fake := core(t, fakellm.Text("seen"))
			sid := newSession(t, eng)
			id := uploadNamedFile(t, eng, sid, "application/pdf", "café.pdf", []byte(chatPDF))
			input := []any{
				map[string]any{"type": "text", "text": "Compare"},
				map[string]any{"type": "image", "mediaType": "image/png", "data": chatPNG},
				map[string]any{"type": "text", "text": "with"},
				map[string]any{"type": "file", "assetId": id},
			}
			sendChatParts(t, eng, sid, transport, input)
			calls := fake.Requests()
			// A successful HTTP response alone cannot prove the model saw the attachment.
			if len(calls) != 1 {
				t.Fatalf("provider calls = %d, want 1", len(calls))
			}
			checkProviderParts(t, calls[0].Raw)
			checkChatPrivacy(t, eng, sid, id)
			postResponse(t, eng, map[string]any{"sessionId": sid, "input": "Continue"})
			calls = fake.Requests()
			// A later turn must retain context without sending either file again.
			if len(calls) != 2 || !bytes.Contains(calls[1].Raw, []byte("Compare")) {
				t.Fatal("expected a second model request with the prior conversation")
			}
			assertNoAttachmentData(t, calls[1].Raw)
			// Explicit references remain downloadable after the user turn completes.
			_, raw := doHTTP(t, eng, http.MethodGet, "/sessions/"+sid+"/assets/"+id, nil, nil)
			if string(raw) != chatPDF {
				t.Fatal("using a stored file changed its bytes or prematurely deleted it")
			}
		})
	}
}

// uploadNamedFile exercises the browser's Unicode filename header and the download metadata.
func uploadNamedFile(t *testing.T, eng *engine.Engine, sid, media, name string, data []byte) string {
	t.Helper()
	path := "/sessions/" + sid + "/assets"
	headers := map[string]string{"Content-Type": media, "Content-Disposition": mime.FormatMediaType("attachment", map[string]string{"filename": name})}
	resp, raw := doHTTP(t, eng, http.MethodPost, path, data, headers)
	var uploaded struct{ AssetID, Filename string }
	// The name must survive both storage and response serialization.
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &uploaded) != nil || uploaded.AssetID == "" || uploaded.Filename != name {
		t.Fatalf("upload %s status=%d filename=%q", name, resp.StatusCode, uploaded.Filename)
	}
	head, _ := doHTTP(t, eng, http.MethodHead, path+"/"+uploaded.AssetID, nil, nil)
	_, params, err := mime.ParseMediaType(head.Header.Get("Content-Disposition"))
	// Metadata lookups must use the same safe Unicode filename as full downloads.
	if err != nil || params["filename"] != name {
		t.Fatalf("HEAD filename=%q err=%v", params["filename"], err)
	}
	return uploaded.AssetID
}

// sendChatParts checks completion and verifies that private tool results never reach the client.
func sendChatParts(t *testing.T, eng *engine.Engine, sid, transport string, input []any) {
	t.Helper()
	payload := map[string]any{"sessionId": sid, "input": input}
	// Stream and socket paths must reach a terminal event before inspecting provider calls.
	switch transport {
	case "json":
		body := postResponse(t, eng, payload)
		assertNoAttachmentData(t, []byte(mustMarshalString(body)))
	case "stream":
		payload["stream"] = true
		_, events := postSSE(t, eng, "/responses", payload)
		assertPrivateFrames(t, events)
		// A failed stream may also have returned HTTP 200.
		if !hasSSEEvent(events, "response.completed") {
			t.Fatal("attachment stream did not complete")
		}
	case "agui":
		_, events := postSSE(t, eng, "/agui", map[string]any{"threadId": sid, "messages": []any{map[string]any{"role": "user", "content": input}}})
		assertPrivateFrames(t, events)
		// Require successful completion of the AG-UI run.
		if !hasSSEEvent(events, "RUN_FINISHED") {
			t.Fatal("AG-UI attachment run did not complete")
		}
	case "live":
		sendLiveParts(t, eng, sid, input)
	}
}

// assertPrivateFrames checks intermediate tool events as well as the final answer.
func assertPrivateFrames(t *testing.T, events []sseEvent) {
	t.Helper()
	// Neither AG-UI nor ordinary SSE may publish transient payloads.
	for _, event := range events {
		assertNoAttachmentData(t, []byte(event.Data))
	}
}

// sendLiveParts checks every WebSocket frame through response.completed for attachment disclosures.
func sendLiveParts(t *testing.T, eng *engine.Engine, sid string, input []any) {
	t.Helper()
	ws, err := dialWS(eng.BaseURL, "/live")
	// Connect to the real CLI socket, not a handler stub.
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()
	// Bind the socket to the same session as the preceding upload.
	if err = ws.writeJSON(map[string]any{"type": "connect", "sessionId": sid}); err != nil {
		t.Fatal(err)
	}
	first, err := ws.readJSON(5 * time.Second)
	// Reject an unexpected session before sending any attachments.
	if err != nil || first["sessionId"] != sid {
		t.Fatal("failed to attach live session", err)
	}
	// Submit the structured turn only once.
	if err = ws.writeJSON(map[string]any{"type": "response.create", "input": input}); err != nil {
		t.Fatal(err)
	}
	// Bound the event count as well as each individual read.
	for range 64 {
		frame, err := ws.readJSON(5 * time.Second)
		// Fail immediately on validation or execution errors.
		if err != nil || frame["type"] == "error" {
			t.Fatal("live request rejected", err, frame["error"])
		}
		assertNoAttachmentData(t, []byte(mustMarshalString(frame)))
		// Session persistence precedes the terminal frame.
		if frame["type"] == "response.completed" {
			return
		}
	}
	t.Fatal("live attachment run did not complete")
}

// checkProviderParts checks provider-native blocks rather than searching a stringified JSON prompt.
func checkProviderParts(t *testing.T, raw []byte) {
	t.Helper()
	var payload struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	// Decode only the final user turn because system messages use string content.
	if json.Unmarshal(raw, &payload) != nil || len(payload.Messages) == 0 {
		t.Fatal("missing model messages")
	}
	last := payload.Messages[len(payload.Messages)-1]
	var parts []struct {
		Type, Text string
		Image      map[string]string `json:"image_url"`
		File       map[string]string
	}
	// A serialized JSON text string would fail this array decode.
	if last.Role != "user" || json.Unmarshal(last.Content, &parts) != nil || len(parts) != 4 {
		t.Fatal("expected four ordered content blocks")
	}
	// Text interleaving identifies the precise file to which each instruction refers.
	if parts[0].Text != "Compare" || parts[2].Text != "with" {
		t.Fatal("lost interleaved text")
	}
	// The image must arrive inline in the first call.
	if parts[1].Type != "image_url" || parts[1].Image["url"] != "data:image/png;base64,"+chatPNG {
		t.Fatal("missing native image")
	}
	want := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString([]byte(chatPDF))
	// The asset ID must resolve to the exact uploaded bytes and filename.
	if parts[3].Type != "file" || parts[3].File["file_data"] != want || parts[3].File["filename"] != "café.pdf" {
		t.Fatal("missing native PDF or filename")
	}
}

// assertNoAttachmentData checks encoded media, raw CSV, header names and selected cells without logging them.
func assertNoAttachmentData(t *testing.T, b []byte) {
	t.Helper()
	// Check inline and uploaded forms separately from their safe metadata.
	for _, needle := range []string{chatPNG, base64.StdEncoding.EncodeToString([]byte(chatPDF)), "data:image/png;base64,", "data:application/pdf;base64,", base64.StdEncoding.EncodeToString([]byte(chatCSV)), "internal_header", "Pine, East", "Quarry", "private-canary"} {
		// Also catch shortened data URIs on a retained surface.
		if bytes.Contains(b, []byte(needle)) {
			t.Fatal("retained user attachment data")
		}
	}
}

// TestMixedChatAttachments recreates the live failure across all four public chat paths.
func TestMixedChatAttachments(t *testing.T) {
	// Each transport starts with new session assets and an independent provider transcript.
	for _, transport := range []string{"json", "stream", "agui", "live"} {
		// Exercise the same two CSV calls that precede a combined answer in the Playground.
		t.Run(transport, func(t *testing.T) {
			eng, fake := core(t, fakellm.Script{Func: mixedCSVStep})
			sid := newSession(t, eng)
			png := uploadNamedFile(t, eng, sid, "image/png", "diagram.png", mustDecodeChatPNG(t))
			pdf := uploadNamedFile(t, eng, sid, "application/pdf", "café.pdf", []byte(chatPDF))
			csv := uploadNamedFile(t, eng, sid, "text/csv", "orders.csv", []byte(chatCSV))
			input := []any{
				map[string]any{"type": "text", "text": "Compare"},
				map[string]any{"type": "file", "assetId": png},
				map[string]any{"type": "file", "assetId": pdf},
				map[string]any{"type": "text", "text": "with the CSV totals"},
				map[string]any{"type": "file", "assetId": csv},
			}
			sendChatParts(t, eng, sid, transport, input)
			checkMixedModelCalls(t, fake.Requests(), csv)
			checkChatPrivacy(t, eng, sid, pdf)
			postResponse(t, eng, map[string]any{"sessionId": sid, "input": "Continue"})
			calls := fake.Requests()
			// The next message must not inherit either file access or private tool results.
			if len(calls) != 4 || slices.Contains(calls[3].Tools, "read_csv") || !strings.Contains(string(calls[3].Raw), "CSV read.") {
				t.Fatal("a later turn inherited the reader or lost the safe receipt")
			}
			assertNoAttachmentData(t, calls[3].Raw)
		})
	}
}

// mustDecodeChatPNG converts the existing inline fixture into a real raw upload.
func mustDecodeChatPNG(t *testing.T) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(chatPNG)
	// Fail before transport checks if the fixture itself is invalid.
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// mixedCSVStep derives the ID only from the model request and asks for the header before selecting cells.
func mixedCSVStep(req fakellm.Request) (fakellm.Turn, bool) {
	_, rest, ok := strings.Cut(req.LastUser(), "[asset_ref id=")
	// Refuse to fake a successful read when the binding or current reference is missing.
	if !ok || !slices.Contains(req.Tools, "read_csv") {
		return fakellm.Reply("no current attachment"), true
	}
	id, _, _ := strings.Cut(rest, " ")
	// The CSV is the only reference. Both other files have native media blocks.
	switch req.Index {
	case 0:
		return fakellm.Call("header", "read_csv", `{"asset_id":"`+id+`"}`), true
	case 1:
		return fakellm.Call("cells", "read_csv", `{"asset_id":"`+id+`","columns":[1,2]}`), true
	default:
		return fakellm.Reply("40 units"), true
	}
}

// checkMixedModelCalls verifies each native provider request before and after the CSV calls.
func checkMixedModelCalls(t *testing.T, calls []fakellm.Request, csv string) {
	t.Helper()
	// Require real tool follow-ups rather than a text answer from a fallback model.
	if len(calls) != 3 {
		t.Fatalf("expected header, selection and final model requests, got %d", len(calls))
	}
	pdf := base64.StdEncoding.EncodeToString([]byte(chatPDF))
	// The media and the correct CSV id must remain available throughout this invocation.
	for i, call := range calls {
		raw := string(call.Raw)
		// None of these steps should implicitly forward the raw file or unrelated values.
		if !strings.Contains(raw, csv) || strings.Contains(raw, "private-canary") || strings.Contains(raw, base64.StdEncoding.EncodeToString([]byte(chatCSV))) {
			t.Fatalf("incorrect CSV exposure at step %d", i)
		}
		// Tool calls used to replace both native blocks with placeholders.
		if strings.Count(raw, "data:image/png;base64,"+chatPNG) != 1 || strings.Count(raw, "data:application/pdf;base64,"+pdf) != 1 {
			t.Fatalf("native attachments lost or duplicated at step %d", i)
		}
		checkCSVDisclosure(t, raw, i)
	}
}

// checkCSVDisclosure requires an authorized read before headers or cells reach the provider.
func checkCSVDisclosure(t *testing.T, raw string, step int) {
	t.Helper()
	// The first tool request asks only for the schema, the second for two selected columns.
	if strings.Contains(raw, "internal_header") != (step >= 1) || strings.Contains(raw, "Pine, East") != (step == 2) || strings.Contains(raw, "Quarry") != (step == 2) {
		t.Fatalf("wrong column projection at step %d", step)
	}
}

// TestInlineCSVProviderError checks an inline CSV-only turn, local aggregation, and a provider echo.
func TestInlineCSVProviderError(t *testing.T) {
	eng, model := core(t, fakellm.Script{Func: rejectCSVSummary})
	sid := newSession(t, eng)
	input := []any{map[string]any{"type": "file", "filename": "sheet.CSV", "mediaType": "application/octet-stream", "data": base64.StdEncoding.EncodeToString([]byte(chatCSV))}}
	resp, body := doHTTP(t, eng, http.MethodPost, "/responses", map[string]any{"sessionId": sid, "input": input}, nil)
	calls := model.Requests()
	// No accompanying base64 media can accidentally trigger the image error sanitizer here.
	if resp.StatusCode < 400 || len(calls) != 2 || !slices.Contains(calls[0].Tools, "read_csv") {
		t.Fatal("expected rejection after a real CSV aggregation")
	}
	results := calls[1].ToolResults()
	// Send the exact local sum and grouping without sending the underlying table.
	if len(results) != 1 || !strings.Contains(results[0], `"sum":40`) || !strings.Contains(results[0], "Pine, East") || strings.Contains(results[0], "private-canary") {
		t.Fatal("missing or unsafe CSV grouping")
	}
	_, rest, _ := strings.Cut(calls[0].LastUser(), "[asset_ref id=")
	id, _, _ := strings.Cut(rest, " ")
	// Inline reader capability must not make the transient file downloadable.
	doJSON(t, eng, http.MethodGet, "/sessions/"+sid+"/assets/"+id, nil, http.StatusNotFound)
	assertNoAttachmentData(t, body)
	assertNoAttachmentData(t, []byte(eng.Logs()))
	_, summary := doHTTP(t, eng, http.MethodGet, "/_harnest/traces?sessionId="+sid, nil, nil)
	assertNoAttachmentData(t, summary)
}

// rejectCSVSummary asks the runtime for a grouped sum and quotes one returned cell in a model error.
func rejectCSVSummary(req fakellm.Request) (fakellm.Turn, bool) {
	// Exercise the default reader using only a temporary ID exposed in the actual prompt.
	if req.Index == 0 {
		_, rest, _ := strings.Cut(req.LastUser(), "[asset_ref id=")
		id, _, _ := strings.Cut(rest, " ")
		return fakellm.Call("totals", "read_csv", `{"asset_id":"`+id+`","sum_column":2,"group_by":1}`), true
	}
	return fakellm.Fail(http.StatusBadRequest, "bad data near Pine, East"), true
}

// checkChatPrivacy inspects the session, trace summaries, trace detail, and CLI logs.
func checkChatPrivacy(t *testing.T, eng *engine.Engine, sid, id string) {
	t.Helper()
	_, history := doHTTP(t, eng, http.MethodGet, "/sessions/"+sid+"/messages", nil, nil)
	assertNoAttachmentData(t, history)
	// Require safe placeholders as well as ordinary text and the durable reference.
	for _, marker := range []string{"Compare", "image/png", "with", id, "café.pdf"} {
		// A blanket deletion of chat history would otherwise pass the leak checks.
		if !bytes.Contains(history, []byte(marker)) {
			t.Fatalf("history lost marker %q", marker)
		}
	}
	_, summary := doHTTP(t, eng, http.MethodGet, "/_harnest/traces?sessionId="+sid, nil, nil)
	assertNoAttachmentData(t, summary)
	var traces struct{ Traces []struct{ ID string } }
	// Enforce actual trace capture before reading its full input.
	if json.Unmarshal(summary, &traces) != nil || len(traces.Traces) == 0 {
		t.Fatal("missing trace")
	}
	detail, body := doHTTP(t, eng, http.MethodGet, "/_harnest/traces/"+traces.Traces[0].ID, nil, nil)
	// A 404 is not evidence that the trace is private.
	if detail.StatusCode != http.StatusOK {
		t.Fatal("unable to read trace detail")
	}
	assertNoAttachmentData(t, body)
	assertNoAttachmentData(t, []byte(eng.Logs()))
}

// TestChatAttachmentResume guards against saving media on an approval checkpoint and resending it.
func TestChatAttachmentResume(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(fakellm.Call("check_upload", "needs_approval", `{"item":"document"}`), fakellm.Reply("done")))
	input := []any{map[string]any{"type": "image", "mime_type": "image/png", "base64": chatPNG}}
	initial := postResponse(t, eng, map[string]any{"input": input})
	_, id, ok := extractPending(initial)
	// Suspend after the first model call so the next request comes from a checkpoint.
	if !ok {
		t.Fatal("missing approval")
	}
	doJSON(t, eng, http.MethodPost, "/approvals/"+id, map[string]any{"decision": "approve"}, http.StatusOK)
	calls := fake.Requests()
	// The model must receive the image once, even without a text prompt.
	if len(calls) != 2 || !bytes.Contains(calls[0].Raw, []byte(chatPNG)) {
		t.Fatal("expected initial media and resumed call")
	}
	assertNoAttachmentData(t, calls[1].Raw)
}

// TestChatAttachmentProviderError guards against providers quoting private data in failure details.
func TestChatAttachmentProviderError(t *testing.T) {
	eng, model := core(t, fakellm.Sequence(fakellm.Fail(http.StatusBadRequest, "rejected data:image/png;base64,"+chatPNG)))
	sid := newSession(t, eng)
	input := []any{map[string]any{"type": "image", "mediaType": "image/png", "data": chatPNG}}
	resp, body := doHTTP(t, eng, http.MethodPost, "/responses", map[string]any{"sessionId": sid, "input": input}, nil)
	// Require a real upstream rejection, never an early validation failure.
	if resp.StatusCode < 400 || len(model.Requests()) != 1 {
		t.Fatal("expected one failed provider request")
	}
	assertNoAttachmentData(t, body)
	assertNoAttachmentData(t, []byte(eng.Logs()))
	traces := doJSON(t, eng, http.MethodGet, "/_harnest/traces?sessionId="+sid, nil, http.StatusOK)
	assertNoAttachmentData(t, []byte(mustMarshalString(traces)))
}

// TestChatAttachmentValidation rejects malformed, conflicting, foreign and deleted files before inference.
func TestChatAttachmentValidation(t *testing.T) {
	eng, fake := core(t, fakellm.Text("unexpected"))
	sid := newSession(t, eng)
	id := uploadAsset(t, eng, sid, []byte("private file"))
	// The raw filename header remains supported for non-browser API clients.
	head, _ := doHTTP(t, eng, http.MethodHead, "/sessions/"+sid+"/assets/"+id, nil, nil)
	if head.Header.Get("Content-Disposition") != "attachment; filename=sample.bin" {
		t.Fatal("lost X-Asset-Filename or unsafe disposition")
	}
	ref := map[string]any{"type": "file", "assetId": id}
	// Hide session membership identically across HTTP and AG-UI.
	other := newSession(t, eng)
	doJSON(t, eng, http.MethodPost, "/responses", map[string]any{"sessionId": other, "input": []any{ref}}, http.StatusNotFound)
	doJSON(t, eng, http.MethodPost, "/agui", map[string]any{"threadId": other, "messages": []any{map[string]any{"role": "user", "content": []any{ref}}}}, http.StatusNotFound)
	// Reject the complete mixed turn, never silently skip a bad part or echo data on failure.
	for _, invalid := range []any{
		map[string]any{"type": "image", "mediaType": "image/png", "data": "bad%encoding"},
		map[string]any{"type": "image", "mediaType": "image/png", "data": "SGVsbG8="},
		map[string]any{"type": "image", "mediaType": "image/png", "data": chatPNG, "assetId": id},
		map[string]any{"type": "audio", "mediaType": "image/png", "data": chatPNG},
		map[string]any{"type": "file", "assetId": id, "mediaType": "application/pdf"},
		map[string]any{"type": "tool_call", "data": chatPNG},
	} {
		body := doJSON(t, eng, http.MethodPost, "/responses", map[string]any{"sessionId": sid, "input": []any{map[string]any{"type": "text", "text": "read"}, invalid}}, http.StatusBadRequest)
		assertNoAttachmentData(t, []byte(mustMarshalString(body)))
	}
	doHTTP(t, eng, http.MethodDelete, "/sessions/"+sid+"/assets/"+id, nil, nil)
	doJSON(t, eng, http.MethodPost, "/responses", map[string]any{"sessionId": sid, "input": []any{ref}}, http.StatusNotFound)
	// Rejection must happen before any provider call.
	if len(fake.Requests()) != 0 {
		t.Fatal("bad attachment reached the provider")
	}
}

// TestChatToolFile verifies non-model files reach tools as an opaque ID and a safe basename.
func TestChatToolFile(t *testing.T) {
	eng, fake := core(t, fakellm.Text("ok"))
	sid := newSession(t, eng)
	data := []byte("private,42")
	id := uploadNamedFile(t, eng, sid, "text/csv", "orders.csv", data)
	postResponse(t, eng, map[string]any{"sessionId": sid, "input": []any{map[string]any{"type": "file", "assetId": id, "filename": "wrong.csv"}}})
	req := fake.Requests()
	// The model can call an authored tool using this ID without receiving arbitrary file bytes.
	if len(req) != 1 || !strings.Contains(req[0].LastUser(), id) || !strings.Contains(req[0].LastUser(), "orders.csv") {
		t.Fatal("expected trusted file metadata in the tool reference")
	}
	// Neither the raw file nor its base64 belongs in a tool reference.
	if bytes.Contains(req[0].Raw, data) || bytes.Contains(req[0].Raw, []byte(base64.StdEncoding.EncodeToString(data))) {
		t.Fatal("raw CSV escaped into the model request")
	}
}
