// Runs native Go bundle unit tests, in-process smoke probes, and evalset executions for `harnest test`.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/llm"
)

type nativeTestOptions struct {
	includeSmoke   bool
	includeEvals   bool
	noOutput       bool
	evalTrajectory string
	evalOutput     string
	packs          []string
	evaluation     evaluationSelection
}

// runNativeTests compiles a native Go bundle into a temp directory and runs unit, smoke, and eval lanes.
func (a *application) runNativeTests(command *cobra.Command, bundle engine.Bundle, opts nativeTestOptions) error {
	artifact, cleanup, err := compiledArtifactDirectory("", bundle.Config.Metadata.Name, "harnest-native-test-")
	if err != nil {
		return err
	}
	defer cleanup()

	doc, err := a.compileNativeBundleDirectoryWithPacks(command, bundle, artifact, "", opts.packs)
	if err != nil {
		return err
	}
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	if err := a.runTestFolderLane(command, bundle.Directory, "unit", nil, opts.noOutput); err != nil {
		return err
	}
	if opts.includeSmoke {
		if err := a.runNativeSmokeLane(command, bundle, doc, artifact, opts.noOutput); err != nil {
			return err
		}
	}
	if opts.includeEvals {
		return a.runNativeEvalLane(command, bundle, doc, artifact, opts)
	}
	return nil
}

// runTestFolderLane executes Go, Node, and Python test files found under tests/<lane>/.
func (a *application) runTestFolderLane(
	command *cobra.Command,
	bundleDir, lane string,
	extraEnv []string,
	noOutput bool,
) error {
	dir := filepath.Join(bundleDir, "tests", lane)
	if !isDirectory(dir) {
		return nil
	}
	out, errOut := testLaneWriters(command, noOutput)
	if err := runGoTestsInDir(command.Context(), bundleDir, dir, extraEnv, out, errOut); err != nil {
		return fmt.Errorf("%s Go tests failed: %w", lane, err)
	}
	if err := runNodeTestsInDir(command.Context(), bundleDir, dir, extraEnv, out, errOut); err != nil {
		return fmt.Errorf("%s Node tests failed: %w", lane, err)
	}
	if err := runPythonTestsInDir(command.Context(), bundleDir, dir, extraEnv, out, errOut); err != nil {
		return fmt.Errorf("%s Python tests failed: %w", lane, err)
	}
	return nil
}

// testLaneWriters suppresses test stdout/stderr when --no-output is requested.
func testLaneWriters(command *cobra.Command, noOutput bool) (io.Writer, io.Writer) {
	if noOutput {
		return io.Discard, io.Discard
	}
	return command.OutOrStdout(), command.ErrOrStderr()
}

