// Tests for describe.app, --serve-units parity with --emit-ir, and structural validation
// against schemas/app-describe.schema.json using pure Go stdlib.
package harnest_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// TestServeUnitsMatchesEmitIR verifies --serve-units describe.app and --emit-ir share one source of truth.
func TestServeUnitsMatchesEmitIR(t *testing.T) {
	reg, root := buildRichTestRegistry()

	var emitOut bytes.Buffer
	// Run --emit-ir to capture the reference AppManifest JSON.
	if err := reg.RunAppWithIO(context.Background(), root, []string{"--emit-ir"}, strings.NewReader(""), &emitOut); err != nil {
		t.Fatalf("--emit-ir failed: %v", err)
	}
	var manifest harnest.AppManifest
	// Decode reference manifest for field-by-field comparison.
	if err := json.Unmarshal(emitOut.Bytes(), &manifest); err != nil {
		t.Fatalf("decode --emit-ir: %v", err)
	}

	reqLine := strings.Join([]string{
		`{"v":1,"id":"a-1","op":"describe.app"}`,
		`{"v":1,"id":"d-1","op":"describe"}`,
		`{"v":1,"id":"i-1","op":"invoke","unit":"lookup_item","input":{"id":"X1"},"ctx":{"invocation_id":"inv-1"}}`,
	}, "\n") + "\n"
	var serveOut bytes.Buffer
	// Run --serve-units over in-memory streams.
	if err := reg.RunAppWithIO(context.Background(), root, []string{"--serve-units"}, strings.NewReader(reqLine), &serveOut); err != nil {
		t.Fatalf("--serve-units failed: %v", err)
	}
	byID := decodeNDJSONByID(t, serveOut.Bytes())
	assertDescribeAppMatchesManifest(t, byID["a-1"], &manifest)
	assertPlainDescribeOmitsApp(t, byID["d-1"])
	assertInvokeEchoesTool(t, byID["i-1"])
}

// assertDescribeAppMatchesManifest checks IR parity, capabilities parity, and canonical SHA-256 digest.
func assertDescribeAppMatchesManifest(t *testing.T, msg map[string]any, manifest *harnest.AppManifest) {
	t.Helper()
	desc := msg["describe"].(map[string]any)
	appMap := desc["app"].(map[string]any)
	// Confirm digest matches canonical sorted-key compact JSON of IRDocument.
	wantDigest := canonicalIRDigest(t, manifest.IR)
	if appMap["digest"] != wantDigest {
		t.Fatalf("digest mismatch: got %v want %v", appMap["digest"], wantDigest)
	}
	// Compare capabilities object structurally against --emit-ir output.
	gotCaps, wantCaps := normalizeJSON(t, appMap["capabilities"]), normalizeJSON(t, manifest.Capabilities)
	if !reflect.DeepEqual(gotCaps, wantCaps) {
		t.Fatalf("capabilities mismatch:\n got: %#v\nwant: %#v", gotCaps, wantCaps)
	}
	// Project app minus capabilities and digest back to IR and verify equality with --emit-ir.
	projectedIR := make(map[string]any, len(appMap))
	for k, v := range appMap {
		if k != "capabilities" && k != "digest" {
			projectedIR[k] = v
		}
	}
	wantIR := normalizeJSON(t, manifest.IR)
	if !reflect.DeepEqual(projectedIR, wantIR) {
		t.Fatalf("projected IR mismatch:\n got: %#v\nwant: %#v", projectedIR, wantIR)
	}
}

// assertPlainDescribeOmitsApp verifies plain describe omits the app key.
func assertPlainDescribeOmitsApp(t *testing.T, msg map[string]any) {
	t.Helper()
	desc := msg["describe"].(map[string]any)
	if _, hasApp := desc["app"]; hasApp {
		t.Fatalf("plain describe must omit app field, got %#v", desc)
	}
}

// assertInvokeEchoesTool verifies registered tools remain executable alongside describe.app.
func assertInvokeEchoesTool(t *testing.T, msg map[string]any) {
	t.Helper()
	done, ok := msg["done"].(map[string]any)
	if !ok || done["id"] != "X1" {
		t.Fatalf("unexpected invoke response: %#v", msg)
	}
}

