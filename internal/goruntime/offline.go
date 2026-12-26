// Shares offline evaluation execution, tool trajectories and lifecycle judging across the CLI and embedded hosts.
package goruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/loop"
)

// Evaluation accepts the same EvalSet and test configuration JSON as the CLI.
type Evaluation struct {
	Set    json.RawMessage  `json:"set"`
	Config evals.TestConfig `json:"config,omitempty"`
	UserID string           `json:"user_id,omitempty"`
}

// BindEvalRunner attaches a fresh CLI test runtime to its configured judges.
func (rt *WiredRuntime) BindEvalRunner(r *evals.Runner) {
	rt.bindEvaluation(r, "")
}

// bindEvaluation keeps the host identity and session prefix consistent across execution and judging.
func (rt *WiredRuntime) bindEvaluation(r *evals.Runner, userID string) {
	r.Executor = evalExecutor(rt, userID)
	r.Evaluator = projectEvaluator(rt.Evaluator(), r.AppName, r.SessionPrefix, userID)
}

// Evaluate replays one set in isolated sessions and returns a JSON-ready report, including failures.
func (rt *WiredRuntime) Evaluate(ctx context.Context, req Evaluation) (evals.EvalRunResult, error) {
	set, err := evals.ParseEvalSet(req.Set)
	// Reject missing sets before an empty run can look like a successful evaluation.
	if err != nil {
		return evals.EvalRunResult{}, err
	}
	mode := req.Config.Trajectory
	// An accidental misspelling of strict must not silently relax evaluation.
	if mode != "" && mode != evals.TrajectoryStrict && mode != evals.TrajectoryBusiness {
		return evals.EvalRunResult{}, fmt.Errorf("trajectory must be business or strict")
	}
	for i := range set.EvalCases {
		tc := &set.EvalCases[i]
		// An eval set must never select another live user's identity.
		if tc.SessionInput == nil {
			tc.SessionInput = &evals.SessionInput{}
		}
		tc.SessionInput.UserID = req.UserID
	}
	runner := &evals.Runner{AppName: rt.Document.Metadata.Name, Trajectory: mode, SessionPrefix: rand.Text() + "_"}
	rt.bindEvaluation(runner, req.UserID)
	result, err := runner.RunEvalSet(ctx, set, req.Config, "")
	// Keep runtime errors in the same redacted report envelope as the CLI.
	if err != nil {
		return runner.BuildRunResult(nil, err), nil
	}
	return runner.BuildRunResult([]evals.EvalSetResult{result}, nil), nil
}

// evalExecutor adapts rt.Entrypoint into an evals.TurnExecutor capturing tool calls and outputs.
func evalExecutor(rt *WiredRuntime, userID string) evals.TurnExecutor {
	return func(ctx context.Context, req evals.TurnRequest) (evals.Invocation, error) {
		var mu sync.Mutex
		var toolUses []evals.ToolUse
		var toolResponses []evals.ToolResponse
		// Concurrent tool results must not race while appending to a trajectory.
		emit := func(ev contract.StreamEvent) {
			mu.Lock()
			defer mu.Unlock()
			collectEvalStreamEvent(ev, &toolUses, &toolResponses)
		}
		state := map[string]any{}
		// Copy state before the loop takes ownership of it.
		if req.SessionInput != nil && len(req.SessionInput.State) > 0 {
			for k, v := range req.SessionInput.State {
				state[k] = v
			}
		}
		res, err := rt.Entrypoint.Run(loop.WithOfflineEvaluation(ctx), contract.RunRequest{
			Principal: contract.Principal{UserID: userID},
			RunID:     fmt.Sprintf("eval_%d_%d", time.Now().UnixNano(), req.TurnIndex),
			SessionID: req.SessionID,
			Input:     req.Invocation.UserContent.PlainText(),
			State:     state,
		}, emit)
		// Infrastructure failures cannot become low scores.
		if err != nil {
			return evals.Invocation{}, err
		}
		// Propagate a failed turn before evaluating the answer.
		if res.Status == contract.StatusFailed {
			return evals.Invocation{}, fmt.Errorf("eval turn failed: %s", res.ErrorMessage)
		}
		return buildActualEvalInvocation(req.Invocation, res.Text, toolUses, toolResponses), nil
	}
}

// collectEvalStreamEvent records loop tool.call and tool.result events for trajectory scoring.
func collectEvalStreamEvent(ev contract.StreamEvent, uses *[]evals.ToolUse, responses *[]evals.ToolResponse) {
	// Only model-visible tool events contribute to trajectory metrics.
	switch ev.Type {
	case "tool.call":
		callID, _ := ev.Data["call_id"].(string)
		name, _ := ev.Data["name"].(string)
		args, _ := ev.Data["input"].(map[string]any)
		*uses = append(*uses, evals.ToolUse{ID: callID, Name: name, Args: args})
	case "tool.result":
		callID, _ := ev.Data["call_id"].(string)
		name, _ := ev.Data["name"].(string)
		out := map[string]any{"output": ev.Data["output"]}
		// Error results are meaningful to strict trajectory checks.
		if isErr, ok := ev.Data["is_error"].(bool); ok && isErr {
			out["is_error"] = true
		}
		*responses = append(*responses, evals.ToolResponse{ID: callID, Name: name, Response: out})
	}
}

