// Selects optional serving modules for a self-contained agent executable.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"

	"harnest.dev/harnest/internal/agentpack"
)

// selectExecutableRuntime keeps attached runtimes and older compilers' inventories intact.
// The Python compiler discovers actual lifecycle registrations, including tool policies.
func selectExecutableRuntime(payload *agentpack.RuntimePayload, artifact, root string) (string, error) {
	if !payload.Embedded {
		return root, nil
	}
	data, err := os.ReadFile(filepath.Join(artifact, buildReportFile))
	if err != nil {
		return "", err
	}
	var selection struct {
		OnlineEvaluations *bool `json:"onlineEvaluations"`
	}
	if err = json.Unmarshal(data, &selection); err != nil {
		return "", err
	}
	if selection.OnlineEvaluations == nil || *selection.OnlineEvaluations {
		return root, nil
	}
	files, removed := withoutOnlineRuntime(payload.Files)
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

// withoutOnlineRuntime preserves public evaluation contracts used by offline scoring,
// skill learning and custom storage. Only the private serving implementation is optional.
func withoutOnlineRuntime(files []agentpack.File) ([]agentpack.File, int64) {
	selected := make([]agentpack.File, 0, len(files))
	var removed int64
	for _, file := range files {
		switch file.Path {
		case buildReportFile:
			// The report is regenerated from the selected inventory below.
		case "packages/harnest/_eval_capture_runtime.py", "packages/harnest/_eval_handoff.py",
			"packages/harnest/_eval_online_http.py", "packages/harnest/_eval_online_runtime.py",
			"packages/harnest/_eval_process.py", "packages/harnest/_eval_projection.py",
			"packages/harnest/_eval_worker.py":
			removed += file.Size
		default:
			selected = append(selected, file)
		}
	}
	return selected, removed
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
			report.Packages[i].Size -= removed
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