// TestDescribeAppMatchesPublishedSchema validates real agent, graph, and nil-root outputs against app-describe.schema.json.
func TestDescribeAppMatchesPublishedSchema(t *testing.T) {
	rootSchema := loadPublishedSchema(t, "../../../schemas/app-describe.schema.json")
	reg, agentRoot := buildRichTestRegistry()

	agentDesc, err := reg.BuildAppDescription(agentRoot)
	// Require successful lowering of the rich agent fixture.
	if err != nil {
		t.Fatalf("BuildAppDescription(agent) failed: %v", err)
	}
	validateDoc(t, rootSchema, normalizeJSON(t, agentDesc))

	graphRoot := harnest.NewGraph(harnest.GraphConfig{
		Name:        "pipeline_graph",
		Description: "Sample graph",
		Nodes:       map[string]any{"worker": agentRoot, "done": harnest.JoinNode()},
		Edges:       []harnest.GraphEdge{{Source: "worker", Target: "done"}},
	})
	graphDesc, err := reg.BuildAppDescription(graphRoot)
	// Require successful lowering of the graph entrypoint fixture.
	if err != nil {
		t.Fatalf("BuildAppDescription(graph) failed: %v", err)
	}
	validateDoc(t, rootSchema, normalizeJSON(t, graphDesc))

	nilReg := harnest.NewRegistry()
	nilDesc, err := nilReg.BuildAppDescription(nil)
	// Require successful lowering of nil-root lifecycle/extension packages.
	if err != nil {
		t.Fatalf("BuildAppDescription(nil) failed: %v", err)
	}
	validateDoc(t, rootSchema, normalizeJSON(t, nilDesc))
}

// TestAppDescribeSchemaRejectsInvalidPayloads proves the validator enforces required fields, enums, patterns, and closed objects.
func TestAppDescribeSchemaRejectsInvalidPayloads(t *testing.T) {
	rootSchema := loadPublishedSchema(t, "../../../schemas/app-describe.schema.json")
	reg, agentRoot := buildRichTestRegistry()
	baseDesc, err := reg.BuildAppDescription(agentRoot)
	if err != nil {
		t.Fatalf("BuildAppDescription failed: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"wrong apiVersion", func(m map[string]any) { m["apiVersion"] = "v99" }},
		{"missing capabilities", func(m map[string]any) { delete(m, "capabilities") }},
		{"unexpected top-level key", func(m map[string]any) { m["extra"] = true }},
		{"bad digest pattern", func(m map[string]any) { m["digest"] = "md5:1234" }},
		{"invalid model apiStyle", func(m map[string]any) {
			m["models"].(map[string]any)["default"].(map[string]any)["apiStyle"] = "invalid_style"
		}},
		{"missing capability field", func(m map[string]any) {
			delete(m["capabilities"].(map[string]any), "sessionStore")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := normalizeJSON(t, baseDesc).(map[string]any)
			tc.mutate(doc)
			// Expect at least one schema validation error for each invalid mutation.
			if errs := checkSchema(rootSchema, rootSchema, doc, "$"); len(errs) == 0 {
				t.Fatalf("expected schema error for %s, got none", tc.name)
			}
		})
	}
}

// buildRichTestRegistry creates a registry exercising models, agents, subagents, tools, tasks, crons, MCP, extensions, skills, sandboxes, and capabilities.
func buildRichTestRegistry() (*harnest.Registry, *harnest.Agent) {
	reg := harnest.NewRegistry()
	type itemIn struct {
		ID string `json:"id" desc:"Item identifier"`
	}
	lookup := harnest.Tool("lookup_item", "Look up an item by ID", func(_ *unit.Ctx, in itemIn) (any, error) {
		return map[string]string{"id": in.ID}, nil
	})
	model := harnest.NewModel(harnest.ModelConfig{
		ID:        "default",
		Provider:  "openai",
		Model:     "gpt-4o",
		APIKeyEnv: "OPENAI_API_KEY",
		APIStyle:  harnest.APIStyleChatCompletions,
	})
	mcp := harnest.NewMCPServer("docs", harnest.MCPConfig{
		Transport: "streamable_http",
		URL:       "https://example.com/mcp",
	})
	sub := harnest.NewAgent(harnest.AgentConfig{Name: "helper", Description: "Helper subagent", Instruction: "Assist.", Model: model})
	root := harnest.NewAgent(harnest.AgentConfig{
		Name:           "rich_app",
		Description:    "Rich app for describe.app validation",
		Instruction:    "Coordinate tools.",
		Model:          model,
		Tools:          []*harnest.ToolDef{lookup},
		MCP:            []*harnest.MCPServer{mcp},
		Skills:         []string{"triage"},
		Subagents:      []*harnest.Agent{sub},
		Sandboxes:      []string{"default"},
		SkillSelection: harnest.DecisionSkillSelector(2),
		MaxSteps:       5,
		Compaction:     &harnest.CompactionConfig{Enabled: true, TriggerRatio: 0.75},
	})
	reg.RegisterModel(model)
	reg.RegisterTool(lookup)
	reg.RegisterMCPServer(mcp)
	reg.RegisterTask(harnest.Task("sync_item", "Sync item asynchronously", func(_ *unit.Ctx, in itemIn) (any, error) {
		return in, nil
	}))
	reg.RegisterCron(harnest.Cron("nightly", "0 3 * * *", func(_ *unit.Ctx) (any, error) {
		return map[string]bool{"ok": true}, nil
	}))
	reg.RegisterExtension(harnest.NewExtension("audit", "1.0.0"))
	reg.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req, nil
	})
	reg.RegisterOutputPolicy(harnest.OutputPolicy{Thinking: true})
	reg.ConfigureFeedback(harnest.FeedbackConfig{Enabled: true, TTLSeconds: 3600})
	return reg, root
}

