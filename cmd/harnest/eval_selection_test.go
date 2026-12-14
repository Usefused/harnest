// Verify invocation-only evaluation restrictions at the native CLI boundary.
package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
)

// evaluationTestBundle supplies separate online and offline export permissions.
func evaluationTestBundle() engine.Bundle {
	var bundle engine.Bundle
	bundle.Config.Spec.Evaluation = &engine.AgentEvaluation{
		Judges: map[string]engine.EvaluationJudge{
			"steps": {Default: "rules", Implementations: map[string]engine.EvaluationFactory{"rules": {}, "strict": {}}},
		},
		Runners:   []engine.EvaluationRunner{{Name: "regression"}},
		Exporters: []engine.EvaluationExporter{{Name: "quality", Sources: []string{"offline"}}},
	}
	return bundle
}

// TestEvaluationEnvironment verifies flags are scoped to children, including compiler and reload.
func TestEvaluationEnvironment(t *testing.T) {
	t.Setenv(evalSelectionEnv, "stale")
	bundle := evaluationTestBundle()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.Flags().Bool("evals", true, "")
	var flags evaluationFlags
	flags.bind(cmd, true)
	if err := cmd.ParseFlags([]string{"--eval-judge", "steps=strict", "--eval-runner", "regression", "--eval-exporter", "quality"}); err != nil {
		t.Fatal(err)
	}
	if err := flags.apply(cmd, bundle.Config.Spec.Evaluation, "offline"); err != nil {
		t.Fatal(err)
	}
	want := evalSelectionEnv + `={"judges":{"steps":"strict"},"runners":["regression"],"exporters":["quality"]}`
	env := evaluationEnvironment(cmd, bundle)
	if !slices.Contains(env, want) || slices.Contains(env, evalSelectionEnv+"=stale") {
		t.Fatal("selection was lost or shadowed")
	}
	if selectedEvaluation(cmd).validate(bundle.Config.Spec.Evaluation, "online") == nil {
		t.Fatal("offline-only exporter accepted for online delivery")
	}
	for _, item := range evaluationEnvironment(&cobra.Command{}, bundle) {
		if strings.HasPrefix(item, evalSelectionEnv+"=") {
			t.Fatal("selection leaked into a separate command")
		}
	}
}

// TestEvaluationFlagErrors rejects ambiguous and undeclared choices before Python starts.
func TestEvaluationFlagErrors(t *testing.T) {
	config := evaluationTestBundle().Config.Spec.Evaluation
	for _, flags := range []evaluationFlags{
		{judges: []string{"steps"}}, {judges: []string{"steps=rules", "steps=strict"}},
		{judges: []string{"steps=private:factory"}}, {runners: []string{"other"}},
		{exporters: []string{"quality", "quality"}}, {exporters: []string{"quality"}, noExport: true},
	} {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.Flags().Bool("evals", true, "")
		if err := flags.apply(cmd, config, "offline"); err == nil {
			t.Fatal("invalid evaluation selection was accepted")
		}
	}
	app := &application{}
	if app.newServeCommand().Flags().Lookup("eval-runner") != nil || app.newTestCommand().Flags().Lookup("eval-runner") == nil {
		t.Fatal("only test supports runner selection")
	}
}
