// End-to-end integration tests for the --serve-app HTTP bridge, mid-call RequestApproval + OnResume, stores, and Bearer auth.
package harnest_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

type trackedResource struct {
	name   string
	events *[]string
	mu     *sync.Mutex
}

// Start records deterministic startup ordering for ManagedResources.
func (r *trackedResource) Start(_ context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.events = append(*r.events, "start:"+r.name)
	return nil
}

// Close records deterministic reverse teardown ordering for ManagedResources.
func (r *trackedResource) Close(_ context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.events = append(*r.events, "close:"+r.name)
	return nil
}

type inMemBridgeStores struct {
	mu       sync.Mutex
	sessions map[string]*harnest.SessionRecord
	journals map[string]any
	assets   map[string]*harnest.AssetRecord
	memories map[string]any
	statuses map[string]harnest.RunStatusRecord
	waits    map[string]harnest.WaitRecord
	a2aTasks map[string]harnest.A2ATaskRecord
	leases   map[string]string
	spans    []harnest.ExportedSpan
}

// newInMemBridgeStores initializes an in-memory multi-store fixture implementing Session, Asset, Memory, Durability, Skill, and Span interfaces.
func newInMemBridgeStores() *inMemBridgeStores {
	return &inMemBridgeStores{
		sessions: map[string]*harnest.SessionRecord{},
		journals: map[string]any{},
		assets:   map[string]*harnest.AssetRecord{},
		memories: map[string]any{},
		statuses: map[string]harnest.RunStatusRecord{},
		waits:    map[string]harnest.WaitRecord{},
		a2aTasks: map[string]harnest.A2ATaskRecord{},
		leases:   map[string]string{},
	}
}

// GetSession looks up a stored SessionRecord by ID.
func (m *inMemBridgeStores) GetSession(_ context.Context, id string) (*harnest.SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id], nil
}

// PutSession stores a SessionRecord by ID.
func (m *inMemBridgeStores) PutSession(_ context.Context, rec *harnest.SessionRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[rec.ID] = rec
	return nil
}

// DeleteSession deletes a SessionRecord by ID.
func (m *inMemBridgeStores) DeleteSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
	return nil
}

// ListSessions returns all stored sessions matching userID.
func (m *inMemBridgeStores) ListSessions(_ context.Context, userID string) ([]*harnest.SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*harnest.SessionRecord
	for _, s := range m.sessions {
		// Filter sessions strictly by tenant userID.
		if s.UserID == userID {
			out = append(out, s)
		}
	}
	return out, nil
}

// GetJournal retrieves a durable journal entry.
func (m *inMemBridgeStores) GetJournal(_ context.Context, sessionID, key string) (any, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	val, ok := m.journals[sessionID+":"+key]
	return val, ok, nil
}

// PutJournal saves a durable journal entry.
func (m *inMemBridgeStores) PutJournal(_ context.Context, sessionID, key string, val any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.journals[sessionID+":"+key] = val
	return nil
}

// Put stores a binary AssetRecord in memory.
func (m *inMemBridgeStores) Put(_ context.Context, req harnest.AssetPutRequest) (*harnest.AssetRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := req.ID
	// Assign fallback asset ID when caller omitted one.
	if id == "" {
		id = "asset_1"
	}
	rec := &harnest.AssetRecord{
		ID:        id,
		SessionID: req.SessionID,
		Filename:  req.Filename,
		MimeType:  req.MimeType,
		SizeBytes: int64(len(req.Data)),
		Data:      req.Data,
	}
	m.assets[id] = rec
	return rec, nil
}

// Get retrieves a stored AssetRecord by ID.
func (m *inMemBridgeStores) Get(_ context.Context, id string) (*harnest.AssetRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.assets[id], nil
}

// Delete removes a stored AssetRecord by ID.
func (m *inMemBridgeStores) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.assets, id)
	return nil
}

