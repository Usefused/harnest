// Tests writing, detecting, caching and validating company CLIs.

package packbinary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stageSamplePayload writes a valid staged payload for unit testing.
func stageSamplePayload(t *testing.T, root string) Manifest {
	t.Helper()
	manifest := Manifest{
		Format: Format, Name: "support-agent", Version: "1.2.0", Title: "Support", Description: "Answers customers", Command: "acme",
		Digest: strings.Repeat("a", 64), AgentDigest: strings.Repeat("b", 64),
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for relative, content := range map[string]string{
		"agent/config.yaml": "kind: Agent\npack: true\n",
		OriginalIRFile:      "{}\n",
		GoAppFile:           "program",
		ManifestFile:        string(encoded),
	} {
		target := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return manifest
}

// assertMaterializedPack verifies extracted files and cache reuse.
func assertMaterializedPack(t *testing.T, output string) {
	t.Helper()
	cache := t.TempDir()
	loaded, err := Materialize(output, cache)
	if err != nil || loaded == nil {
		t.Fatalf("Materialize failed: loaded=%v err=%v", loaded, err)
	}
	if _, err := os.Stat(filepath.Join(loaded.AgentDir(), "config.yaml")); err != nil {
		t.Fatalf("missing original agent: %v", err)
	}
	if ir, err := loaded.OriginalIR(); err != nil || string(ir) != "{}\n" || loaded.GoApp() == "" {
		t.Fatalf("missing compiled original: ir=%q err=%v app=%q", ir, err, loaded.GoApp())
	}
	// A second call must reuse the existing content-addressed cache cleanly.
	again, err := Materialize(output, cache)
	if err != nil || again == nil || again.Root != loaded.Root {
		t.Fatalf("cache reuse mismatch: %v %v", again, err)
	}
}

// TestWriteReadAndMaterializeRoundTrip stamps a binary, reads its manifest, and reuses the cache.
func TestWriteReadAndMaterializeRoundTrip(t *testing.T) {
	staged := filepath.Join(t.TempDir(), "staged")
	expected := stageSamplePayload(t, staged)
	output := filepath.Join(t.TempDir(), "dist", "acme")

	written, err := WriteBinary(output, []byte("#!/bin/sh\necho stub\n"), staged)
	if err != nil {
		t.Fatalf("WriteBinary failed: %v", err)
	}
	if written.Digest != expected.Digest || written.Command != "acme" {
		t.Fatalf("unexpected written manifest: %+v", written)
	}
	readBack, ok, err := ReadManifest(output)
	if err != nil || !ok {
		t.Fatalf("ReadManifest failed: ok=%v err=%v", ok, err)
	}
	if readBack != expected {
		t.Fatalf("unexpected read manifest: %+v", readBack)
	}
	assertMaterializedPack(t, output)
}

// TestPlainBinaryHasNoEmbeddedPack ensures non-pack binaries return no embedded manifest.
func TestPlainBinaryHasNoEmbeddedPack(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "harnest")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\necho plain\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadManifest(plain); err != nil || ok {
		t.Fatalf("plain binary reported embedded pack: ok=%v err=%v", ok, err)
	}
	if loaded, err := Materialize(plain, t.TempDir()); err != nil || loaded != nil {
		t.Fatalf("plain binary materialized unexpected pack: %v %v", loaded, err)
	}
	if !IsWindowsPE([]byte("MZ-windows-stub")) || IsWindowsPE([]byte("#!/bin/sh")) {
		t.Fatal("IsWindowsPE header detection failed")
	}
}

// TestDoubleStampGuard blocks stamping a second pack onto an already stamped binary.
func TestDoubleStampGuard(t *testing.T) {
	staged := filepath.Join(t.TempDir(), "staged")
	stageSamplePayload(t, staged)
	stamped := filepath.Join(t.TempDir(), "acme")
	if _, err := WriteBinary(stamped, []byte("stub"), staged); err != nil {
		t.Fatal(err)
	}
	stampedBytes, err := os.ReadFile(stamped)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBinary(filepath.Join(t.TempDir(), "double"), stampedBytes, staged); err == nil {
		t.Fatal("accepted double-stamping an already stamped pack binary")
	}
}
