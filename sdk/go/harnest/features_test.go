// Verifies what lifecycle code compiles to, and how replaced steps run.
package harnest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// emitRuntime returns the runtime section that a registry compiles to.
func emitRuntime(t *testing.T, r *Registry) (IRDocument, string) {
	t.Helper()
	manifest, err := r.BuildManifest(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(manifest.IR.Runtime.Features)
	if err != nil {
		t.Fatal(err)
	}
	return manifest.IR, string(raw)
}

// saveElsewhere replaces a step.
func saveElsewhere(context.Context, MemorySnapshot) error { return nil }

// TestDefaultStepsCompileToBuiltins checks that naming a builtin and leaving it out mean the same, and that the project's
// own save and load stay out until they are connected.
func TestDefaultStepsCompileToBuiltins(t *testing.T) {
	named, empty := NewRegistry(), NewRegistry()
	named.Lifecycle().Memory(MemoryConfig{When: EveryTurns(10), Extract: ExtractMemory})
	empty.Lifecycle().Memory(MemoryConfig{})
	want := `{"memory":{"steps":{"extract":{"builtin":"extract_memory"},"when":{"builtin":"every_turns","with":{"turns":10}}}}}`
	for name, reg := range map[string]*Registry{"named": named, "empty": empty} {
		doc, got := emitRuntime(t, reg)
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
		if len(doc.Hooks) != 0 {
			t.Errorf("%s: builtins need no units, got %v", name, doc.Hooks)
		}
	}
}

// TestReplacedStepsCompileToUnits checks unit names, options and settings.
func TestReplacedStepsCompileToUnits(t *testing.T) {
	reg := NewRegistry()
	reg.Lifecycle().Memory(MemoryConfig{
		Capture: map[string]string{"decisions": "Choices"}, IdleMinutes: 5,
		When: EveryTurns(3), Save: saveElsewhere,
		Load: func(context.Context, MemoryQuery) (any, error) { return nil, nil },
	})
	reg.Lifecycle().EvalsImprovement(EvalsImprovementConfig{
		Select: func(context.Context, FinishedRun) (bool, error) { return true, nil },
	})
	doc, _ := emitRuntime(t, reg)
	memory := doc.Runtime.Features["memory"]
	if memory.Steps["save"].Unit != "memory_save" || memory.Steps["load"].Unit != "memory_load" || memory.Steps["when"].With["turns"] != 3 {
		t.Fatalf("memory steps: %+v", memory.Steps)
	}
	if memory.Settings["idleMinutes"] != 5.0 || memory.Settings["maxBytes"] != nil {
		t.Fatalf("settings: %v", memory.Settings)
	}
	if doc.Runtime.Features["evals_improvement"].Steps["select"].Unit != "evals_improvement_select" {
		t.Fatalf("evals steps: %+v", doc.Runtime.Features["evals_improvement"])
	}
	if hook := doc.Hooks["memory_save"]; hook.Runtime.Kind != "native_go" || *hook.Runtime.Symbol != "memory_save" {
		t.Fatalf("hook: %+v", hook)
	}
}

// TestMemoryHooksMayLiveInAnotherLanguage checks a hook that is only named, and that a wrong step name is reported.
func TestMemoryHooksMayLiveInAnotherLanguage(t *testing.T) {
	reg := NewRegistry()
	reg.Lifecycle().Memory(MemoryConfig{Units: map[string]string{"load": "crm_notes"}})
	doc, _ := emitRuntime(t, reg)
	steps := doc.Runtime.Features["memory"].Steps
	if _, saves := steps["save"]; saves || steps["load"].Unit != "crm_notes" {
		t.Fatalf("memory steps: %+v", steps)
	}
	wrong := NewRegistry()
	wrong.Lifecycle().Memory(MemoryConfig{Units: map[string]string{"store": "crm_notes"}})
	if _, err := wrong.BuildManifest(nil); err == nil || !strings.Contains(err.Error(), `memory has no step "store"`) {
		t.Fatalf("got %v", err)
	}
}

// TestBackgroundModelsHaveNoDefaultName checks roles, and that an unset model does not become the agent's default.
func TestBackgroundModelsHaveNoDefaultName(t *testing.T) {
	reg := NewRegistry()
	reg.Lifecycle().SmallModel(NewModel(ModelConfig{ID: "small", Provider: "openai_compatible", ModelEnv: "SMALL_MODEL", TLS: &ModelTLS{CAFile: "ca.pem"}}))
	doc, _ := emitRuntime(t, reg)
	small := doc.Models["small"]
	if doc.Runtime.ModelRoles.Small != "small" || small.Model != "" || *small.ModelEnv != "SMALL_MODEL" || small.TLS.CAFile != "ca.pem" {
		t.Fatalf("role %+v model %+v", doc.Runtime.ModelRoles, small)
	}
}

// TestConflictingRegistrationsFailTheCompile checks duplicates across files.
func TestConflictingRegistrationsFailTheCompile(t *testing.T) {
	cases := map[string]func(*Registry){
		"memory is registered more than once": func(r *Registry) {
			r.Lifecycle().Memory(MemoryConfig{})
			r.Lifecycle().Memory(MemoryConfig{})
		},
		"small model is registered more than once": func(r *Registry) {
			r.Lifecycle().SmallModel(&Model{})
			r.Lifecycle().SmallModel(&Model{})
		},
		`hook "memory_save" has the name of a lifecycle step`: func(r *Registry) {
			r.Lifecycle().Memory(MemoryConfig{Save: saveElsewhere})
			hook := NewHookFunc(func(*Ctx) (any, error) { return nil, nil })
			hook.name = "memory_save"
			r.RegisterHookUnit(hook)
		},
	}
	for want, register := range cases {
		reg := NewRegistry()
		register(reg)
		if _, err := reg.BuildManifest(nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

// TestWrappedStepCallsTheHost checks step.run from inside a derived context, with the step's own data.
func TestWrappedStepCallsTheHost(t *testing.T) {
	var got struct {
		Op        string        `json:"op"`
		Args      stepArguments `json:"args"`
		Principal AuthPrincipal `json:"principal"`
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"ok": null}`))
	}))
	defer host.Close()
	reg := NewRegistry()
	reg.Lifecycle().EvalsImprovement(EvalsImprovementConfig{OnResult: func(ctx context.Context, r EvalResult) error {
		r.Scores["checked"] = 1
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return RecordScores(ctx, r)
	}})
	runner, err := newUnitRunner(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	res := runner.Execute(context.Background(), BridgeToolExecuteRequest{
		Name: "evals_improvement_on_result", InvocationID: "run", CallID: "c", SessionID: "s", CallbackURL: host.URL, CallbackToken: "t",
		Principal: AuthPrincipal{UserID: "ana"},
		Input:     map[string]any{"run_id": "r-1", "scores": map[string]any{"polite": 0.5}},
	})
	if res.IsErr {
		t.Fatal(res.Error)
	}
	if got.Op != "step.run" || got.Args.Step != "evals_improvement.on_result" || got.Args.Input.RunID != "r-1" || got.Args.Input.Scores["checked"] != 1 || got.Principal.UserID != "ana" {
		t.Fatalf("host got %+v", got)
	}
}

// stepArguments is what step.run sends.
type stepArguments struct {
	Step  string     `json:"step"`
	Input EvalResult `json:"input"`
}

// TestBuiltinsNeedARunningAgent checks the message for a call outside a step.
func TestBuiltinsNeedARunningAgent(t *testing.T) {
	if err := RecordScores(context.Background(), EvalResult{}); err == nil || !strings.Contains(err.Error(), "context") {
		t.Fatalf("got %v", err)
	}
	if _, err := Decide(context.Background(), "x", Predicate("keep", "Keep it?")); err == nil || !strings.Contains(err.Error(), "context") {
		t.Fatalf("got %v", err)
	}
}