// ExportSpans records exported tracing spans in memory.
func (m *inMemBridgeStores) ExportSpans(_ context.Context, spans []harnest.ExportedSpan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spans = append(m.spans, spans...)
	return nil
}

// Shutdown completes telemetry exporter teardown cleanly.
func (m *inMemBridgeStores) Shutdown(context.Context) error { return nil }

// ListSkills returns one synthetic progressive-disclosure skill page.
func (m *inMemBridgeStores) ListSkills(_ context.Context, query, _ string, _ int) (harnest.SkillPage, error) {
	return harnest.SkillPage{
		Items: []harnest.SkillDescriptor{{ID: "triage", Name: "Triage " + query, Description: "Dynamic triage skill"}},
	}, nil
}

// LoadSkill loads the markdown body for a dynamic skill.
func (m *inMemBridgeStores) LoadSkill(_ context.Context, id, version string) (harnest.SkillDocument, error) {
	return harnest.SkillDocument{
		Descriptor: harnest.SkillDescriptor{ID: id, Name: id, Version: version},
		Content:    "# Dynamic Skill " + id,
	}, nil
}

// LoadSkillResource loads a supporting file from a dynamic skill.
func (m *inMemBridgeStores) LoadSkillResource(_ context.Context, id, path, version string) (harnest.SkillResource, error) {
	return harnest.SkillResource{SkillID: id, Version: version, Path: path, Content: "resource-body"}, nil
}

// SaveRunStatus records a RunStatusRecord in memory.
func (m *inMemBridgeStores) SaveRunStatus(_ context.Context, rec harnest.RunStatusRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[rec.RunID] = rec
	return nil
}

// GetRunStatus retrieves a RunStatusRecord by runID.
func (m *inMemBridgeStores) GetRunStatus(_ context.Context, runID string) (*harnest.RunStatusRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.statuses[runID]
	// Return nil pointer when run status does not exist.
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

// ListRunStatuses returns all stored RunStatusRecords.
func (m *inMemBridgeStores) ListRunStatuses(_ context.Context, _ string, _ int) ([]harnest.RunStatusRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []harnest.RunStatusRecord
	for _, r := range m.statuses {
		out = append(out, r)
	}
	return out, nil
}

// SaveWait records an active continuation WaitRecord.
func (m *inMemBridgeStores) SaveWait(_ context.Context, rec harnest.WaitRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waits[rec.ContinuationID] = rec
	return nil
}

// GetWait looks up an active WaitRecord by continuationID.
func (m *inMemBridgeStores) GetWait(_ context.Context, id string) (*harnest.WaitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.waits[id]
	// Return nil pointer when wait record is absent.
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

// ListWaits returns all stored WaitRecords.
func (m *inMemBridgeStores) ListWaits(_ context.Context, _ string) ([]harnest.WaitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []harnest.WaitRecord
	for _, w := range m.waits {
		out = append(out, w)
	}
	return out, nil
}

// DeleteWait removes a WaitRecord by continuationID.
func (m *inMemBridgeStores) DeleteWait(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.waits, id)
	return nil
}

// AcquireLease claims runID for owner when unowned.
func (m *inMemBridgeStores) AcquireLease(_ context.Context, runID, owner string, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Deny lease acquisition when another owner holds the active lease.
	if cur, busy := m.leases[runID]; busy && cur != owner {
		return false, nil
	}
	m.leases[runID] = owner
	return true, nil
}

// ReleaseLease frees runID when held by owner.
func (m *inMemBridgeStores) ReleaseLease(_ context.Context, runID, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Delete lease only when held by the requesting owner.
	if m.leases[runID] == owner {
		delete(m.leases, runID)
	}
	return nil
}

// SaveA2ATask saves an A2ATaskRecord.
func (m *inMemBridgeStores) SaveA2ATask(_ context.Context, rec harnest.A2ATaskRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.a2aTasks[rec.ID] = rec
	return nil
}

// GetA2ATask fetches an A2ATaskRecord by ID.
func (m *inMemBridgeStores) GetA2ATask(_ context.Context, id string) (*harnest.A2ATaskRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.a2aTasks[id]
	// Return nil pointer when A2A task record is absent.
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

// ListA2ATasks lists stored A2ATaskRecords.
func (m *inMemBridgeStores) ListA2ATasks(_ context.Context, _ string, _, _ int) ([]harnest.A2ATaskRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []harnest.A2ATaskRecord
	for _, r := range m.a2aTasks {
		out = append(out, r)
	}
	return out, nil
}

type inMemKVStore struct {
	mu   sync.Mutex
	data map[string]any
}

// Put writes a scoped memory value.
func (k *inMemKVStore) Put(_ context.Context, scope, key string, val any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.data[scope+"/"+key] = val
	return nil
}

// Get reads a scoped memory value.
func (k *inMemKVStore) Get(_ context.Context, scope, key string) (any, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	val, ok := k.data[scope+"/"+key]
	return val, ok, nil
}

// Search returns matching entries under scope and prefix.
func (k *inMemKVStore) Search(_ context.Context, scope, prefix string, _ int) (map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string]any{}
	wantPrefix := scope + "/" + prefix
	for fullKey, val := range k.data {
		// Include keys matching the requested scope/prefix.
		if strings.HasPrefix(fullKey, wantPrefix) {
			out[strings.TrimPrefix(fullKey, scope+"/")] = val
		}
	}
	return out, nil
}

// Delete removes a scoped memory entry.
func (k *inMemKVStore) Delete(_ context.Context, scope, key string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.data, scope+"/"+key)
	return nil
}

