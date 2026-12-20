//go:build harnest_release

// Package agentlauncher verifies dependency removal and retention in actual offline release binaries.
package agentlauncher

import (
	"bytes"
	"debug/buildinfo"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestOfflineLauncherSelection checks both extremes so an accidentally missing driver cannot pass a negative check.
func TestOfflineLauncherSelection(t *testing.T) {
	for _, full := range []bool{false, true} {
		plan := ForDocument(&agentir.Document{})
		for name := range plan {
			plan[name] = full
		}
		plan["Responses"] = true
		binary, err := Native(t.Context(), plan)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("all features enabled=%t, launcher bytes=%d", full, len(binary))
		checkReleaseDependencies(t, binary, full)
		for _, suffix := range []string{
			".(*httpToolExecutor).Execute", "/skills.", "/mcp.", "/llm.streamAnthropic",
			"/pyunit.", "/procunit.", "/work.", "/graph.", "/devstudio.",
		} {
			symbol := "harnest.dev/harnest/internal/goruntime" + suffix
			if bytes.Contains(binary, []byte(symbol)) != full {
				t.Errorf("all features enabled=%t, unexpected symbol selection for %s", full, symbol)
			}
		}
	}
}

// checkReleaseDependencies verifies that Go tools can read the specialized module inventory.
func checkReleaseDependencies(t *testing.T, binary []byte, full bool) {
	t.Helper()
	info, err := buildinfo.Read(bytes.NewReader(binary))
	if err != nil {
		t.Fatal(err)
	}
	modules := map[string]bool{}
	for _, dep := range info.Deps {
		modules[dep.Path] = true
	}
	for _, name := range []string{
		"github.com/tetratelabs/wazero", "modernc.org/sqlite", "github.com/redis/go-redis/v9",
		"github.com/jackc/pgx/v5", "github.com/gorilla/websocket",
	} {
		if modules[name] != full {
			t.Errorf("all features enabled=%t, unexpected dependency selection for %s", full, name)
		}
	}
}