// decodeNDJSONByID decodes newline-delimited protocol responses indexed by id.
func decodeNDJSONByID(t *testing.T, data []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			t.Fatalf("decode NDJSON line %q: %v", line, err)
		}
		out[msg["id"].(string)] = msg
	}
	return out
}

// canonicalIRDigest computes the spec-defined sha256 over sorted-key compact UTF-8 JSON.
func canonicalIRDigest(t *testing.T, doc harnest.IRDocument) string {
	t.Helper()
	var generic any
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal IR: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		t.Fatalf("decode IR tree: %v", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		t.Fatalf("re-encode canonical IR: %v", err)
	}
	sum := sha256.Sum256([]byte(strings.TrimRight(buf.String(), "\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// normalizeJSON round-trips v through encoding/json to match wire-decoded generic types.
func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal value: %v", err)
	}
	return out
}

// loadPublishedSchema parses a JSON Schema file relative to this test package.
func loadPublishedSchema(t *testing.T, relPath string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(relPath))
	if err != nil {
		t.Fatalf("read schema %s: %v", relPath, err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("decode schema %s: %v", relPath, err)
	}
	return schema
}

// validateDoc fails t if val violates rootSchema.
func validateDoc(t *testing.T, rootSchema map[string]any, val any) {
	t.Helper()
	if errs := checkSchema(rootSchema, rootSchema, val, "$"); len(errs) > 0 {
		t.Fatalf("schema validation failed:\n%s", strings.Join(errs, "\n"))
	}
}

// checkSchema validates val against a subset of JSON Schema Draft 2020-12 using stdlib only.
func checkSchema(root, schema map[string]any, val any, path string) []string {
	// Resolve local JSON Pointer $ref before checking sibling keywords.
	if ref, ok := schema["$ref"].(string); ok {
		target, err := resolveRef(root, ref)
		if err != nil {
			return []string{fmt.Sprintf("%s: %v", path, err)}
		}
		return checkSchema(root, target, val, path)
	}
	var errs []string
	errs = append(errs, checkOneOf(root, schema, val, path)...)
	errs = append(errs, checkConstAndEnum(schema, val, path)...)
	errs = append(errs, checkTypes(schema, val, path)...)
	// Stop deeper checks if primary type already failed.
	if len(errs) > 0 {
		return errs
	}
	errs = append(errs, checkScalars(schema, val, path)...)
	errs = append(errs, checkObject(root, schema, val, path)...)
	errs = append(errs, checkArray(root, schema, val, path)...)
	return errs
}

// resolveRef follows local "#/$defs/..." JSON pointers inside root.
func resolveRef(root map[string]any, ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("unsupported ref %q", ref)
	}
	var curr any = root
	for _, seg := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		obj, ok := curr.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("ref %q traversed non-object at %q", ref, seg)
		}
		curr = obj[seg]
	}
	target, ok := curr.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("ref %q did not resolve to an object", ref)
	}
	return target, nil
}

// checkOneOf requires exactly one branch in oneOf to match when present.
func checkOneOf(root, schema map[string]any, val any, path string) []string {
	branches, ok := schema["oneOf"].([]any)
	if !ok {
		return nil
	}
	matches := 0
	for _, b := range branches {
		if sub, isObj := b.(map[string]any); isObj && len(checkSchema(root, sub, val, path)) == 0 {
			matches++
		}
	}
	// Report mismatch when zero or multiple branches succeeded.
	if matches != 1 {
		return []string{fmt.Sprintf("%s: matched %d oneOf branches (want 1)", path, matches)}
	}
	return nil
}

// checkConstAndEnum enforces const equality and enum membership.
func checkConstAndEnum(schema map[string]any, val any, path string) []string {
	var errs []string
	if want, exists := schema["const"]; exists && !reflect.DeepEqual(val, want) {
		errs = append(errs, fmt.Sprintf("%s: got %#v want const %#v", path, val, want))
	}
	if values, ok := schema["enum"].([]any); ok && !enumContains(values, val) {
		errs = append(errs, fmt.Sprintf("%s: %#v not in enum %#v", path, val, values))
	}
	return errs
}

// enumContains checks deep equality against each enum candidate.
func enumContains(values []any, val any) bool {
	for _, candidate := range values {
		if reflect.DeepEqual(val, candidate) {
			return true
		}
	}
	return false
}