// TestServeAppBridgeEndToEnd verifies --serve-app auth, ManagedResources, tools (RequestApproval + OnResume + callbacks), model stream, and all provider routes.
func TestServeAppBridgeEndToEnd(t *testing.T) {
	t.Setenv(harnest.AppBridgeTokenEnv, "bridge_secret_123")
	reg := harnest.ResetDefaultRegistry()

	var resMu sync.Mutex
	var resEvents []string
	reg.RegisterResource("db", &trackedResource{name: "db", events: &resEvents, mu: &resMu})
	reg.RegisterResource("cache", &trackedResource{name: "cache", events: &resEvents, mu: &resMu})

	stores := newInMemBridgeStores()
	wireBridgeProvidersAndTools(t, reg, stores)

	llmUpstream := newPlainSSEUpstream(t)
	defer llmUpstream.Close()

	model := harnest.NewModel(harnest.ModelConfig{
		ID:        "default",
		Model:     "gpt-4o",
		BaseURL:   llmUpstream.URL + "/v1",
		APIKey:    "k_test",
		Lifecycle: harnest.BaseModelLifecycle{},
	})
	root := harnest.NewAgent(harnest.AgentConfig{
		Name:        "bridge_agent",
		Instruction: "Bridge test agent",
		Model:       model,
	})

	srv, err := reg.StartServer(context.Background(), root, "127.0.0.1:0")
	// Bridge server must start and run ManagedResource.Start in registration order.
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}
	defer srv.Shutdown(context.Background())

	baseURL := "http://" + srv.Addr()
	verifyAuthEnforcement(t, baseURL)
	verifyToolSuspendResumeAndCallbacks(t, baseURL)
	verifyBridgeHooksModelSkillsAndRoutes(t, baseURL)
	verifyBridgeStoresTelemetryAndShutdown(t, baseURL, srv, &resEvents, &resMu)
}

