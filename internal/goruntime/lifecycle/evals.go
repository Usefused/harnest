// Scores finished runs and test cases with the project's evaluator: Harnest's own, or the project's judge function.
package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
)

// defaultSampleRate scores one in ten runs.
const defaultSampleRate = 0.1

// defaultPassScore separates a passed test case from a failed one.
const defaultPassScore = 0.5

// defaultChecks are the questions asked when the project names none.
var defaultChecks = map[string]string{
	"resolved": "Did the agent solve what the user asked for?",
}

// ExportScores sends scores to the project's monitoring. It may be nil.
type ExportScores func(ctx context.Context, rec contract.EvalCaptureRecord) error

// Evals runs the evals_improvement steps.
type Evals struct {
	steps    *Steps
	sessions *Sessions
	settings map[string]any
}

// NewEvals registers the evals_improvement builtins and returns the feature.
func NewEvals(steps *Steps, sessions *Sessions, decider contract.DecisionProvider, records contract.EvalCaptureStore, export ExportScores) *Evals {
	spec, _ := steps.doc.Feature(agentir.FeatureEvalsImprovement)
	steps.AddBuiltin("evals_improvement.select", sampleRuns)
	steps.AddBuiltin("evals_improvement.judge", func(ctx context.Context, _ Call, _ map[string]any, raw json.RawMessage) (any, error) {
		return judgeRun(ctx, decider, raw)
	})
	steps.AddBuiltin("evals_improvement.on_result", func(ctx context.Context, call Call, _ map[string]any, raw json.RawMessage) (any, error) {
		return nil, recordScores(ctx, records, export, call, raw)
	})
	return &Evals{steps: steps, sessions: sessions, settings: spec.Settings}
}

// Score selects, judges and records one finished run.
func (e *Evals) Score(ctx context.Context, job Job) error {
	rec, call, err := e.sessions.Open(ctx, job)
	if err != nil || rec == nil {
		return err
	}
	run := FinishedRun{RunID: job.RunID, SessionID: rec.ID, UserID: call.UserID(), Agent: job.Agent}
	var chosen bool
	if err := e.steps.Run(ctx, "evals_improvement.select", call, run, &chosen); err != nil || !chosen {
		return err
	}
	input := RunToJudge{FinishedRun: run, Source: SourceRun, Messages: Transcript(messagesBetween(rec.Messages, job.From, job.To))}
	input.Request, input.Answer = firstAndLast(input.Messages)
	verdict, err := e.Judge(ctx, call, input)
	if err != nil {
		return err
	}
	return e.steps.Run(ctx, "evals_improvement.on_result", call, EvalResult{FinishedRun: run, Scores: verdict.Scores}, nil)
}

// Judge scores one run or test case. Live scoring and `harnest test --evals` both end here.
func (e *Evals) Judge(ctx context.Context, call Call, run RunToJudge) (Judgement, error) {
	run.Checks = descriptions(e.settings["checks"], defaultChecks)
	var verdict Judgement
	if err := e.steps.Run(ctx, "evals_improvement.judge", call, run, &verdict); err != nil {
		return Judgement{}, err
	}
	return verdict, checkScores(verdict.Scores)
}

// PassScore is the lowest score that passes a test case.
func (e *Evals) PassScore() float64 {
	return number(e.settings, "passScore", defaultPassScore)
}

// firstAndLast returns the user's request and the agent's final answer.
func firstAndLast(messages []Message) (request, answer string) {
	for _, msg := range messages {
		// Harnest can add a correction mid-run; only the opening message is the request.
		if msg.Role == "user" && request == "" {
			request = msg.Text
		}
		if msg.Role == "assistant" && msg.Tool == "" {
			answer = msg.Text
		}
	}
	return request, answer
}

// checkScores rejects values that would distort averages, such as a score out of 10.
func checkScores(scores map[string]float64) error {
	if len(scores) == 0 {
		return fmt.Errorf("evals_improvement.judge returned no scores")
	}
	for name, score := range scores {
		if math.IsNaN(score) || score < 0 || score > 1 {
			return fmt.Errorf("evals_improvement.judge returned %q outside 0 to 1", name)
		}
	}
	return nil
}

// sampleRuns is evals_improvement.select. The run's ID decides, so a retry makes the same choice.
func sampleRuns(_ context.Context, _ Call, with map[string]any, raw json.RawMessage) (any, error) {
	var run FinishedRun
	if err := decodeInput(raw, &run); err != nil {
		return nil, err
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(run.RunID))
	// Similar IDs give similar FNV values, so mix the bits before using them as a fraction.
	mixed := hash.Sum64() * 0x9E3779B97F4A7C15
	mixed ^= mixed >> 32
	return float64(mixed%1_000_000)/1_000_000 < number(with, "rate", defaultSampleRate), nil
}

// judgeRun is evals_improvement.judge: one decision call that answers every check.
func judgeRun(ctx context.Context, decider contract.DecisionProvider, raw json.RawMessage) (Judgement, error) {
	var run RunToJudge
	if err := decodeInput(raw, &run); err != nil {
		return Judgement{}, err
	}
	names := make([]string, 0, len(run.Checks))
	for name := range run.Checks {
		names = append(names, name)
	}
	sort.Strings(names)
	reqs := make([]contract.DecisionRequest, 0, len(names))
	for _, name := range names {
		reqs = append(reqs, contract.DecisionRequest{Kind: contract.DecisionKindPredicate, Name: name, Prompt: run.Checks[name]})
	}
	input := map[string]any{"messages": run.Messages}
	// A test case says what a good answer looks like.
	if run.Expected != "" {
		input["expected_answer"] = run.Expected
	}
	answers, err := decisions.DecideAll(ctx, decider, input, reqs)
	if err != nil {
		return Judgement{}, err
	}
	scores := make(map[string]float64, len(answers))
	for name, answer := range answers {
		scores[name] = 0
		if *answer.Predicate {
			scores[name] = 1
		}
	}
	return Judgement{Scores: scores}, nil
}

// recordScores is evals_improvement.on_result. The record has numbers and references, never conversation text.
func recordScores(ctx context.Context, records contract.EvalCaptureStore, export ExportScores, call Call, raw json.RawMessage) error {
	var result EvalResult
	if err := decodeInput(raw, &result); err != nil {
		return err
	}
	// Without the ID, every record would replace the previous one.
	if result.RunID == "" {
		return fmt.Errorf("an eval result needs a run_id")
	}
	scores := make(map[string]any, len(result.Scores))
	for name, score := range result.Scores {
		scores[name] = score
	}
	rec := contract.EvalCaptureRecord{
		// The run's ID keeps a retry from counting twice.
		ID: "eval_" + result.RunID, ResponseID: result.RunID, SessionID: call.SessionID, UserID: call.UserID(),
		Outcome: "completed", Scores: scores, CreatedAt: time.Now().UTC(),
		Metadata: map[string]any{"source": agentir.FeatureEvalsImprovement, "agent": result.Agent},
	}
	if records != nil {
		if err := records.Save(ctx, rec); err != nil {
			return err
		}
	}
	// Projects without an exporter only keep the stored scores.
	if export == nil {
		return nil
	}
	return export(ctx, rec)
}
