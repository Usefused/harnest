// Scores finished runs and test cases with the project's evaluator: Harnest's own, or the project's judge function.
package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

// Statuses of a stored record. They are also what the review page of the Playground shows for each check.
const (
	StatusScored  = "scored"
	StatusError   = "error"
	StatusTimeout = "timeout"
	StatusBudget  = "budget"
)

// Evals runs the evals_improvement steps.
type Evals struct {
	cfg      EvalsConfig
	settings map[string]any
}

// EvalsConfig connects the feature to one agent.
type EvalsConfig struct {
	Steps    *Steps
	Sessions *Sessions
	Decider  contract.DecisionProvider
	// Records keeps scores and the reasons for missing ones. It may be nil.
	Records contract.EvalCaptureStore
	// Budget counts evaluator calls for the daily limit.
	Budget contract.EvalBudgetStore
	Export ExportScores
	// Model names the decision model, so a change of model shows in the evaluator's version.
	Model string
}

// NewEvals registers the evals_improvement builtins and returns the feature.
func NewEvals(cfg EvalsConfig) *Evals {
	spec, _ := cfg.Steps.doc.Feature(agentir.FeatureEvalsImprovement)
	cfg.Steps.AddBuiltin("evals_improvement.select", sampleRuns)
	cfg.Steps.AddBuiltin("evals_improvement.judge", func(ctx context.Context, _ Call, _ map[string]any, raw json.RawMessage) (any, error) {
		return judgeRun(ctx, cfg.Decider, raw)
	})
	cfg.Steps.AddBuiltin("evals_improvement.on_result", func(ctx context.Context, call Call, _ map[string]any, raw json.RawMessage) (any, error) {
		return nil, recordScores(ctx, cfg.Records, cfg.Export, call, raw)
	})
	return &Evals{cfg: cfg, settings: spec.Settings}
}

// Score selects, judges and records one finished run. The scheduler repeats it after an error.
func (e *Evals) Score(ctx context.Context, job Job) error {
	rec, call, err := e.cfg.Sessions.Open(ctx, job)
	if err != nil || rec == nil {
		return err
	}
	run := FinishedRun{RunID: job.RunID, SessionID: rec.ID, UserID: call.UserID(), Agent: job.Agent, Scheduled: job.Scheduled}
	var chosen bool
	if err := e.cfg.Steps.Run(ctx, "evals_improvement.select", call, run, &chosen); err != nil || !chosen {
		return err
	}
	// A repeated job may only have failed to pass the scores on. Judging again would cost another call.
	scores, err := e.savedScores(ctx, run.RunID)
	if err != nil {
		return err
	}
	if scores == nil {
		input := RunToJudge{FinishedRun: run, Source: SourceRun, Messages: Transcript(messagesBetween(rec.Messages, job.From, job.To))}
		input.Request, input.Answer = firstAndLast(input.Messages)
		if scores, err = e.judgeLive(ctx, call, input); err != nil || scores == nil {
			return err
		}
	}
	result := EvalResult{FinishedRun: run, Scores: scores, Versions: e.Versions(scores), PassScore: e.PassScore()}
	if err := e.cfg.Steps.Run(ctx, "evals_improvement.on_result", call, result, nil); err != nil {
		e.noteMissing(ctx, call, run, StatusError, "the on_result step failed; see the server log")
		return err
	}
	return nil
}

// judgeLive scores a live run within the daily limit. It returns nothing when the limit is reached.
func (e *Evals) judgeLive(ctx context.Context, call Call, run RunToJudge) (map[string]float64, error) {
	if limit := int(number(e.settings, "dailyLimit", 0)); limit > 0 {
		allowed, err := e.cfg.Budget.ReserveEvalCall(ctx, run.Agent, time.Now().UTC().Format(time.DateOnly), limit)
		// Without the count nobody knows what another call would cost.
		if err != nil {
			return nil, fmt.Errorf("count evaluator calls: %w", err)
		}
		if !allowed {
			e.noteMissing(ctx, call, run.FinishedRun, StatusBudget, fmt.Sprintf("the daily limit of %d evaluator calls was reached", limit))
			return nil, nil
		}
	}
	verdict, err := e.Judge(ctx, call, run)
	if err != nil {
		status, detail := missingReason(ctx, err)
		e.noteMissing(ctx, call, run.FinishedRun, status, detail)
		return nil, err
	}
	return verdict.Scores, nil
}

// errBadScores reports an evaluator that answered with something other than scores.
var errBadScores = errors.New("evals_improvement.judge must return scores from 0 to 1")

// missingReason describes a failure without its text, which may quote the conversation.
func missingReason(ctx context.Context, err error) (status, detail string) {
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return StatusError, "the server stopped before the evaluator answered"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return StatusTimeout, "the evaluator did not answer in time"
	case errors.Is(err, errBadScores):
		return StatusError, "the evaluator did not return scores from 0 to 1"
	default:
		return StatusError, "the evaluator failed; see the server log"
	}
}

// noteTimeout bounds saving a reason, which also happens while the server stops.
const noteTimeout = 5 * time.Second