// wireBridgeProvidersAndTools registers all 14 provider types, lifecycle hooks, and resumable/callback tools on reg.
func wireBridgeProvidersAndTools(t *testing.T, reg *harnest.Registry, stores *inMemBridgeStores) {
	t.Helper()
	reg.RegisterSessionStore(stores, "tier", "quota")
	reg.RegisterAssetStore(stores)
	reg.RegisterMemoryStore(&inMemKVStore{data: map[string]any{}})
	reg.RegisterDurabilityStore(stores)
	reg.RegisterTelemetryExporter(stores)
	reg.RegisterSkillSource("threadify", stores)
	reg.ConfigureFeedback(harnest.FeedbackConfig{Enabled: true, TTLSeconds: 600})
	reg.RegisterOutputPolicy(harnest.OutputPolicy{Thinking: true})
	reg.RegisterCustomStore("local_host", harnest.CustomStoreFunc(func(_ context.Context, method string, args map[string]any) (any, error) {
		return map[string]any{"local_method": method, "id": args["id"]}, nil
	}))
	reg.RegisterCredentialProvider(func(_ context.Context, audience string, scopes []string, p harnest.AuthPrincipal) (string, error) {
		return fmt.Sprintf("cred:%s:%s:%s", audience, strings.Join(scopes, ","), p.UserID), nil
	})
	reg.RegisterSandboxProvider("python_sbx", func(_ context.Context, req harnest.SandboxRequest) (harnest.SandboxResult, error) {
		return harnest.SandboxResult{Status: "succeeded", ExitCode: 0, Stdout: "ran:" + req.Code}, nil
	})
	reg.RegisterHTTPRoute("GET /custom", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"route": "custom_ok", "q": r.URL.Query().Get("q")})
	}))
	reg.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req.WithModel("gpt-4.1"), nil
	})

	registerBridgeTestTools()
}

// registerBridgeTestTools declares tools exercising mid-call RequestApproval + OnResume, DeferTask, local CustomStore, and remote callbackURL.
func registerBridgeTestTools() {
	type transferState struct {
		Account string `json:"account"`
		Amount  int    `json:"amount"`
	}
	harnest.Tool("wire_funds", "Wire funds with mid-call human approval", func(ctx *unit.Ctx, in transferState) (any, error) {
		// Pause mid-call when transfer exceeds automatic threshold.
		if in.Amount > 100 {
			return ctx.RequestApproval("Approve wire transfer?", in)
		}
		return map[string]any{"wired": in.Amount}, nil
	}).OnResume(func(ctx *unit.Ctx, res unit.Resumption) (any, error) {
		var st transferState
		// Decode stored approval state back into typed struct.
		if err := res.State(&st); err != nil {
			return nil, err
		}
		// Report denial cleanly when human rejects mid-call approval.
		if !res.Approved {
			return map[string]any{"status": "denied", "account": st.Account}, nil
		}
		ctx.DeferTask("audit_wire", map[string]any{"account": st.Account})
		return map[string]any{"status": "approved", "account": st.Account, "amount": st.Amount}, nil
	})

	harnest.Tool("host_bridge_tool", "Calls both local CustomStore and remote callback store", func(ctx *unit.Ctx, in struct {
		ItemID string `json:"item_id"`
	}) (any, error) {
		var localOut map[string]any
		// Invoke local Go-registered CustomStore first.
		if err := ctx.Storage("local_host").Call("fetch", map[string]any{"id": in.ItemID}, &localOut); err != nil {
			return nil, err
		}
		var remoteOut map[string]any
		// Invoke runtime-hosted store forwarded over callbackUrl.
		if err := ctx.Storage("remote_host").Call("enrich", map[string]any{"id": in.ItemID}, &remoteOut); err != nil {
			return nil, err
		}
		sbxRes, err := ctx.Sandbox("python_sbx").Run("print(1)")
		// Propagate sandbox execution errors if any.
		if err != nil {
			return nil, err
		}
		return map[string]any{"local": localOut, "remote": remoteOut, "sandbox": sbxRes.Stdout}, nil
	})
}

