// Proves that one evaluator, a project's own package or Harnest's, scores both live runs and `harnest test --evals`.
package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
)

// ownEvaluators calls a package of the project from Judge, in each language. The first file is the lifecycle file.
var ownEvaluators = map[string]map[string]string{
	"go": {
		"lifecycle/evals_improvement.go": `package lifecycle

import (
	"context"

	"github.com/usefused/harnest/sdk/go/harnest"

	"shop/company"
)

func init() {
	harnest.RegisterEvalsImprovement(harnest.EvalsImprovementConfig{
		Select:    harnest.SampleRuns(1.0),
		PassScore: 0.9,
		// Test cases must not use up the limit of live runs.
		DailyLimit: 1,
		Version:    "house-7",
		Judge: func(_ context.Context, run harnest.RunToJudge) (harnest.Judgement, error) {
			score, reason := company.Score(run.Source, run.Answer, run.Expected)
			return harnest.Judgement{Scores: map[string]float64{"house_style": score}, Reasons: map[string]string{"house_style": reason}}, nil
		},
	})
}
`,
		"company/company.go": `// Package company is this team's evaluation package.
package company

// Score compares test cases with their expected answer and only checks live answers for text.
func Score(source, answer, expected string) (float64, string) {
	if source == "test" && answer != expected {
		return 0.25, "company says no: " + answer
	}
	return 1, "company says yes"
}
`,
	},
	"python": {
		"lifecycle/evals_improvement.py": `from company_evals import score
from harnest.sdk import register_evals_improvement, sample_runs


def judge(run):
    value, reason = score(run["source"], run["answer"], run.get("expected"))
    return {"scores": {"house_style": value}, "reasons": {"house_style": reason}}


register_evals_improvement(select=sample_runs(1.0), pass_score=0.9, daily_limit=1, version="house-7", judge=judge)
`,
		"company_evals.py": `"""This team's evaluation package."""


def score(source, answer, expected):
    """Compare test cases with their expected answer and only check live answers for text."""
    if source == "test" and answer != expected:
        return 0.25, f"company says no: {answer}"
    return 1, "company says yes"
`,
	},
	"ts": {
		"lifecycle/evals_improvement.ts": `import { registerEvalsImprovement, sampleRuns } from "@harnest/sdk";
import { score } from "../company/evals.js";

registerEvalsImprovement({
  select: sampleRuns(1.0),
  passScore: 0.9,
  dailyLimit: 1,
  version: "house-7",
  judge: (_ctx, run) => {
    const [value, reason] = score(run.source, run.answer, run.expected);
    return { scores: { house_style: value }, reasons: { house_style: reason } };
  },
});
`,
		"company/evals.js": `// This team's evaluation package.
export function score(source, answer, expected) {
  if (source === "test" && answer !== expected) return [0.25, "company says no: " + answer];
  return [1, "company says yes"];
}
`,
	},
}

// TestOneEvaluatorE2E runs the same evaluator from the command and on live runs, in every language.
func TestOneEvaluatorE2E(t *testing.T) {
	harnest := buildHarnestForE2E(t)
	for _, language := range []string{"go", "python", "ts"} {
		t.Run("own package in "+language, func(t *testing.T) {
			models := newE2EModels(t)
			project := newE2EProject(t, harnest, language, nil)
			for path, source := range ownEvaluators[language] {
				writeE2EFile(t, filepath.Join(project.dir, filepath.FromSlash(path)), source, 0o644)
			}
			assertCaseScores(t, project, models.environment(false), "ANSWER", true, "house_style", "")
			assertCaseScores(t, project, models.environment(false), "SOMETHING ELSE", false, "house_style", "company says no: ANSWER")
			assertLiveScore(t, project, models, "house_style")
			assertDailyLimit(t, project, models)
		})
	}
	t.Run("Harnest's own", func(t *testing.T) {
		models := newE2EModels(t)
		project := newE2EProject(t, harnest, "go", nil)
		project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
		assertCaseScores(t, project, models.environment(true), "ANSWER", true, "resolved", "")
		if asked := models.lastRequest("decision"); !strings.Contains(asked, "expected_answer") {
			t.Fatalf("the evaluator did not see the expected answer: %s", asked)
		}
		assertLiveScore(t, project, models, "resolved")
	})
}

