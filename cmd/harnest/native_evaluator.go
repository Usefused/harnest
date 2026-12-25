// Scores test cases with the project's own evaluator, the same one that scores live runs.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
)

// evaluatorAdvice says where a project's own evaluation package is called.
const evaluatorAdvice = "call your package from Judge in lifecycle/evals_improvement (Go, Python or TypeScript), " +
	"which scores live runs and `harnest test --evals`; add the file with `harnest add lifecycle evals_improvement`"

// checkEvaluationPackages refuses packages that config.yaml names, because Harnest cannot load them from there.
func checkEvaluationPackages(cfg *engine.AgentEvaluation, selection evaluationSelection) error {
	for _, runner := range selectActiveEvalRunners(cfg, selection.Runners) {
		if !isBuiltinEvalRunnerName(runner.Name) {
			return fmt.Errorf("evaluation runner %q names the package %s, which config.yaml cannot load: %s", runner.Name, runner.Entrypoint, evaluatorAdvice)
		}
	}
	for name, implementation := range selection.Judges {
		factory := cfg.Judges[name].Implementations[implementation]
		// Harnest's rubric judge only needs a model. Its entrypoint is a label.
		if firstOptionString(factory.Options, "model", "judge_model", "judgeModel") == "" {
			return fmt.Errorf("evaluation judge %s=%s names the package %s, which config.yaml cannot load: %s", name, implementation, factory.Entrypoint, evaluatorAdvice)
		}
	}
	return nil
}

// warnUnusedExporters says that scores of live runs go nowhere through packages that only config.yaml names.
func warnUnusedExporters(out io.Writer, cfg *engine.AgentEvaluation) {
	if cfg == nil {
		return
	}
	for _, exporter := range cfg.Exporters {
		if slices.Contains(exporter.Sources, "online") {
			fmt.Fprintf(out, "Warning: evaluation exporter %q is not used for live runs, because config.yaml cannot load the package %s. "+
				"Send scores from OnResult in lifecycle/evals_improvement instead.\n", exporter.Name, exporter.Entrypoint)
		}
	}
}

// warnExportFiles says where test results went when the author may expect a package to have received them.
func warnExportFiles(out io.Writer, cfg *engine.AgentEvaluation, selection evaluationSelection) {
	if selection.NoExport {
		return
	}
	for _, exporter := range selectOfflineExporters(cfg, selection.Exporters) {
		// With one of these options Harnest delivers the results itself, as asked.
		if firstOptionString(exporter.Options, "url", "endpoint", "path", "output") == "" {
			fmt.Fprintf(out, "Warning: config.yaml cannot load the package %s, so exporter %q wrote the results to .harnest/eval-exports/%s.jsonl. "+
				"Set options.url or options.path to choose where they go.\n", exporter.Entrypoint, exporter.Name, exporter.Name)
		}
	}
}

// projectEvaluator adds the project's scores to each test case, or nothing when evals_improvement is off or idle.
func projectEvaluator(evaluator *lifecycle.Evals, agent string) evals.TurnEvaluator {
	if evaluator == nil {
		return nil
	}
	return func(ctx context.Context, mc evals.MetricContext) ([]evals.MetricScore, error) {
		session := "eval_" + mc.EvalSetID + "_" + mc.EvalID
		call := lifecycle.Call{InvocationID: fmt.Sprintf("%s_%d", session, mc.TurnIndex), SessionID: session}
		verdict, err := evaluator.Judge(ctx, call, caseToJudge(mc, call, agent))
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
	if turn.FinalResponse == nil {
		return ""
	}
	return turn.FinalResponse.PlainText()
}

// caseMessages rebuilds the conversation of one turn in the form that sessions use.
func caseMessages(turn evals.Invocation, request, answer string) []contract.Message {
	messages := []contract.Message{textMessage("user", request)}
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

// writeFailedChecks says which checks failed and why, so nobody has to open the report for that.
func writeFailedChecks(out io.Writer, result evals.EvalRunResult) {
	for _, set := range result.EvalSetResults {
		for _, item := range set.EvalCaseResults {
			for _, turn := range item.EvalMetricResultPerInvocation {
				for _, metric := range turn.EvalMetricResults {
					if metric.EvalStatus != evals.MetricFailed || metric.Score == nil {
						continue
					}
					line := fmt.Sprintf("  FAILED %s/%s: %s scored %.2f", set.EvalSetID, item.EvalID, metric.MetricName, *metric.Score)
					if metric.Threshold != nil {
						line += fmt.Sprintf(", needs %.2f", *metric.Threshold)
					}
					if reason, _ := metric.Details["reason"].(string); reason != "" {
						line += " (" + reason + ")"
					}
					fmt.Fprintln(out, line)
				}
			}
		}
	}
}
