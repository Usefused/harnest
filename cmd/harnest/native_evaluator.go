// Checks CLI evaluator selections and reports failed offline checks.
package main

import (
	"fmt"
	"io"
	"slices"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime/evals"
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