// customMetricJudges call the scorer that `harnest add eval house-style --metric custom` writes, as its next step says.
var customMetricJudges = map[string]string{
	"go": `package lifecycle

import (
	"context"

	"github.com/usefused/harnest/sdk/go/harnest"

	"shop/lib"
)

func init() {
	harnest.RegisterEvalsImprovement(harnest.EvalsImprovementConfig{
		Judge: func(_ context.Context, run harnest.RunToJudge) (harnest.Judgement, error) {
			return harnest.Judgement{Scores: map[string]float64{"house_style": lib.ScoreHouseStyle(run.Expected, run.Answer)}}, nil
		},
	})
}
`,
	"python": `from harnest.sdk import register_evals_improvement
from lib.house_style import score_house_style

register_evals_improvement(judge=lambda run: {"scores": {"house_style": score_house_style(run["expected"], run["answer"])}})
`,
	"ts": `import { registerEvalsImprovement } from "@harnest/sdk";
import { scoreHouseStyle } from "../lib/house_style";

registerEvalsImprovement({
  judge: (_ctx, run) => ({ scores: { house_style: scoreHouseStyle(run.expected, run.answer) } }),
});
`,
}

// TestAddedCustomMetricE2E runs a generated scorer through the command in the language of each project.
func TestAddedCustomMetricE2E(t *testing.T) {
	harnest := buildHarnestForE2E(t)
	for language, judge := range customMetricJudges {
		t.Run(language, func(t *testing.T) {
			models := newE2EModels(t)
			project := newE2EProject(t, harnest, language, map[string]string{"evals_improvement": judge})
			project.run(t, "add", "eval", "house-style", "--metric", "custom", "--project", project.dir)
			assertCaseScores(t, project, models.environment(false), "ANSWER", true, "house_style", "")
			assertCaseScores(t, project, models.environment(false), "SOMETHING ELSE", false, "house_style", "")
		})
	}
}

// assertCaseScores runs one test case and checks the evaluator's verdict and the command's exit code.
func assertCaseScores(t *testing.T, project e2eProject, env []string, expected string, pass bool, check, reason string) {
	t.Helper()
	suite := map[string]any{"eval_set_id": "greeting", "eval_cases": []any{map[string]any{"eval_id": "hello", "conversation": []any{map[string]any{
		"user_content":   map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hello"}}},
		"final_response": map[string]any{"role": "model", "parts": []any{map[string]any{"text": expected}}},
	}}}}}
	raw, _ := json.Marshal(suite)
	writeE2EFile(t, filepath.Join(project.dir, "tests", "evals", "greeting.evalset.json"), string(raw), 0o644)
	report := filepath.Join(t.TempDir(), "report.json")
	command := exec.Command(project.harnest, "test", ".", "--evals", "--eval-output", report)
	command.Dir, command.Env = project.dir, env
	out, err := command.CombinedOutput()
	if (err == nil) != pass {
		t.Fatalf("expected pass=%v, got %v:\n%s", pass, err, out)
	}
	if !strings.Contains(string(out), reason) {
		t.Fatalf("the output does not explain the score with %q:\n%s", reason, out)
	}
	var result evals.EvalRunResult
	if err := json.Unmarshal(mustReadTestFile(t, report), &result); err != nil {
		t.Fatal(err)
	}
	for _, metric := range result.EvalSetResults[0].EvalCaseResults[0].OverallEvalMetricResults {
		if metric.MetricName == check && (metric.EvalStatus == evals.MetricPassed) == pass {
			return
		}
	}
	t.Fatalf("no %s score in the report:\n%s\n%s", check, out, mustReadTestFile(t, report))
}

