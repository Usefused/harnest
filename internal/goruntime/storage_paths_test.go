// Checks that a project's data stays together, whatever folder the command runs in.
package goruntime

import (
	"os"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestEveryStoreUsesTheStateDirectory starts every file-backed store without a path of its own.
func TestEveryStoreUsesTheStateDirectory(t *testing.T) {
	elsewhere, state := t.TempDir(), t.TempDir()
	t.Chdir(elsewhere)
	sqlite := func() *agentir.StorageBackendSpec { return &agentir.StorageBackendSpec{Kind: "sqlite"} }
	declared := map[string]agentir.FeatureSpec{agentir.FeatureSkillsImprovement: {}}
	rt := featureRuntime(t, newScriptedModels(), declared, func(doc *agentir.Document, opts *BuildOptions) {
		opts.StateDir = state
		doc.Runtime.Storage = agentir.StorageRuntimeSpec{
			Sessions: sqlite(), Memory: sqlite(), Durability: sqlite(), Feedback: sqlite(), Evals: sqlite(), Skills: sqlite(),
			Assets: &agentir.StorageBackendSpec{Kind: "filesystem"},
			Custom: map[string]agentir.StorageBackendSpec{"notes": *sqlite()},
		}
	})
	turn(t, rt, "s1", "ana", "hello")
	for _, name := range []string{"sessions.db", "memory.db", "durability.db", "feedback.db", "evals.db", "skills.db", "custom_notes.db", "assets"} {
		if _, err := os.Stat(filepath.Join(state, ".harnest", name)); err != nil {
			t.Errorf("%s is not in the state directory: %v", name, err)
		}
	}
	if stray, _ := os.ReadDir(elsewhere); len(stray) != 0 {
		t.Errorf("data landed in the working directory: %v", stray)
	}
	// The settings belong to the caller, who may build a second runtime from them.
	if path := rt.Document.Runtime.Storage.Sessions.Path; path != nil {
		t.Errorf("the project's settings changed to %s", *path)
	}
}