// newPlainSSEUpstream creates a mock OpenAI Chat Completions SSE server for POST /model/stream bridge tests.
func newPlainSSEUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Bridge \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Stream\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// verifyAuthEnforcement asserts 401 on missing or wrong HARNEST_APP_BRIDGE_TOKEN and 200 on valid Bearer token.
func verifyAuthEnforcement(t *testing.T, baseURL string) {
	t.Helper()
	unauthResp, err := http.Get(baseURL + "/healthz")
	// Require network reachability on local bridge.
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	unauthResp.Body.Close()
	// Requests missing Authorization header must be rejected with 401.
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthResp.StatusCode)
	}
	wrongReq, _ := http.NewRequest(http.MethodGet, baseURL+"/healthz", nil)
	wrongReq.Header.Set("Authorization", "Bearer wrong_token")
	wrongResp, err := http.DefaultClient.Do(wrongReq)
	// Require clean HTTP round-trip on wrong-token check.
	if err != nil {
		t.Fatalf("GET /healthz with wrong token failed: %v", err)
	}
	wrongResp.Body.Close()
	// Requests carrying mismatched Bearer tokens must be rejected with 401.
	if wrongResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", wrongResp.StatusCode)
	}
}

// verifyToolSuspendResumeAndCallbacks tests /tool/execute suspension, /tool/resume OnResume + DeferTask, and local+remote host callbacks.
func verifyToolSuspendResumeAndCallbacks(t *testing.T, baseURL string) {
	t.Helper()
	var execRes harnest.BridgeToolCallResult
	postBridgeJSON(t, baseURL+"/tool/execute", map[string]any{
		"invocation_id": "inv_1",
		"call_id":       "call_1",
		"name":          "wire_funds",
		"input":         map[string]any{"account": "acct_9", "amount": 500},
	}, &execRes)
	// Confirm mid-call RequestApproval suspended execution with preserved state.
	if execRes.Suspend == nil || execRes.Suspend.Message != "Approve wire transfer?" {
		t.Fatalf("expected approval suspension, got %#v", execRes)
	}

	var resumeRes harnest.BridgeToolCallResult
	postBridgeJSON(t, baseURL+"/tool/resume", map[string]any{
		"invocation_id": "inv_1",
		"call_id":       "call_1",
		"name":          "wire_funds",
		"approved":      true,
		"state":         execRes.Suspend.State,
	}, &resumeRes)
	outMap, _ := resumeRes.Output.(map[string]any)
	// Confirm OnResume restored approval state and returned approved payload.
	if outMap["status"] != "approved" || outMap["account"] != "acct_9" {
		t.Fatalf("unexpected OnResume output: %#v", resumeRes)
	}
	// Confirm DeferTask queued inside OnResume was captured in Effects.
	if resumeRes.Effects == nil || len(resumeRes.Effects.DeferTasks) != 1 || resumeRes.Effects.DeferTasks[0].Task != "audit_wire" {
		t.Fatalf("expected audit_wire deferred task effect, got %#v", resumeRes.Effects)
	}

	verifyReverseHostCallback(t, baseURL)
}

// verifyReverseHostCallback verifies that ctx.Storage hits local CustomStores first and forwards unknown stores to callbackUrl.
func verifyReverseHostCallback(t *testing.T, baseURL string) {
	t.Helper()
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify callbackToken was forwarded as Authorization Bearer token.
		if r.Header.Get("Authorization") != "Bearer cb_tok_99" {
			http.Error(w, "bad callback token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": map[string]any{"enriched": true}})
	}))
	defer cbSrv.Close()

	var res harnest.BridgeToolCallResult
	postBridgeJSON(t, baseURL+"/tool/execute", map[string]any{
		"invocation_id": "inv_2",
		"call_id":       "call_2",
		"name":          "host_bridge_tool",
		"input":         map[string]any{"item_id": "item_7"},
		"callbackUrl":   cbSrv.URL,
		"callbackToken": "cb_tok_99",
	}, &res)
	// Fail if tool returned an unexpected error.
	if res.IsErr {
		t.Fatalf("host_bridge_tool failed: %s", res.Error)
	}
	out, _ := res.Output.(map[string]any)
	localMap, _ := out["local"].(map[string]any)
	remoteMap, _ := out["remote"].(map[string]any)
	// Confirm local store, remote callback store, and local sandbox provider all succeeded.
	if localMap["local_method"] != "fetch" || remoteMap["enriched"] != true || out["sandbox"] != "ran:print(1)" {
		t.Fatalf("unexpected combined local/remote/sandbox output: %#v", out)
	}
}