// assertLiveScore serves the project and waits for the score of a live answer. Only that one run may be stored.
func assertLiveScore(t *testing.T, project e2eProject, models *e2eModels, check string) {
	t.Helper()
	server := project.serve(t, models.environment(check == "resolved"))
	server.ask(t, "ada", "live", "hello")
	var records []contract.EvalCaptureRecord
	waitForE2E(t, "the live score", func() bool {
		store, err := evals.NewSQLiteStore(filepath.Join(project.dir, ".harnest", "evals.db"))
		if err != nil {
			return false
		}
		defer store.Close()
		records, _ = store.List(context.Background(), 10)
		return len(records) > 0
	}, server.output.String)
	raw, _ := json.Marshal(records)
	// The test cases of the command must not appear between the scores of real users.
	if len(records) != 1 || records[0].Scores[check] != 1.0 || strings.Contains(string(raw), "company says") {
		t.Fatalf("unexpected live scores: %s", raw)
	}
}

// assertDailyLimit asks once more after assertLiveScore used the only call of the day, on a server that was restarted.
func assertDailyLimit(t *testing.T, project e2eProject, models *e2eModels) {
	t.Helper()
	server := project.serve(t, models.environment(false))
	server.ask(t, "ada", "over", "hello again")
	var records []contract.EvalCaptureRecord
	waitForE2E(t, "the reason for the missing score", func() bool {
		store, err := evals.NewSQLiteStore(filepath.Join(project.dir, ".harnest", "evals.db"))
		if err != nil {
			return false
		}
		defer store.Close()
		records, _ = store.List(context.Background(), 10)
		return len(records) > 1
	}, server.output.String)
	over, scored := records[0], records[1]
	if over.Metadata["status"] != "budget" || len(over.Scores) != 0 {
		t.Fatalf("the limit did not hold: %+v", records)
	}
	versions, _ := scored.Metadata["versions"].(map[string]any)
	if scored.Metadata["status"] != "scored" || versions["house_style"] != "house-7" || scored.Metadata["pass_score"] != 0.9 {
		t.Fatalf("the score does not name its evaluator: %+v", scored)
	}
}

// TestEvaluationPackagesInConfigAreRefused keeps the command from reporting a result that no package produced.
func TestEvaluationPackagesInConfigAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		args   []string
		advice string
	}{
		"runner": {"    runners:\n      - name: company\n        entrypoint: company.suite:run\n", nil, "lifecycle/evals_improvement"},
		"judge": {"    judges:\n      quality:\n        default: company\n        implementations:\n          company:\n            entrypoint: company.judge:build\n",
			[]string{"--eval-judge", "quality=company"}, "lifecycle/evals_improvement"},
	} {
		t.Run(name, func(t *testing.T) {
			project := initProjectForTest(t, "agent", "--minimal")
			config := filepath.Join(project, "config.yaml")
			writeE2EFile(t, config, string(mustReadTestFile(t, config))+"  evaluation:\n"+tc.config, 0o644)
			_, _, err := executeForTest(t, defaultSystem(), append([]string{"test", project, "--evals"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), tc.advice) {
				t.Fatalf("expected advice on where to call the package, got %v", err)
			}
		})
	}
}

// TestExporterPackagesForLiveRunsAreReported covers a setting that would otherwise do nothing without a word.
func TestExporterPackagesForLiveRunsAreReported(t *testing.T) {
	project := initProjectForTest(t, "agent", "--minimal")
	config := filepath.Join(project, "config.yaml")
	writeE2EFile(t, config, string(mustReadTestFile(t, config))+"  evaluation:\n    exporters:\n      - name: company\n        entrypoint: company.export:send\n        sources: [online]\n", 0o644)
	_, stderr, err := executeForTest(t, defaultSystem(), "compile", project, "--output", filepath.Join(t.TempDir(), "out"))
	if err != nil || !strings.Contains(stderr, `exporter "company" is not used for live runs`) {
		t.Fatalf("expected a warning, got %q %v", stderr, err)
	}
}