// isDirectory reports whether path exists and is a directory.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// hasMatchingFiles reports whether dir contains any file passing match.
func hasMatchingFiles(dir string, match func(name string) bool) bool {
	found := false
	_ = filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if match(entry.Name()) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// runGoTestsInDir invokes `go test` when any *_test.go file exists under dir.
func runGoTestsInDir(ctx context.Context, bundleDir, dir string, extraEnv []string, out, errOut io.Writer) error {
	if !hasMatchingFiles(dir, func(name string) bool { return strings.HasSuffix(name, "_test.go") }) {
		return nil
	}
	rel, err := filepath.Rel(bundleDir, dir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "test", "./"+filepath.ToSlash(rel)+"/...")
	cmd.Dir = bundleDir
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdout = out
	cmd.Stderr = errOut
	return cmd.Run()
}

// runNodeTestsInDir invokes `node --test` when any *.test.{js,mjs,ts} file exists under dir.
func runNodeTestsInDir(ctx context.Context, bundleDir, dir string, extraEnv []string, out, errOut io.Writer) error {
	files := collectMatchingFiles(dir, isNodeTestFile)
	if len(files) == 0 {
		return nil
	}
	args := append([]string{"--test"}, files...)
	cmd := exec.CommandContext(ctx, "node", args...)
	cmd.Dir = bundleDir
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdout = out
	cmd.Stderr = errOut
	return cmd.Run()
}

// isNodeTestFile identifies JavaScript and TypeScript test modules executed by Node's test runner.
func isNodeTestFile(name string) bool {
	return strings.HasSuffix(name, ".test.js") ||
		strings.HasSuffix(name, ".test.mjs") ||
		strings.HasSuffix(name, ".test.ts")
}

// runPythonTestsInDir invokes unittest discovery when any test_*.py file exists under dir.
func runPythonTestsInDir(ctx context.Context, bundleDir, dir string, extraEnv []string, out, errOut io.Writer) error {
	if !hasMatchingFiles(dir, func(name string) bool { return strings.HasPrefix(name, "test_") && strings.HasSuffix(name, ".py") }) {
		return nil
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		python, err = exec.LookPath("python")
		if err != nil {
			return fmt.Errorf("Python interpreter not found on PATH for Python unit tests")
		}
	}
	cmd := exec.CommandContext(ctx, python, "-m", "unittest", "discover", "-s", dir, "-p", "test_*.py")
	cmd.Dir = bundleDir
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdout = out
	cmd.Stderr = errOut
	return cmd.Run()
}

// collectMatchingFiles gathers sorted regular file paths matching pred inside dir.
func collectMatchingFiles(dir string, pred func(name string) bool) []string {
	var files []string
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if pred(entry.Name()) {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

// runNativeSmokeLane boots an ephemeral loopback goruntime server, verifies /healthz and /agent, and runs tests/smoke.
func (a *application) runNativeSmokeLane(
	command *cobra.Command,
	bundle engine.Bundle,
	doc *agentir.Document,
	artifact string,
	noOutput bool,
) error {
	rt, err := buildNativeRuntimeWithGoApp(command.Context(), doc, artifact, goruntime.BuildOptions{})
	if err != nil {
		return fmt.Errorf("build native runtime for smoke test: %w", err)
	}
	defer rt.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	srv := &http.Server{Handler: rt.Handler, ReadHeaderTimeout: nativeHTTPReadHeaderTimeout}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	baseURL := "http://" + ln.Addr().String()
	if err := probeSmokeEndpoints(command.Context(), baseURL); err != nil {
		return err
	}
	if !noOutput {
		fmt.Fprintf(command.OutOrStdout(), "Smoke check passed: %s (/healthz, /agent)\n", baseURL)
	}
	extraEnv := []string{"HARNEST_TEST_BASE_URL=" + baseURL}
	return a.runTestFolderLane(command, bundle.Directory, "smoke", extraEnv, noOutput)
}

// probeSmokeEndpoints checks that /healthz and /agent respond with HTTP 200 on the ephemeral native server.
func probeSmokeEndpoints(ctx context.Context, baseURL string) error {
	client := &http.Client{Timeout: 5 * time.Second}
	for _, path := range []string{"/healthz", "/agent"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("smoke probe %s failed: %w", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("smoke probe %s returned HTTP %d", path, resp.StatusCode)
		}
	}
	return nil
}

// runNativeEvalLane executes tests/evals/*.evalset.json through evals.Runner, configured judges, runners, and exporters.
func (a *application) runNativeEvalLane(
	command *cobra.Command,
	bundle engine.Bundle,
	doc *agentir.Document,
	artifact string,
	opts nativeTestOptions,
) error {
	evalDir := filepath.Join(bundle.Directory, "tests", "evals")
	files := collectMatchingFiles(evalDir, func(name string) bool { return strings.HasSuffix(name, ".evalset.json") })
	registry := evals.NewMetricRegistry()
	selectedJudges := registerSelectedEvalJudges(registry, doc, bundle.Config.Spec.Evaluation, opts.evaluation.Judges)
	runner := &evals.Runner{
		Framework:  nativeFrameworkName,
		AppName:    doc.Metadata.Name,
		Trajectory: opts.evalTrajectory,
		Registry:   registry,
	}
	activeRunners := selectActiveEvalRunners(bundle.Config.Spec.Evaluation, opts.evaluation.Runners)
	setResults, entries, runErr := a.executeNativeEvalRunners(command.Context(), doc, artifact, runner, files, activeRunners, selectedJudges, opts.evalOutput)
	result := runner.BuildRunResult(setResults, runErr)
	summary := evals.BuildRunnerSummary(entries)
	return finalizeNativeEvalResult(command, bundle, result, summary, selectedJudges, opts)
}

// executeNativeEvalRunners dispatches built-in evalset runs and records outcomes for every selected runner.
func (a *application) executeNativeEvalRunners(
	ctx context.Context,
	doc *agentir.Document,
	artifact string,
	runner *evals.Runner,
	files []string,
	activeRunners []engine.EvaluationRunner,
	judgeNames []string,
	evalOutput string,
) ([]evals.EvalSetResult, []evals.RunnerOutcomeEntry, error) {
	if !hasBuiltinEvalRunner(activeRunners) || len(files) == 0 {
		return nil, buildEvalRunnerEntries(activeRunners, evals.MetricNotEvaluated, evalOutput, nil), nil
	}
	rt, err := buildNativeRuntimeWithGoApp(ctx, doc, artifact, goruntime.BuildOptions{})
	if err != nil {
		return nil, buildEvalRunnerEntries(activeRunners, "error", evalOutput, err), fmt.Errorf("build native runtime for evals: %w", err)
	}
	defer rt.Close()
	runner.Executor = makeNativeEvalExecutor(rt)
	setResults, runErr := runNativeEvalSetFilesWithJudges(ctx, runner, files, judgeNames)
	status := deriveNativeEvalOutcomeStatus(runner.BuildRunResult(setResults, runErr))
	return setResults, buildEvalRunnerEntries(activeRunners, status, evalOutput, runErr), runErr
}

// hasBuiltinEvalRunner reports whether any selected runner maps to the in-process native Go evalset runner.
func hasBuiltinEvalRunner(runners []engine.EvaluationRunner) bool {
	for _, r := range runners {
		if isBuiltinEvalRunnerName(r.Name) {
			return true
		}
	}
	return false
}

// isBuiltinEvalRunnerName matches Harnest's default built-in evalset runner aliases.
func isBuiltinEvalRunnerName(name string) bool {
	return name == engine.BuiltinEvaluationRunner || name == nativeFrameworkName || name == "native"
}

// deriveNativeEvalOutcomeStatus maps an EvalRunResult envelope to a runner summary status string.
func deriveNativeEvalOutcomeStatus(result evals.EvalRunResult) string {
	if result.Status == "" {
		return evals.MetricNotEvaluated
	}
	return result.Status
}

// buildEvalRunnerEntries builds RunnerOutcomeEntry records for both built-in and external runners.
func buildEvalRunnerEntries(runners []engine.EvaluationRunner, builtinStatus, evalOutput string, runErr error) []evals.RunnerOutcomeEntry {
	entries := make([]evals.RunnerOutcomeEntry, 0, len(runners))
	for _, r := range runners {
		entries = append(entries, buildSingleRunnerEntry(r, builtinStatus, evalOutput, runErr))
	}
	return entries
}

// buildSingleRunnerEntry constructs one runner summary entry with artifacts and error/diagnostic details.
func buildSingleRunnerEntry(r engine.EvaluationRunner, builtinStatus, evalOutput string, runErr error) evals.RunnerOutcomeEntry {
	entry := evals.RunnerOutcomeEntry{Name: r.Name, Status: evals.MetricNotEvaluated, Artifacts: []string{}}
	// External runners without a native Go entrypoint report not_evaluated transparently.
	if !isBuiltinEvalRunnerName(r.Name) {
		entry.Message = fmt.Sprintf("custom eval runner %q requires an external runtime", r.Name)
		return entry
	}
	entry.Status = builtinStatus
	if strings.TrimSpace(evalOutput) != "" {
		entry.Artifacts = []string{evalOutput}
	}
	if runErr != nil {
		entry.Error = evals.RedactText(runErr.Error())
	}
	return entry
}

// selectActiveEvalRunners filters configured runners by --eval-runner selections when provided.
func selectActiveEvalRunners(cfg *engine.AgentEvaluation, selected []string) []engine.EvaluationRunner {
	effective := cfg.EffectiveRunners()
	if len(selected) == 0 {
		return effective
	}
	byName := make(map[string]engine.EvaluationRunner, len(effective))
	for _, r := range effective {
		byName[r.Name] = r
	}
	out := make([]engine.EvaluationRunner, 0, len(selected))
	for _, name := range selected {
		if r, ok := byName[name]; ok {
			out = append(out, r)
		}
	}
	return out
}

// nativeEvalJudge evaluates rubric and response criteria deterministically for native Go eval runs.
type nativeEvalJudge struct {
	name      string
	impl      string
	threshold float64
}

// Evaluate scores actual response text against expected text and returns a thresholded Judgment.
func (j nativeEvalJudge) Evaluate(_ context.Context, req evals.JudgeRequest) (evals.Judgment, error) {
	score := evals.ResponseMatchScore(req.Expected, req.Actual)
	return evals.Judgment{
		Score:     score,
		Passed:    score >= j.threshold,
		Rationale: fmt.Sprintf("judge %s=%s overlap=%.2f", j.name, j.impl, score),
		Details:   map[string]any{"judge": j.name, "implementation": j.impl},
	}, nil
}

// registerSelectedEvalJudges registers selected judges into registry, preferring LLM rubric judging when configured.
func registerSelectedEvalJudges(registry *evals.MetricRegistry, doc *agentir.Document, cfg *engine.AgentEvaluation, selected map[string]string) []string {
	if cfg == nil || len(selected) == 0 {
		return nil
	}
	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)
	var registered []string
	for _, name := range names {
		if registerOneEvalJudge(registry, doc, cfg, name, selected[name]) {
			registered = append(registered, name)
		}
	}
	return registered
}

// registerOneEvalJudge binds an LLM rubric judge when a judge model is configured, falling back to deterministic judging.
func registerOneEvalJudge(registry *evals.MetricRegistry, doc *agentir.Document, cfg *engine.AgentEvaluation, name, impl string) bool {
	judgeCfg, ok := cfg.Judges[name]
	if !ok {
		return false
	}
	factory, ok := judgeCfg.Implementations[impl]
	if !ok {
		return false
	}
	if client, modelCfg, ok := resolveEvalJudgeLLM(doc, factory); ok {
		return registry.Register(name, evals.NewLLMRubricJudge(client, modelCfg)) == nil
	}
	thr := resolveEvalJudgeThreshold(factory)
	err := registry.RegisterJudge(name, nativeEvalJudge{name: name, impl: impl, threshold: thr}, thr)
	return err == nil
}

// resolveEvalJudgeLLM builds an llm.Client and ModelConfig when judge options or HARNEST_EVAL_JUDGE_MODEL select a configured model.
func resolveEvalJudgeLLM(doc *agentir.Document, factory engine.EvaluationFactory) (llm.Client, llm.ModelConfig, bool) {
	modelRef := firstOptionString(factory.Options, "model", "judge_model", "judgeModel")
	if modelRef == "" {
		modelRef = strings.TrimSpace(os.Getenv("HARNEST_EVAL_JUDGE_MODEL"))
	}
	if modelRef == "" {
		return nil, llm.ModelConfig{}, false
	}
	cfg, ok := lookupEvalJudgeModelConfig(doc, modelRef)
	if !ok || !hasJudgeModelCredentials(cfg) {
		return nil, llm.ModelConfig{}, false
	}
	var client llm.Client = llm.NewHTTPClient(&http.Client{Timeout: 60 * time.Second})
	if fn, found := llm.ResolveModelProvider(cfg.Provider); found {
		if custom, err := fn(cfg, &http.Client{Timeout: 60 * time.Second}); err == nil && custom != nil {
			client = custom
		}
	}
	return client, cfg, true
}

// lookupEvalJudgeModelConfig resolves modelRef against IR models or parses a "provider:model" string.
func lookupEvalJudgeModelConfig(doc *agentir.Document, modelRef string) (llm.ModelConfig, bool) {
	if doc != nil && doc.Models != nil {
		if spec, ok := doc.Models[modelRef]; ok {
			return llm.ResolveModelConfig(spec), true
		}
	}
	provider, model, ok := strings.Cut(modelRef, ":")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" {
		return llm.ModelConfig{}, false
	}
	return llm.ModelConfig{Provider: strings.TrimSpace(provider), Model: strings.TrimSpace(model)}, true
}

// hasJudgeModelCredentials reports whether cfg has an API key env/value or explicit baseURL suitable for live judging.
func hasJudgeModelCredentials(cfg llm.ModelConfig) bool {
	if strings.TrimSpace(cfg.BaseURL) != "" || strings.TrimSpace(cfg.APIKey) != "" {
		return true
	}
	return false
}

// resolveEvalJudgeThreshold extracts an optional float threshold from judge options, defaulting to 0.8.
func resolveEvalJudgeThreshold(factory engine.EvaluationFactory) float64 {
	if factory.Options != nil {
		if thr, ok := parseConfigFloat64(factory.Options["threshold"]); ok && thr >= 0 && thr <= 1 {
			return thr
		}
	}
	return 0.8
}

// runNativeEvalSetFiles loads and scores every *.evalset.json file with its scoped test_config.json.
func runNativeEvalSetFiles(ctx context.Context, runner *evals.Runner, files []string) ([]evals.EvalSetResult, error) {
	return runNativeEvalSetFilesWithJudges(ctx, runner, files, nil)
}

// runNativeEvalSetFilesWithJudges runs every evalset file and appends selected judge names to CustomMetrics.
func runNativeEvalSetFilesWithJudges(ctx context.Context, runner *evals.Runner, files, judgeNames []string) ([]evals.EvalSetResult, error) {
	results := make([]evals.EvalSetResult, 0, len(files))
	for _, file := range files {
		set, err := evals.LoadEvalSetFile(file)
		if err != nil {
			return results, err
		}
		cfg, err := evals.LoadTestConfig(file)
		if err != nil {
			return results, err
		}
		cfg.CustomMetrics = mergeUniqueMetricNames(cfg.CustomMetrics, judgeNames)
		setResult, err := runner.RunEvalSet(ctx, set, cfg, file)
		if err != nil {
			return results, err
		}
		results = append(results, setResult)
	}
	return results, nil
}

// mergeUniqueMetricNames appends extra metric names not already present in base.
func mergeUniqueMetricNames(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := append([]string(nil), base...)
	for _, name := range extra {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// makeNativeEvalExecutor adapts rt.Entrypoint into an evals.TurnExecutor capturing tool calls and outputs.
func makeNativeEvalExecutor(rt *goruntime.WiredRuntime) evals.TurnExecutor {
	return func(ctx context.Context, req evals.TurnRequest) (evals.Invocation, error) {
		var toolUses []evals.ToolUse
		var toolResponses []evals.ToolResponse
		emit := func(ev contract.StreamEvent) {
			collectEvalStreamEvent(ev, &toolUses, &toolResponses)
		}
		state := map[string]any{}
		if req.SessionInput != nil && len(req.SessionInput.State) > 0 {
			for k, v := range req.SessionInput.State {
				state[k] = v
			}
		}
		res, err := rt.Entrypoint.Run(ctx, contract.RunRequest{
			RunID:     fmt.Sprintf("eval_%d_%d", time.Now().UnixNano(), req.TurnIndex),
			SessionID: req.SessionID,
			Input:     req.Invocation.UserContent.PlainText(),
			State:     state,
		}, emit)
		if err != nil {
			return evals.Invocation{}, err
		}
		if res.Status == contract.StatusFailed {
			return evals.Invocation{}, fmt.Errorf("eval turn failed: %s", res.ErrorMessage)
		}
		return buildActualEvalInvocation(req.Invocation, res.Text, toolUses, toolResponses), nil
	}
}

// collectEvalStreamEvent records loop tool.call and tool.result events for trajectory scoring.
func collectEvalStreamEvent(ev contract.StreamEvent, uses *[]evals.ToolUse, responses *[]evals.ToolResponse) {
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

// finalizeNativeEvalResult writes EvalRunResult/runner summary JSON, delivers exports, and maps status to exit errors.
func finalizeNativeEvalResult(
	command *cobra.Command,
	bundle engine.Bundle,
	result evals.EvalRunResult,
	summary evals.EvalRunnerSummary,
	judgeNames []string,
	opts nativeTestOptions,
) error {
	if err := writeEvalJSONFile(opts.evalOutput, result); err != nil {
		return err
	}
	if shouldWriteRunnerSummary(bundle.Config.Spec.Evaluation, opts) {
		if err := writeEvalJSONFile(opts.evalOutput+".runners.json", summary); err != nil {
			return err
		}
	}
	exported, exportErr := exportNativeEvalResult(command.Context(), bundle, result, summary, opts)
	writeNativeEvalSummary(command.OutOrStdout(), result, summary, judgeNames, exported, opts)
	return resolveNativeEvalExitError(result, exportErr)
}

// shouldWriteRunnerSummary reports whether a sibling EvalRunnerSummary JSON file should accompany evalOutput.
func shouldWriteRunnerSummary(cfg *engine.AgentEvaluation, opts nativeTestOptions) bool {
	if strings.TrimSpace(opts.evalOutput) == "" {
		return false
	}
	return len(opts.evaluation.Runners) > 0 || (cfg != nil && len(cfg.Runners) > 0)
}

// writeEvalJSONFile serializes payload as indented JSON to path when path is non-empty.
func writeEvalJSONFile(path string, payload any) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// resolveNativeEvalExitError prioritizes runtime errors, then export delivery failures, then failed cases.
func resolveNativeEvalExitError(result evals.EvalRunResult, exportErr error) error {
	if result.Status == "error" && result.Error != nil {
		return fmt.Errorf("native eval error: %s", result.Error.Message)
	}
	if exportErr != nil {
		return fmt.Errorf("native eval export failed: %w", exportErr)
	}
	if result.Summary.FailedCases > 0 {
		return fmt.Errorf("%d native eval case(s) failed", result.Summary.FailedCases)
	}
	return nil
}

// nativeEvaluationExporter delivers eval ExportEvents to a configured HTTP endpoint or JSONL file path.
type nativeEvaluationExporter struct {
	name      string
	bundleDir string
	options   map[string]any
	client    *http.Client
}

// Export sends ev via HTTP POST when url/endpoint is configured, or appends JSONL locally otherwise.
func (e nativeEvaluationExporter) Export(ctx context.Context, ev evals.ExportEvent) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if endpoint := firstOptionString(e.options, "url", "endpoint"); endpoint != "" {
		return e.postExportEvent(ctx, endpoint, raw)
	}
	dest := firstOptionString(e.options, "path", "output")
	if dest == "" {
		dest = filepath.Join(e.bundleDir, ".harnest", "eval-exports", e.name+".jsonl")
	}
	return appendJSONLExport(dest, raw)
}

// postExportEvent POSTs an ExportEvent JSON payload and marks 429/5xx/network errors as ErrTransientExport.
func (e nativeEvaluationExporter) postExportEvent(ctx context.Context, endpoint string, raw []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := e.client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", evals.ErrTransientExport, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%w: exporter %s returned HTTP %d", evals.ErrTransientExport, e.name, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("exporter %s returned HTTP %d", e.name, resp.StatusCode)
	}
	return nil
}

// appendJSONLExport creates parent directories and appends one JSON line to dest.
func appendJSONLExport(dest string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(raw, '\n'))
	return err
}

// firstOptionString returns the first non-empty trimmed string value found among keys in opts.
func firstOptionString(opts map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := opts[k].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// exportNativeEvalResult delivers EvalRunResult via evals.DeliverExport for every active offline exporter.
func exportNativeEvalResult(
	ctx context.Context,
	bundle engine.Bundle,
	result evals.EvalRunResult,
	summary evals.EvalRunnerSummary,
	opts nativeTestOptions,
) ([]string, error) {
	// Skip all exporter delivery when --no-eval-export is active.
	if opts.evaluation.NoExport {
		return nil, nil
	}
	exporters := selectOfflineExporters(bundle.Config.Spec.Evaluation, opts.evaluation.Exporters)
	if len(exporters) == 0 {
		return nil, nil
	}
	ev := evals.ExportEvent{
		EventID: fmt.Sprintf("eval_%s_%d", bundle.Config.Metadata.Name, time.Now().UnixNano()),
		Kind:    evals.KindEvalRunResult,
		Payload: map[string]any{
			"result":        result,
			"runnerSummary": summary,
		},
		OccurredAt: time.Now().UTC(),
	}
	var delivered []string
	for _, cfg := range exporters {
		exp := nativeEvaluationExporter{name: cfg.Name, bundleDir: bundle.Directory, options: cfg.Options}
		if err := evals.DeliverExport(ctx, exp, ev, 2, 10*time.Millisecond); err != nil {
			return delivered, fmt.Errorf("exporter %s: %w", cfg.Name, err)
		}
		delivered = append(delivered, cfg.Name)
	}
	return delivered, nil
}

// selectOfflineExporters returns exporters supporting "offline" restricted to selected names when provided.
func selectOfflineExporters(cfg *engine.AgentEvaluation, selected []string) []engine.EvaluationExporter {
	if cfg == nil || len(cfg.Exporters) == 0 {
		return nil
	}
	var out []engine.EvaluationExporter
	for _, exp := range cfg.Exporters {
		// Honor explicit --eval-exporter filters and always require offline source eligibility.
		if !slices.Contains(exp.Sources, "offline") {
			continue
		}
		if len(selected) > 0 && !slices.Contains(selected, exp.Name) {
			continue
		}
		out = append(out, exp)
	}
	return out
}

// writeNativeEvalSummary prints concise pass/fail counts plus actually executed runners, judges, and exporters.
func writeNativeEvalSummary(
	out io.Writer,
	result evals.EvalRunResult,
	summary evals.EvalRunnerSummary,
	judgeNames, exported []string,
	opts nativeTestOptions,
) {
	if opts.noOutput {
		return
	}
	fmt.Fprintf(
		out,
		"Native evals (%s): %d passed, %d failed, %d not evaluated (total %d)\n",
		result.Trajectory,
		result.Summary.PassedCases,
		result.Summary.FailedCases,
		result.Summary.NotEvaluatedCases,
		result.Summary.CaseCount,
	)
	if opts.evaluation.NoExport {
		fmt.Fprintln(out, "Eval export disabled (--no-eval-export).")
	} else if len(exported) > 0 {
		fmt.Fprintf(out, "Exported eval results to: %s\n", strings.Join(exported, ", "))
	}
	if len(summary.Runners) > 0 {
		fmt.Fprintf(out, "Executed eval runners: %s (status=%s)\n", formatRunnerNames(summary.Runners), summary.Status)
	}
	if len(judgeNames) > 0 {
		fmt.Fprintf(out, "Executed eval judges: %s\n", strings.Join(judgeNames, ", "))
	}
}

// formatRunnerNames joins runner outcome names and statuses into a compact summary string.
func formatRunnerNames(entries []evals.RunnerOutcomeEntry) string {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.Name+"("+e.Status+")")
	}
	return strings.Join(parts, ", ")
}