// verifyBridgeHooksModelSkillsAndRoutes exercises /hook/run, /model/stream NDJSON, /credential/resolve, /skill/*, /sandbox/run, and /custom-route/.
func verifyBridgeHooksModelSkillsAndRoutes(t *testing.T, baseURL string) {
	t.Helper()
	var hookResp harnest.HookResponse
	postBridgeJSON(t, baseURL+"/hook/run", harnest.HookRequest{Phase: harnest.PhaseBeforeModel, Payload: map[string]any{"model": "gpt-4o"}}, &hookResp)
	// Confirm /hook/run returned BeforeModel model override.
	if hookResp.ModelOverride != "gpt-4.1" {
		t.Fatalf("expected /hook/run model_override=gpt-4.1, got %#v", hookResp)
	}

	verifyNDJSONModelStreamEndpoint(t, baseURL)

	var credResp map[string]string
	postBridgeJSON(t, baseURL+"/credential/resolve", map[string]any{
		"audience":  "slack",
		"scopes":    []string{"chat:write"},
		"principal": map[string]any{"user_id": "u_7"},
	}, &credResp)
	// Confirm /credential/resolve returned formatted ephemeral credential.
	if credResp["credential"] != "cred:slack:chat:write:u_7" {
		t.Fatalf("unexpected credential response: %#v", credResp)
	}

	var skillPage harnest.SkillPage
	postBridgeJSON(t, baseURL+"/skill/list", map[string]any{"source": "threadify", "query": "vip"}, &skillPage)
	// Confirm /skill/list returned registered dynamic skill descriptor.
	if len(skillPage.Items) != 1 || skillPage.Items[0].ID != "triage" {
		t.Fatalf("unexpected /skill/list page: %#v", skillPage)
	}
	var skillDoc harnest.SkillDocument
	postBridgeJSON(t, baseURL+"/skill/load", map[string]any{"source": "threadify", "id": "triage", "version": "v1"}, &skillDoc)
	// Confirm /skill/load returned markdown skill document.
	if !strings.Contains(skillDoc.Content, "Dynamic Skill triage") {
		t.Fatalf("unexpected /skill/load doc: %#v", skillDoc)
	}
	var skillRes harnest.SkillResource
	postBridgeJSON(t, baseURL+"/skill/resource", map[string]any{"source": "threadify", "id": "triage", "path": "ref.md"}, &skillRes)
	// Confirm /skill/resource returned supporting resource file body.
	if skillRes.Content != "resource-body" {
		t.Fatalf("unexpected /skill/resource: %#v", skillRes)
	}

	verifyCustomRouteAndSandboxEndpoints(t, baseURL)
}