// buildActualEvalInvocation wraps model reply text and captured tool events into an evals.Invocation.
func buildActualEvalInvocation(expected evals.Invocation, text string, uses []evals.ToolUse, responses []evals.ToolResponse) evals.Invocation {
	actual := evals.Invocation{
		InvocationID: expected.InvocationID,
		UserContent:  expected.UserContent,
		FinalResponse: &evals.Content{
			Role:  "model",
			Parts: []evals.ContentPart{{Text: text}},
		},
	}
	// Attach intermediate tool trajectory data whenever tools were invoked during the turn.
	if len(uses) > 0 || len(responses) > 0 {
		actual.IntermediateData = &evals.IntermediateData{
			ToolUses:      uses,
			ToolResponses: responses,
		}
	}
	return actual
}

// projectEvaluator adds the project's scores to each test case, or nothing when evals_improvement is off or idle.
func projectEvaluator(evaluator *lifecycle.Evals, agent, prefix, userID string) evals.TurnEvaluator {
	// Built-in scores still work without a lifecycle judge.
	if evaluator == nil {
		return nil
	}
	return func(ctx context.Context, mc evals.MetricContext) ([]evals.MetricScore, error) {
		session := prefix + "eval_" + mc.EvalSetID + "_" + mc.EvalID
		call := lifecycle.Call{InvocationID: fmt.Sprintf("%s_%d", session, mc.TurnIndex), SessionID: session, Principal: contract.Principal{UserID: userID}}
		verdict, err := evaluator.Judge(ctx, call, caseToJudge(mc, call, agent))
		// Keep judge failures distinct from negative verdicts.
		if err != nil {
			return nil, err
		}
		return caseScores(verdict, evaluator.Versions(verdict.Scores), evaluator.PassScore()), nil
	}
}

// caseToJudge gives the evaluator the same data as a live run, plus the expected answer.
func caseToJudge(mc evals.MetricContext, call lifecycle.Call, agent string) lifecycle.RunToJudge {
	run := lifecycle.RunToJudge{
		FinishedRun: lifecycle.FinishedRun{RunID: call.InvocationID, SessionID: call.SessionID, Agent: agent},
		Source:      lifecycle.SourceTest,
		Request:     mc.Actual.UserContent.PlainText(),
		Answer:      responseText(mc.Actual),
		Expected:    responseText(mc.Expected),
	}
	run.Messages = lifecycle.Transcript(caseMessages(mc.Actual, run.Request, run.Answer))
	return run
}

// responseText returns the final text of a turn.
func responseText(turn evals.Invocation) string {
	// A trajectory-only case can omit its reference answer.
	if turn.FinalResponse == nil {
		return ""
	}
	return turn.FinalResponse.PlainText()
}

// caseMessages rebuilds the conversation of one turn in the form that sessions use.
func caseMessages(turn evals.Invocation, request, answer string) []contract.Message {
	messages := []contract.Message{textMessage("user", request)}
	// Preserve tool ordering and join replies by call ID.
	if turn.IntermediateData != nil {
		results := map[string]evals.ToolResponse{}
		for _, result := range turn.IntermediateData.ToolResponses {
			results[result.ID] = result
		}
		for _, use := range turn.IntermediateData.ToolUses {
			messages = append(messages, contract.Message{Role: "assistant", Content: []contract.ContentPart{{
				Type: "tool_call", Data: map[string]any{"id": use.ID, "name": use.Name, "arguments": use.Args},
			}}})
			output, _ := json.Marshal(results[use.ID].Response["output"])
			reply := textMessage("tool", string(output))
			reply.ToolCallID = use.ID
			messages = append(messages, reply)
		}
	}
	return append(messages, textMessage("assistant", answer))
}

// textMessage builds a message with one text part.
func textMessage(role, text string) contract.Message {
	return contract.Message{Role: role, Content: []contract.ContentPart{{Type: "text", Text: text}}}
}

// caseScores turns a verdict into metrics in a stable order.
func caseScores(verdict lifecycle.Judgement, versions map[string]string, passScore float64) []evals.MetricScore {
	names := make([]string, 0, len(verdict.Scores))
	for name := range verdict.Scores {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]evals.MetricScore, 0, len(names))
	for _, name := range names {
		score, threshold := verdict.Scores[name], passScore
		metric := evals.MetricScore{MetricName: name, EvalStatus: evals.MetricFailed, Score: &score, Threshold: &threshold, Details: map[string]any{"version": versions[name]}}
		// Match the live evaluator’s inclusive threshold.
		if score >= threshold {
			metric.EvalStatus = evals.MetricPassed
		}
		if reason := strings.TrimSpace(verdict.Reasons[name]); reason != "" {
			metric.Details["reason"] = evals.RedactText(reason)
		}
		out = append(out, metric)
	}
	return out
}
