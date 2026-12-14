// Validates invocation-only evaluation choices and forwards them to compiler and runtime children.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
)

const evalSelectionEnv = "HARNEST_EVAL_SELECTION"

type evaluationFlags struct {
	judges, runners, exporters []string
	noExport                   bool
}

// bind registers the same selection options for standard and branded commands.
func (f *evaluationFlags) bind(command *cobra.Command, offline bool) {
	flags := command.Flags()
	flags.StringArrayVar(&f.judges, "eval-judge", nil, "select a configured judge NAME=IMPLEMENTATION (repeatable)")
	flags.StringArrayVar(&f.exporters, "eval-exporter", nil, "restrict result delivery to a configured exporter (repeatable)")
	flags.BoolVar(&f.noExport, "no-eval-export", false, "disable result delivery for this invocation")
	if offline {
		flags.StringArrayVar(&f.runners, "eval-runner", nil, "restrict --evals to a configured runner (repeatable)")
	}
}

type evaluationSelection struct {
	Judges    map[string]string `json:"judges,omitempty"`
	Runners   []string          `json:"runners,omitempty"`
	Exporters []string          `json:"exporters,omitempty"`
	NoExport  bool              `json:"no_export,omitempty"`
	payload   string
}

type evaluationKey struct{}

// loadServeBundle rechecks the command against every revision before a reload replaces the running app.
func loadServeBundle(command *cobra.Command, source string) (engine.Bundle, error) {
	bundle, err := loadAgentBundle(source)
	if err != nil {
		return engine.Bundle{}, err
	}
	return bundle, selectedEvaluation(command).validate(bundle.Config.Spec.Evaluation, "online")
}

// apply validates before dependency resolution. The command context carries
// only this invocation's choices across cache, reload and launcher boundaries.
func (f evaluationFlags) apply(command *cobra.Command, config *engine.AgentEvaluation, source string) error {
	if len(f.judges)+len(f.runners)+len(f.exporters) == 0 && !command.Flags().Changed("no-eval-export") {
		return nil
	}
	if source == "offline" {
		if enabled, _ := command.Flags().GetBool("evals"); !enabled {
			return fmt.Errorf("evaluation selections require --evals")
		}
	}
	if f.noExport && len(f.exporters) > 0 {
		return fmt.Errorf("--no-eval-export cannot be combined with --eval-exporter")
	}
	judges, err := judgeSelections(f.judges)
	if err != nil {
		return err
	}
	s := evaluationSelection{Judges: judges, Runners: f.runners, Exporters: f.exporters, NoExport: f.noExport}
	if err := s.validate(config, source); err != nil {
		return err
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return err
	}
	s.payload = string(payload)
	command.SetContext(context.WithValue(command.Context(), evaluationKey{}, s))
	return nil
}

// judgeSelections rejects ambiguous overrides before collapsing the pairs into a map.
func judgeSelections(pairs []string) (map[string]string, error) {
	judges := make(map[string]string)
	for _, pair := range pairs {
		name, impl, _ := strings.Cut(pair, "=")
		if name == "" || impl == "" || judges[name] != "" {
			return nil, fmt.Errorf("--eval-judge requires unique NAME=IMPLEMENTATION pairs")
		}
		judges[name] = impl
	}
	return judges, nil
}

// validate checks the declaration on each new generation without changing the lock's runner set.
func (s evaluationSelection) validate(config *engine.AgentEvaluation, source string) error {
	if config == nil {
		config = &engine.AgentEvaluation{}
	}
	for name, implementation := range s.Judges {
		if _, ok := config.Judges[name].Implementations[implementation]; !ok {
			return fmt.Errorf("--eval-judge requires a configured judge and implementation")
		}
	}
	runners := make(map[string]bool)
	for _, r := range config.EffectiveRunners() {
		runners[r.Name] = true
	}
	if err := validateSelections("runner", s.Runners, runners); err != nil {
		return err
	}
	exporters := make(map[string]bool)
	for _, e := range config.Exporters {
		exporters[e.Name] = slices.Contains(e.Sources, source)
	}
	return validateSelections("exporter", s.Exporters, exporters)
}

// validateSelections removes each selected name from a private eligibility set to reject duplicates.
func validateSelections(kind string, names []string, eligible map[string]bool) error {
	for _, name := range names {
		if !eligible[name] {
			return fmt.Errorf("--eval-%s requires unique configured names available for this source", kind)
		}
		delete(eligible, name)
	}
	return nil
}

// selectedEvaluation is empty for unmodified invocations and non-evaluation commands.
func selectedEvaluation(command *cobra.Command) evaluationSelection {
	if command.Context() == nil {
		return evaluationSelection{}
	}
	s, _ := command.Context().Value(evaluationKey{}).(evaluationSelection)
	return s
}

// evaluationEnvironment scopes the private handoff to the selected Python child.
func evaluationEnvironment(command *cobra.Command, bundle engine.Bundle) []string {
	// Ignore inherited selection state, including values left by a parent agent.
	env := slices.DeleteFunc(configuredEnvironment(bundle), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, evalSelectionEnv)
	})
	if value := selectedEvaluation(command).payload; value != "" {
		env = append(env, evalSelectionEnv+"="+value)
	}
	return env
}
