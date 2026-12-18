// Selects optional serving modules for a self-contained agent executable.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentpack"
)

const harnestPackagePrefix = "packages/harnest/"

// executableRuntimeCapabilities records optional runtime features discovered at compile time.
// Pointer fields distinguish explicit false from omitted keys in older build reports.
type executableRuntimeCapabilities struct {
	OnlineEvaluations *bool `json:"onlineEvaluations"`
	Durability        *bool `json:"durability"`
	CompiledUnits     *bool `json:"compiledUnits"`
	Feedback          *bool `json:"feedback"`
	Learning          *bool `json:"learning"`
	A2A               *bool `json:"a2a"`
	AGUI              *bool `json:"agui"`
	Live              *bool `json:"live"`
	Sandboxes         *bool `json:"sandboxes"`
	Skills            *bool `json:"skills"`
	MCP               *bool `json:"mcp"`
	Tasks             *bool `json:"tasks"`
	Playground        *bool `json:"playground"`
	FrameworkServer   *bool `json:"frameworkServer"`
	NeutralServer     *bool `json:"neutralServer"`
}

// isDisabled reports true only when a capability was explicitly emitted as false.
func isDisabled(flag *bool) bool {
	return flag != nil && !*flag
}

// isEnabled reports true only when a capability was explicitly emitted as true.
func isEnabled(flag *bool) bool {
	return flag != nil && *flag
}

// selectExecutableRuntime keeps attached runtimes and older compilers' inventories intact.
// The Python compiler discovers actual lifecycle registrations, server config, and optional features.
func selectExecutableRuntime(payload *agentpack.RuntimePayload, artifact, root string) (string, error) {
	// Attached runtimes are shared across executables and must never be pruned per agent.
	if !payload.Embedded {
		return root, nil
	}
	data, err := os.ReadFile(filepath.Join(artifact, buildReportFile))
	if err != nil {
		return "", err
	}
	var capabilities executableRuntimeCapabilities
	if err = json.Unmarshal(data, &capabilities); err != nil {
		return "", err
	}
	files, removed := pruneExecutableRuntimeFiles(payload.Files, capabilities)
	if removed == 0 {
		return root, nil
	}
	// Stage the new inventory beside the private compilation output, never in
	// the agent tree or in the verified cache shared by other executables.
	stage := filepath.Join(filepath.Dir(artifact), "embedded")
	if err = os.Mkdir(stage, 0700); err != nil {
		return "", err
	}
	return stage, sealExecutableRuntime(payload, root, stage, files, removed)
}

// pruneExecutableRuntimeFiles removes CLI-only modules and disabled optional subsystems.
func pruneExecutableRuntimeFiles(files []agentpack.File, caps executableRuntimeCapabilities) ([]agentpack.File, int64) {
	selected := make([]agentpack.File, 0, len(files))
	var removed int64
	for _, file := range files {
		if file.Path == buildReportFile {
			// The report is regenerated from the selected inventory below.
			continue
		}
		if shouldPruneExecutableFile(file.Path, caps) {
			removed += file.Size
			continue
		}
		selected = append(selected, file)
	}
	return selected, removed
}

// shouldPruneExecutableFile evaluates static dev/CLI rules and capability-gated subsystem rules.
func shouldPruneExecutableFile(path string, caps executableRuntimeCapabilities) bool {
	rel, ok := strings.CutPrefix(path, harnestPackagePrefix)
	if !ok {
		return false
	}
	return isAlwaysPrunedDevFile(rel) ||
		isPrunedServerFile(rel, caps) ||
		isPrunedEvalFile(rel, caps) ||
		isPrunedUnitsFile(rel, caps) ||
		isPrunedTransportFile(rel, caps) ||
		isPrunedOptionalFeatureFile(rel, caps)
}

// isAlwaysPrunedDevFile matches CLI, test-harness, and Studio authoring files unused in runtime executables.
func isAlwaysPrunedDevFile(rel string) bool {
	if strings.HasPrefix(rel, "_studio/") {
		return true
	}
	if !strings.HasSuffix(rel, ".py") {
		return false
	}
	return strings.HasPrefix(rel, "upgrade") ||
		strings.HasPrefix(rel, "testing") ||
		strings.HasPrefix(rel, "studio_")
}

// isPrunedServerFile enforces bidirectional pruning between Harnest's neutral server and framework-native servers.
func isPrunedServerFile(rel string, caps executableRuntimeCapabilities) bool {
	// Default neutral-server builds do not need framework-specific native HTTP server wrappers.
	if isDisabled(caps.FrameworkServer) && isFrameworkServerFile(rel) {
		return true
	}
	// Native framework-server builds omit Harnest's neutral HTTP stack while retaining shared safety modules.
	if !isDisabled(caps.NeutralServer) {
		return false
	}
	return isNeutralServerFile(rel) || isPlaygroundFile(rel) || isProtocolRuntimeFile(rel)
}

