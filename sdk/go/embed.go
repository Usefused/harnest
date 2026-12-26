// Package sdkgo embeds the Fused Go SDK files (unit and harnest) for zero-Python offline compilation and editor sync.
package sdkgo

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed go.mod
//go:embed unit/cron.go unit/ctx.go unit/ctx_ext.go unit/deadline.go unit/describe_app.go unit/errors.go unit/host.go unit/protocol.go unit/run.go unit/schema.go unit/unit.go
//go:embed harnest/agent.go harnest/bindings.go harnest/app.go harnest/app_description.go harnest/bridge.go harnest/bridge_stores.go harnest/extension.go harnest/folder_units.go
//go:embed harnest/graph.go harnest/ir.go harnest/lifecycle.go harnest/lifecycle_dispatch.go harnest/model.go
//go:embed harnest/model_stream.go harnest/parity.go harnest/providers.go harnest/remote_a2a.go harnest/schema.go harnest/tools.go harnest/unit_runner.go harnest/unit_runner_callbacks.go harnest/factory_phases.go
//go:embed unit/decide.go unit/step.go unit/turn.go harnest/decide.go harnest/features.go harnest/feature_steps.go harnest/model_tls.go
//go:embed pack/pack.go pack/plan.go pack/runner.go
var files embed.FS

// ExtractTo writes the embedded Fused Go SDK files (go.mod, unit/*.go, and harnest/*.go) into dst.
func ExtractTo(dst string) error {
	return fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		// Propagate embedded filesystem traversal errors immediately.
		if walkErr != nil {
			return walkErr
		}
		// Ensure the destination root directory exists before creating children.
		if path == "." {
			return os.MkdirAll(dst, 0755)
		}
		target := filepath.Join(dst, filepath.FromSlash(path))
		// Materialize package subdirectories (unit/ and harnest/) with standard permissions.
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := files.ReadFile(path)
		// Surface embedded asset read errors before writing partial files.
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
}