// TestResultsWithoutADestinationGoToAFile keeps an exporter without options working, and says where the results are.
func TestResultsWithoutADestinationGoToAFile(t *testing.T) {
	cfg := &engine.AgentEvaluation{Exporters: []engine.EvaluationExporter{
		{Name: "file", Sources: []string{"offline"}, EvaluationFactory: engine.EvaluationFactory{Entrypoint: "company.export:send"}},
		{Name: "http", Sources: []string{"offline"}, EvaluationFactory: engine.EvaluationFactory{Entrypoint: "company.export:post", Options: map[string]any{"url": "https://scores"}}},
	}}
	project := t.TempDir()
	bundle := engine.Bundle{Directory: project, Config: engine.AgentConfig{Spec: engine.AgentConfigSpec{Evaluation: cfg}}}
	selection := evaluationSelection{Exporters: []string{"file"}}
	if _, err := exportNativeEvalResult(t.Context(), bundle, evals.EvalRunResult{}, evals.EvalRunnerSummary{}, nativeTestOptions{evaluation: selection}); err != nil {
		t.Fatal(err)
	}
	if raw := mustReadTestFile(t, filepath.Join(project, ".harnest", "eval-exports", "file.jsonl")); len(raw) == 0 {
		t.Fatal("no results were written")
	}
	var out strings.Builder
	warnExportFiles(&out, cfg, evaluationSelection{})
	if !strings.Contains(out.String(), "eval-exports/file.jsonl") || strings.Contains(out.String(), "http") {
		t.Fatalf("warnings: %s", out.String())
	}
}

// perlJudge is an evaluator in a language without a Harnest SDK. It speaks the unit protocol on stdin and stdout.
const perlJudge = `#!/usr/bin/env perl
use strict; use warnings; use JSON::PP;
$| = 1;
while (my $line = <STDIN>) {
  my $req = decode_json($line);
  my %out = (v => 1, id => $req->{id});
  if ($req->{op} =~ /^describe/) {
    $out{describe} = {units => [{name => "company_judge", kind => "hook", description => "Scores an answer.", input_schema => {type => "object"}}]};
  } else {
    my $run = $req->{input};
    my $wrong = $run->{source} eq "test" && $run->{answer} ne $run->{expected};
    $out{done} = {scores => {house_style => $wrong ? 0.25 : 1}, reasons => {house_style => "company says " . ($wrong ? "no: " : "yes: ") . $run->{answer}}};
  }
  print encode_json(\%out), "\n";
}
`

// TestEvaluatorInAnyLanguageE2E connects a program without an SDK to the generated Go file.
func TestEvaluatorInAnyLanguageE2E(t *testing.T) {
	requireTool(t, "perl")
	models := newE2EModels(t)
	project := newE2EProject(t, buildHarnestForE2E(t), "go", nil)
	project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
	project.replaceInLifecycle(t, "evals_improvement", "Judge:    harnest.JudgeRun,", `Units: map[string]string{"judge": "company_judge"},`)
	writeE2EFile(t, filepath.Join(project.dir, "company", "judge"), perlJudge, 0o755)
	config := filepath.Join(project.dir, "config.yaml")
	writeE2EFile(t, config, string(mustReadTestFile(t, config))+"  units:\n    perl:\n      artifact: company/judge\n      mode: serve\n", 0o644)
	assertCaseScores(t, project, models.environment(false), "ANSWER", true, "house_style", "")
	assertCaseScores(t, project, models.environment(false), "SOMETHING ELSE", false, "house_style", "company says no: ANSWER")
	assertLiveScore(t, project, models, "house_style")
}