// isFrameworkServerFile matches per-framework native server modules such as frameworks/adk/server.py.
func isFrameworkServerFile(rel string) bool {
	return strings.HasPrefix(rel, "frameworks/") && strings.HasSuffix(rel, "/server.py")
}

// isNeutralServerFile matches Harnest's neutral HTTP router package and wire helpers.
// Shared process-safety and OpenAPI helpers (runtime_openapi.py, server_limits.py, runtime_auth.py, etc.) are retained.
func isNeutralServerFile(rel string) bool {
	if strings.HasPrefix(rel, "_http/") {
		return true
	}
	switch rel {
	case "neutral_runtime.py", "runtime_sse.py", "runtime_session_wire.py":
		return true
	default:
		return false
	}
}

// isProtocolRuntimeFile matches optional HTTP/WS protocol adapters hosted only by the neutral server.
func isProtocolRuntimeFile(rel string) bool {
	return isPrefixPy(rel, "runtime_a2a") ||
		isPrefixPy(rel, "runtime_agui") ||
		rel == "runtime_live.py"
}

// isPrunedEvalFile prunes online evaluation serving workers and eval authoring modules when online evals are off.
func isPrunedEvalFile(rel string, caps executableRuntimeCapabilities) bool {
	if !isDisabled(caps.OnlineEvaluations) {
		return false
	}
	switch rel {
	case "_eval_capture_runtime.py", "_eval_handoff.py", "_eval_online_http.py",
		"_eval_online_runtime.py", "_eval_process.py", "_eval_projection.py",
		"_eval_worker.py", "_http/routes_online_eval.py", "evals.py", "judges.py":
		return true
	default:
		return false
	}
}

// isPrunedUnitsFile strips compiled-unit runtime glue and non-Python SDK templates when no units exist.
func isPrunedUnitsFile(rel string, caps executableRuntimeCapabilities) bool {
	if !isDisabled(caps.CompiledUnits) {
		return false
	}
	if strings.HasPrefix(rel, "_unit_sdk/") || rel == "_unit_sdk.json" {
		return true
	}
	return isPrefixPy(rel, "compiled_units") || isPrefixPy(rel, "units")
}

// isPrunedTransportFile removes disabled neutral-server protocol adapters and route modules.
func isPrunedTransportFile(rel string, caps executableRuntimeCapabilities) bool {
	if isDisabled(caps.A2A) && (isPrefixPy(rel, "runtime_a2a") || rel == "_http/routes_a2a.py") {
		return true
	}
	if isDisabled(caps.AGUI) && (isPrefixPy(rel, "runtime_agui") || rel == "_http/routes_agui.py") {
		return true
	}
	return isDisabled(caps.Live) && (rel == "runtime_live.py" || rel == "_http/routes_live.py")
}

// isPrunedOptionalFeatureFile removes disabled feedback, skill learning, and Playground subsystems.
func isPrunedOptionalFeatureFile(rel string, caps executableRuntimeCapabilities) bool {
	// Keep feedback runtime files when Playground is enabled on the neutral server,
	// because Playground can initialize local feedback views without authored hooks.
	feedbackUnused := isDisabled(caps.Feedback) && (!isEnabled(caps.Playground) || isDisabled(caps.NeutralServer))
	if feedbackUnused && (isPrefixPy(rel, "feedback") || rel == "_http/routes_feedback.py") {
		return true
	}
	if isDisabled(caps.Learning) && (isPrefixPy(rel, "_learning_") || rel == "learning.py") {
		return true
	}
	return isDisabled(caps.Playground) && isPlaygroundFile(rel)
}

// isPlaygroundFile matches local Playground modules, static assets, and Playground-only evaluator helpers.
func isPlaygroundFile(rel string) bool {
	return isPrefixPy(rel, "playground") ||
		rel == "_http/routes_playground.py" ||
		strings.HasPrefix(rel, "_playground/") ||
		strings.HasPrefix(rel, "evaluators/")
}

// isPrefixPy reports whether rel is a top-level Python file starting with prefix.
func isPrefixPy(rel, prefix string) bool {
	return strings.HasPrefix(rel, prefix) && strings.HasSuffix(rel, ".py")
}

// sealExecutableRuntime binds the smaller report and file set to a distinct cache identity.
func sealExecutableRuntime(payload *agentpack.RuntimePayload, root, stage string, files []agentpack.File, removed int64) error {
	data, err := os.ReadFile(filepath.Join(root, buildReportFile))
	if err != nil {
		return err
	}
	var report runtimeBuildReport
	if err = json.Unmarshal(data, &report); err != nil {
		return err
	}
	report.setFiles(files)
	for i := range report.Packages {
		if normalizedRequirementName(report.Packages[i].Name) == "harnest" {
			if report.Packages[i].Size >= removed {
				report.Packages[i].Size -= removed
			} else {
				report.Packages[i].Size = 0
			}
		}
	}
	object, err := storeReportObject(stage, stage, report)
	if err != nil {
		return err
	}
	payload.Generated = map[string]string{object.Object: filepath.Join(stage, object.Object)}
	payload.Files = append(files, object)
	payload.Seal()
	return nil
}
