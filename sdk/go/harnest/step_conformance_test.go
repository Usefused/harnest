// Runs the shared lifecycle step cases against the Go library.
package harnest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/unit"
)

// stepFixture is sdk/protocol/conformance/step_cases.json.
type stepFixture struct {
	Features   map[string]any    `json:"features"`
	ModelRoles map[string]string `json:"modelRoles"`
	Cases      []stepCase        `json:"cases"`
}

// stepCase is one request with the host calls it causes.
type stepCase struct {
	Name    string         `json:"name"`
	Request map[string]any `json:"request"`
	Host    []struct {
		Call  map[string]any `json:"call"`
		Reply map[string]any `json:"reply"`
	} `json:"host"`
	Expect map[string]any `json:"expect"`
}

// registerFixture registers the project that the shared cases describe.
func registerFixture(r *Registry) {
	r.registerRole("small", NewModel(ModelConfig{ID: "small", ModelEnv: "SMALL_MODEL"}))
	r.registerRole("decision", NewModel(ModelConfig{ID: "decision", ModelEnv: "DECISION_MODEL"}))
	r.RegisterMemory(MemoryConfig{
		Capture: map[string]string{"decisions": "Choices"}, IdleMinutes: 5,
		When: func(_ context.Context, p MemoryProgress) (bool, error) { return p.Turns >= 2 && !p.Idle, nil },
		Extract: func(ctx context.Context, in MemoryInput) (MemoryExtract, error) {
			answers, err := Decide(ctx, map[string]any{"detail": "refund A1"},
				Predicate("keep", "Keep it?"), Choice("type", "What is it?", "lasting", "quoted"), Score("weight", "How much does it matter?", 0, 10))
			if err != nil || !answers["keep"].Yes() {
				return MemoryExtract{}, err
			}
			details := []any{"refund A1", answers["type"].Choice, *answers["weight"].Score}
			return MemoryExtract{Fields: map[string]any{"decisions": details}, Summary: fmt.Sprintf("%d messages", len(in.Messages))}, nil
		},
		Save: func(_ context.Context, s MemorySnapshot) error {
			if s.UserID == "" {
				return errors.New("a snapshot needs its user")
			}
			return nil
		},
		Load: func(_ context.Context, q MemoryQuery) (any, error) { return map[string]any{"user": q.UserID}, nil },
	})
	r.RegisterCompaction(CompactionFeature{Summarize: func(_ context.Context, h History) (Summary, error) {
		return Summary{Summary: h.PreviousSummary + " 2 more."}, nil
	}})
	r.RegisterEvalsImprovement(EvalsImprovementConfig{
		Checks: map[string]string{"resolved": "Solved?"}, PassScore: 0.7, DailyLimit: 100, Version: "3",
		Select: func(ctx context.Context, run FinishedRun) (bool, error) { return SampleRuns(0.5)(ctx, run) },
		Judge: func(_ context.Context, run RunToJudge) (Judgement, error) {
			reasons := map[string]string{}
			if run.Source == "test" && run.Answer == run.Expected {
				reasons["resolved"] = "matches the expected answer"
			}
			return Judgement{Scores: map[string]float64{"resolved": float64(len(run.Checks))}, Reasons: reasons}, nil
		},
	})
	r.RegisterSkillsImprovement(SkillsImprovementConfig{
		Capture: func(ctx context.Context, run WorkflowRun) (*Workflow, error) {
			if run.Outcome != "succeeded" {
				return nil, nil
			}
			return CaptureWorkflow(ctx, run)
		},
		Decide: func(ctx context.Context, in DecideInput) (SkillDecision, error) { return SameToolSequence(3)(ctx, in) },
		Draft: func(_ context.Context, in DraftInput) (*SkillDraft, error) {
			return &SkillDraft{Name: in.Group.Steps[1][0] + "-order", Description: "Refund an order.", Instructions: "1. Use find.\n2. Use refund."}, nil
		},
		OnProposal: func(ctx context.Context, p SkillProposal) error { return SaveProposal(ctx, p) },
	})
}

// TestLifecycleStepConformance checks the compiled features and every shared case.
func TestLifecycleStepConformance(t *testing.T) {
	raw, err := os.ReadFile("../../protocol/conformance/step_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture stepFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	registerFixture(reg)
	doc, features := emitRuntime(t, reg)
	var compiled map[string]any
	_ = json.Unmarshal([]byte(features), &compiled)
	if !reflect.DeepEqual(compiled, fixture.Features) {
		t.Fatalf("compiled features differ:\n%s", features)
	}
	if doc.Runtime.ModelRoles.Small != fixture.ModelRoles["small"] || doc.Runtime.ModelRoles.Decision != fixture.ModelRoles["decision"] {
		t.Fatalf("model roles: %+v", doc.Runtime.ModelRoles)
	}
	units, _ := collectUnitRegistrations(reg)
	for _, item := range fixture.Cases {
		t.Run(item.Name, func(t *testing.T) { runStepCase(t, units, item) })
	}
}

// runStepCase plays the host for one request.
func runStepCase(t *testing.T, units []unit.Registration, item stepCase) {
	t.Helper()
	requests, send := io.Pipe()
	receive, responses := io.Pipe()
	go func() {
		_ = unit.Serve(requests, responses, nil, units...)
		_ = responses.Close()
	}()
	defer send.Close()
	encoder := json.NewEncoder(send)
	if err := encoder.Encode(item.Request); err != nil {
		t.Fatal(err)
	}
	step := 0
	scanner := bufio.NewScanner(receive)
	for scanner.Scan() {
		var message map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			t.Fatal(err)
		}
		call, isCall := message["call"].(map[string]any)
		if !isCall {
			if step != len(item.Host) || !matchesFixture(message, item.Expect) {
				t.Fatalf("after %d host calls got %s", step, scanner.Text())
			}
			return
		}
		if step >= len(item.Host) || !matchesFixture(call, item.Host[step].Call) {
			t.Fatalf("unexpected host call %s", scanner.Text())
		}
		reply := map[string]any{"seq": call["seq"]}
		for key, value := range item.Host[step].Reply {
			reply[key] = value
		}
		step++
		_ = encoder.Encode(map[string]any{"v": 1, "id": message["id"], "reply": reply})
	}
	t.Fatal("no response")
}

// matchesFixture applies the matching rules of sdk/protocol/conformance/README.md.
func matchesFixture(got, want any) bool {
	switch expected := want.(type) {
	case map[string]any:
		if text, ok := expected["$contains"].(string); ok {
			actual, isText := got.(string)
			return isText && strings.Contains(actual, text)
		}
		actual, ok := got.(map[string]any)
		for key, value := range expected {
			found, exists := actual[key]
			ok = ok && exists && matchesFixture(found, value)
		}
		return ok
	case []any:
		actual, ok := got.([]any)
		ok = ok && len(actual) == len(expected)
		for i := range expected {
			ok = ok && matchesFixture(actual[i], expected[i])
		}
		return ok
	default:
		return reflect.DeepEqual(got, want)
	}
}