// noteMissing saves why a selected run has no scores. Without it, missing scores would look like fewer runs.
func (e *Evals) noteMissing(ctx context.Context, call Call, run FinishedRun, status, detail string) {
	if e.cfg.Records == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noteTimeout)
	defer cancel()
	// Scores that arrived must never be replaced by a later problem.
	if scores, err := e.savedScores(ctx, run.RunID); err != nil || scores != nil {
		return
	}
	rec := evalRecord(call, run, status)
	rec.Metadata["detail"] = detail
	rec.Metadata["versions"] = storedVersions(e.Versions(e.knownChecks()))
	rec.Metadata["pass_score"] = e.PassScore()
	// The failure itself is already reported, and saving the note is only an extra.
	_ = e.cfg.Records.Save(ctx, rec)
}

// savedScores returns the scores that an earlier attempt stored for a run, or nil.
func (e *Evals) savedScores(ctx context.Context, runID string) (map[string]float64, error) {
	if e.cfg.Records == nil {
		return nil, nil
	}
	rec, err := e.cfg.Records.Get(ctx, evalRecordID(runID))
	if err != nil || rec == nil || rec.Metadata["status"] != StatusScored {
		return nil, err
	}
	scores := map[string]float64{}
	for name, value := range rec.Scores {
		if score, ok := agentir.SettingNumber(value); ok {
			scores[name] = score
		}
	}
	return scores, nil
}

// Judge scores one run or test case. Live scoring and `harnest test --evals` both end here.
func (e *Evals) Judge(ctx context.Context, call Call, run RunToJudge) (Judgement, error) {
	run.Checks = e.checks()
	var verdict Judgement
	if err := e.cfg.Steps.Run(ctx, "evals_improvement.judge", call, run, &verdict); err != nil {
		return Judgement{}, err
	}
	return verdict, checkScores(verdict.Scores)
}

// checks returns the questions about a run.
func (e *Evals) checks() map[string]string {
	return descriptions(e.settings["checks"], defaultChecks)
}

// knownChecks names the scores to expect. An evaluator of the project may use names that Harnest learns only from its answer.
func (e *Evals) knownChecks() map[string]float64 {
	names := map[string]float64{}
	if _, declared := e.settings["checks"]; !declared && e.judgeUnit() != "" {
		return names
	}
	for name := range e.checks() {
		names[name] = 0
	}
	return names
}

// judgeUnit names the project's own evaluator, or returns an empty string for Harnest's.
func (e *Evals) judgeUnit() string {
	spec, _, _ := e.cfg.Steps.resolve("evals_improvement.judge")
	return spec.Unit
}

// Versions says which evaluator produced each score. A project names its own version. Otherwise the version
// changes with the question, the model and Harnest's instructions, so a jump in scores can be explained.
func (e *Evals) Versions(scores map[string]float64) map[string]string {
	chosen, _ := e.settings["version"].(string)
	judge, checks := e.judgeUnit(), e.checks()
	if judge == "" {
		judge = decisions.PromptID()
	}
	out := make(map[string]string, len(scores))
	for name := range scores {
		out[name] = chosen
		if chosen == "" {
			raw, _ := json.Marshal([]string{judge, e.cfg.Model, checks[name]})
			sum := sha256.Sum256(raw)
			out[name] = hex.EncodeToString(sum[:4])
		}
	}
	return out
}

// PassScore is the lowest score that passes a test case.
func (e *Evals) PassScore() float64 {
	return number(e.settings, "passScore", defaultPassScore)
}

// firstAndLast returns the request, from the user or a schedule, and the agent's final answer.
func firstAndLast(messages []Message) (request, answer string) {
	for _, msg := range messages {
		// Harnest can add a correction mid-run; only the opening message is the request.
		if (msg.Role == "user" || msg.Role == RoleSchedule) && request == "" {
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
		return fmt.Errorf("%w: it returned none", errBadScores)
	}
	for name, score := range scores {
		if math.IsNaN(score) || score < 0 || score > 1 {
			return fmt.Errorf("%w: %q is outside", errBadScores, name)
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
	// The checks ask about a user, and this run has none.
	if run.Scheduled {
		input["note"] = "A schedule started this run. Judge the line with the role \"schedule\" as the user's request."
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

// evalRecordID names a run's record. The run's ID keeps a retry from counting twice.
func evalRecordID(runID string) string {
	return "eval_" + runID
}

// evalRecord starts a record with references only.
func evalRecord(call Call, run FinishedRun, status string) contract.EvalCaptureRecord {
	return contract.EvalCaptureRecord{
		ID: evalRecordID(run.RunID), ResponseID: run.RunID, SessionID: call.SessionID, UserID: call.UserID(),
		Outcome: "completed", CreatedAt: time.Now().UTC(),
		Metadata: map[string]any{"source": agentir.FeatureEvalsImprovement, "agent": run.Agent, "status": status, "scheduled": run.Scheduled},
	}
}

// storedVersions gives versions the form that every store returns, including the one in memory.
func storedVersions(versions map[string]string) map[string]any {
	out := make(map[string]any, len(versions))
	for name, version := range versions {
		out[name] = version
	}
	return out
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
	rec := evalRecord(call, result.FinishedRun, StatusScored)
	rec.Scores = scores
	rec.Metadata["versions"] = storedVersions(result.Versions)
	rec.Metadata["pass_score"] = result.PassScore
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