// checkTypes checks single-string or array-of-strings JSON Schema type constraints.
func checkTypes(schema map[string]any, val any, path string) []string {
	rawType, exists := schema["type"]
	if !exists {
		return nil
	}
	got := jsonTypeName(val)
	if single, ok := rawType.(string); ok {
		return matchSingleType(got, single, path)
	}
	if list, ok := rawType.([]any); ok {
		return matchUnionType(got, list, path)
	}
	return nil
}

// matchSingleType allows integer values where number is expected.
func matchSingleType(got, want, path string) []string {
	if got == want || (want == "number" && got == "integer") {
		return nil
	}
	return []string{fmt.Sprintf("%s: got type %s want %s", path, got, want)}
}

// matchUnionType checks whether got matches any listed JSON Schema type.
func matchUnionType(got string, allowed []any, path string) []string {
	for _, entry := range allowed {
		if name, ok := entry.(string); ok && len(matchSingleType(got, name, path)) == 0 {
			return nil
		}
	}
	return []string{fmt.Sprintf("%s: got type %s want one of %v", path, got, allowed)}
}

// jsonTypeName returns the JSON Schema primitive type name for a decoded value.
func jsonTypeName(val any) string {
	switch v := val.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if v == float64(int64(v)) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", val)
	}
}

// checkScalars enforces minLength, pattern, minimum, exclusiveMinimum, and maximum.
func checkScalars(schema map[string]any, val any, path string) []string {
	if text, ok := val.(string); ok {
		return checkStringBounds(schema, text, path)
	}
	if num, ok := val.(float64); ok {
		return checkNumberBounds(schema, num, path)
	}
	return nil
}

// checkStringBounds validates minLength and pattern constraints.
func checkStringBounds(schema map[string]any, text, path string) []string {
	var errs []string
	if minLen, ok := schema["minLength"].(float64); ok && len(text) < int(minLen) {
		errs = append(errs, fmt.Sprintf("%s: length %d < minLength %d", path, len(text), int(minLen)))
	}
	if pat, ok := schema["pattern"].(string); ok {
		re, err := regexp.Compile(pat)
		if err != nil || !re.MatchString(text) {
			errs = append(errs, fmt.Sprintf("%s: %q does not match pattern %q", path, text, pat))
		}
	}
	return errs
}

// checkNumberBounds validates minimum, exclusiveMinimum, and maximum constraints.
func checkNumberBounds(schema map[string]any, num float64, path string) []string {
	var errs []string
	if minVal, ok := schema["minimum"].(float64); ok && num < minVal {
		errs = append(errs, fmt.Sprintf("%s: %v < minimum %v", path, num, minVal))
	}
	if exMin, ok := schema["exclusiveMinimum"].(float64); ok && num <= exMin {
		errs = append(errs, fmt.Sprintf("%s: %v <= exclusiveMinimum %v", path, num, exMin))
	}
	if maxVal, ok := schema["maximum"].(float64); ok && num > maxVal {
		errs = append(errs, fmt.Sprintf("%s: %v > maximum %v", path, num, maxVal))
	}
	return errs
}

// checkObject validates required keys, declared properties, and additionalProperties.
func checkObject(root, schema map[string]any, val any, path string) []string {
	obj, ok := val.(map[string]any)
	if !ok {
		return nil
	}
	var errs []string
	if reqs, ok := schema["required"].([]any); ok {
		for _, r := range reqs {
			key := r.(string)
			if _, exists := obj[key]; !exists {
				errs = append(errs, fmt.Sprintf("%s: missing required property %q", path, key))
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for key, propVal := range obj {
		if propSchema, defined := props[key].(map[string]any); defined {
			errs = append(errs, checkSchema(root, propSchema, propVal, path+"."+key)...)
			continue
		}
		errs = append(errs, checkAdditionalProperty(root, schema, key, propVal, path)...)
	}
	return errs
}

// checkAdditionalProperty handles additionalProperties: false or schema object.
func checkAdditionalProperty(root, schema map[string]any, key string, val any, path string) []string {
	extra, exists := schema["additionalProperties"]
	if !exists {
		return nil
	}
	if allowed, isBool := extra.(bool); isBool && !allowed {
		return []string{fmt.Sprintf("%s: unexpected property %q", path, key)}
	}
	if sub, isObj := extra.(map[string]any); isObj {
		return checkSchema(root, sub, val, path+"."+key)
	}
	return nil
}

// checkArray validates every element of an array against items.
func checkArray(root, schema map[string]any, val any, path string) []string {
	items, ok := val.([]any)
	if !ok {
		return nil
	}
	itemSchema, hasItems := schema["items"].(map[string]any)
	if !hasItems {
		return nil
	}
	var errs []string
	for idx, elem := range items {
		errs = append(errs, checkSchema(root, itemSchema, elem, path+"["+strconv.Itoa(idx)+"]")...)
	}
	return errs
}