// verifyNDJSONModelStreamEndpoint streams NDJSON lines from POST /model/stream and asserts incremental deltas + done result.
func verifyNDJSONModelStreamEndpoint(t *testing.T, baseURL string) {
	t.Helper()
	body, _ := json.Marshal(harnest.ModelStreamRequest{
		ModelID:  "default",
		Messages: []harnest.ModelMessage{{Role: "user", Text: "hello"}},
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/model/stream", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer bridge_secret_123")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	// Require successful HTTP connection to /model/stream.
	if err != nil {
		t.Fatalf("POST /model/stream failed: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	var finalText string
	var deltaCount int
	for scanner.Scan() {
		var ev harnest.ModelStreamEvent
		// Require every NDJSON frame to parse cleanly.
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			t.Fatalf("decode NDJSON line: %v", err)
		}
		// Count text.delta frames emitted before done.
		if ev.Type == "text.delta" {
			deltaCount++
		}
		// Capture final aggregated text from terminal done event.
		if ev.Type == "done" && ev.Result != nil {
			finalText = ev.Result.Text
		}
	}
	// Confirm both incremental deltas and final result arrived.
	if deltaCount != 2 || finalText != "Bridge Stream" {
		t.Fatalf("unexpected /model/stream events: deltas=%d final=%q", deltaCount, finalText)
	}
}

// verifyCustomRouteAndSandboxEndpoints verifies /sandbox/run, /store/custom, and /custom-route/custom.
func verifyCustomRouteAndSandboxEndpoints(t *testing.T, baseURL string) {
	t.Helper()
	var sbxRes harnest.SandboxResult
	postBridgeJSON(t, baseURL+"/sandbox/run", harnest.SandboxRequest{Name: "python_sbx", Code: "x=1"}, &sbxRes)
	// Confirm /sandbox/run executed against registered sandbox provider.
	if sbxRes.Stdout != "ran:x=1" {
		t.Fatalf("unexpected /sandbox/run output: %#v", sbxRes)
	}

	var customStoreRes map[string]any
	postBridgeJSON(t, baseURL+"/store/custom", map[string]any{
		"store":  "local_host",
		"method": "ping",
		"args":   map[string]any{"id": "99"},
	}, &customStoreRes)
	resObj, _ := customStoreRes["result"].(map[string]any)
	// Confirm /store/custom invoked local_host.Call("ping", ...).
	if resObj["local_method"] != "ping" {
		t.Fatalf("unexpected /store/custom output: %#v", customStoreRes)
	}

	req, _ := http.NewRequest(http.MethodGet, baseURL+"/custom-route/custom?q=hello", nil)
	req.Header.Set("Authorization", "Bearer bridge_secret_123")
	resp, err := http.DefaultClient.Do(req)
	// Require successful GET on /custom-route/custom.
	if err != nil {
		t.Fatalf("GET /custom-route/custom failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// Confirm stripped /custom route matched "GET /custom" and preserved query string.
	if !strings.Contains(string(raw), `"custom_ok"`) || !strings.Contains(string(raw), `"hello"`) {
		t.Fatalf("unexpected /custom-route/custom response: %s", string(raw))
	}
}

// verifyBridgeStoresTelemetryAndShutdown tests session, asset, memory, durability, telemetry endpoints, and reverse resource teardown on /shutdown.
func verifyBridgeStoresTelemetryAndShutdown(t *testing.T, baseURL string, srv *harnest.AppServer, resEvents *[]string, resMu *sync.Mutex) {
	t.Helper()
	verifyBridgeSessionAndAssetEndpoints(t, baseURL)
	verifyBridgeMemoryDurabilityAndShutdown(t, baseURL, srv, resEvents, resMu)
}

// verifyBridgeSessionAndAssetEndpoints tests /store/session/* and /store/asset/* bridge endpoints.
func verifyBridgeSessionAndAssetEndpoints(t *testing.T, baseURL string) {
	t.Helper()
	postBridgeJSON(t, baseURL+"/store/session/put", map[string]any{
		"session": map[string]any{"id": "s_1", "user_id": "u_1", "state": map[string]any{"k": "v"}},
	}, nil)
	var sessGet struct {
		Session *harnest.SessionRecord `json:"session"`
	}
	postBridgeJSON(t, baseURL+"/store/session/get", map[string]any{"session_id": "s_1"}, &sessGet)
	// Confirm session round-trip over HTTP bridge.
	if sessGet.Session == nil || sessGet.Session.UserID != "u_1" {
		t.Fatalf("unexpected /store/session/get: %#v", sessGet)
	}
	postBridgeJSON(t, baseURL+"/store/session/put_journal", map[string]any{"session_id": "s_1", "key": "j1", "value": "done"}, nil)
	var jGet map[string]any
	postBridgeJSON(t, baseURL+"/store/session/get_journal", map[string]any{"session_id": "s_1", "key": "j1"}, &jGet)
	// Confirm durable journal value round-tripped cleanly.
	if jGet["found"] != true || jGet["value"] != "done" {
		t.Fatalf("unexpected /store/session/get_journal: %#v", jGet)
	}

	postBridgeJSON(t, baseURL+"/store/asset/put", harnest.AssetPutRequest{ID: "a_1", MimeType: "text/plain", Data: []byte("abc")}, nil)
	var assetGet struct {
		Asset *harnest.AssetRecord `json:"asset"`
	}
	postBridgeJSON(t, baseURL+"/store/asset/get", map[string]any{"asset_id": "a_1"}, &assetGet)
	// Confirm binary asset bytes round-tripped via base64 JSON.
	if assetGet.Asset == nil || string(assetGet.Asset.Data) != "abc" {
		t.Fatalf("unexpected /store/asset/get: %#v", assetGet)
	}
}

// verifyBridgeMemoryDurabilityAndShutdown tests /store/memory/*, /store/durability/*, /telemetry/export, and /shutdown resource teardown.
func verifyBridgeMemoryDurabilityAndShutdown(t *testing.T, baseURL string, srv *harnest.AppServer, resEvents *[]string, resMu *sync.Mutex) {
	t.Helper()
	postBridgeJSON(t, baseURL+"/store/memory/put", map[string]any{"scope": "u_1", "key": "pref", "value": "dark"}, nil)
	var memSearch map[string]map[string]any
	postBridgeJSON(t, baseURL+"/store/memory/search", map[string]any{"scope": "u_1", "prefix": "pr"}, &memSearch)
	// Confirm memory prefix search returned stored entry.
	if memSearch["items"]["pref"] != "dark" {
		t.Fatalf("unexpected /store/memory/search: %#v", memSearch)
	}

	postBridgeJSON(t, baseURL+"/store/durability/save_run_status", harnest.RunStatusRecord{RunID: "r_1", SessionID: "s_1", Status: "done"}, nil)
	var durGet struct {
		Record *harnest.RunStatusRecord `json:"record"`
	}
	postBridgeJSON(t, baseURL+"/store/durability/get_run_status", map[string]any{"run_id": "r_1"}, &durGet)
	// Confirm durability run status retrieval.
	if durGet.Record == nil || durGet.Record.Status != "done" {
		t.Fatalf("unexpected /store/durability/get_run_status: %#v", durGet)
	}

	postBridgeJSON(t, baseURL+"/telemetry/export", map[string]any{
		"spans": []harnest.ExportedSpan{{TraceID: "t1", SpanID: "sp1", Name: "agent.turn"}},
	}, nil)

	postBridgeJSON(t, baseURL+"/shutdown", map[string]any{}, nil)
	srv.Wait()

	resMu.Lock()
	gotOrder := strings.Join(*resEvents, ",")
	resMu.Unlock()
	// Confirm ManagedResources started in registration order and closed in reverse order.
	if gotOrder != "start:db,start:cache,close:cache,close:db" {
		t.Fatalf("unexpected ManagedResource lifecycle order: %s", gotOrder)
	}
}

// postBridgeJSON sends an authenticated JSON POST request to url and decodes any response into out.
func postBridgeJSON(t *testing.T, url string, payload any, out any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	// Fail test immediately if payload cannot be serialized.
	if err != nil {
		t.Fatalf("marshal request for %s: %v", url, err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	// Fail test immediately if URL is malformed.
	if err != nil {
		t.Fatalf("build request for %s: %v", url, err)
	}
	req.Header.Set("Authorization", "Bearer bridge_secret_123")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	// Fail test immediately on HTTP client transport errors.
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	// Fail immediately with response body text on unexpected non-200 HTTP status.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s returned HTTP %d: %s", url, resp.StatusCode, string(body))
	}
	// Decode JSON response body when caller supplied an output pointer.
	if out != nil {
		// Fail test if response JSON does not match expected target type.
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("decode response from %s: %v (body=%s)", url, err, string(body))
		}
	}
}
