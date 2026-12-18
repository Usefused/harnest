// Tests offline-first CPython resolution, local archive/root extraction, and corporate mirror configuration.

package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/internal/packbinary"
)

// testPackCommand returns a Cobra command with a non-nil background context for subprocess helpers.
func testPackCommand() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	return cmd
}

// fakeRelocatablePython writes a small executable script that answers inspectPortablePython with version.
func fakeRelocatablePython(t *testing.T, baseDir, version string) string {
	t.Helper()
	rel := filepath.Join("bin", "python3")
	script := fmt.Sprintf("#!/bin/sh\nprintf '{\"Base\":\"%s\",\"Python\":\"%s\",\"Version\":\"%s\"}\\n'\n", baseDir, rel, version)
	target := filepath.Join(baseDir, rel)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return target
}

// writeTestTarGz writes a .tar.gz archive from map[entryName]contents with optional executable mode.
func writeTestTarGz(t *testing.T, destination string, entries map[string]string, mode int64) {
	t.Helper()
	file, err := os.Create(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gw := gzip.NewWriter(file)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()
	for name, content := range entries {
		hdr := &tar.Header{Name: name, Mode: mode, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
}

// writeTestZip writes a .zip archive from map[entryName]contents.
func writeTestZip(t *testing.T, destination string, entries map[string]string) {
	t.Helper()
	file, err := os.Create(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	zw := zip.NewWriter(file)
	defer zw.Close()
	for name, content := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0755)
		writer, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPackInterpreterReusesCachedManagedPythonWithoutDownloading verifies offline-first lookup skips uv python install.
func TestPackInterpreterReusesCachedManagedPythonWithoutDownloading(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX fake executables")
	}
	pythonRoot := filepath.Join(t.TempDir(), "cpython-3.14")
	pythonExe := fakeRelocatablePython(t, pythonRoot, "3.14.2")
	record := filepath.Join(t.TempDir(), "uv-calls.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)
	t.Setenv("HARNEST_FAKE_PYTHON", pythonExe)

	fakeUV := writeExecutable(t, `#!/bin/sh
printf 'UV\tDOWNLOADS=%s\tARGS=%s\n' "${UV_PYTHON_DOWNLOADS:-}" "$*" >> "$HARNEST_TEST_RECORD"
if [ "$1" = "python" ] && [ "$2" = "find" ]; then
  printf '%s\n' "$HARNEST_FAKE_PYTHON"
  exit 0
fi
exit 99
`)
	app := application{system: defaultSystem()}
	cmd := testPackCommand()
	payload, selected, err := app.packInterpreter(cmd, fakeUV, t.TempDir(), "3.14", packPythonOptions{})
	if err != nil {
		t.Fatalf("expected cached managed Python to succeed offline: %v", err)
	}
	if selected != pythonExe || payload.Version != "3.14.2" {
		t.Fatalf("unexpected resolved payload: selected=%q payload=%+v", selected, payload)
	}
	calls := string(mustReadTestFile(t, record))
	if strings.Contains(calls, "python install") {
		t.Fatalf("expected offline-first lookup to skip uv python install, got:\n%s", calls)
	}
	if !strings.Contains(calls, "DOWNLOADS=never") || !strings.Contains(calls, "--no-python-downloads") {
		t.Fatalf("expected offline find invocation with --no-python-downloads, got:\n%s", calls)
	}
}

// TestPackInterpreterSupportsLocalPythonRootAndRejectsVersionMismatch verifies --python-root works offline and validates minor version.
func TestPackInterpreterSupportsLocalPythonRootAndRejectsVersionMismatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX fake executables")
	}
	pythonRoot := filepath.Join(t.TempDir(), "standalone-py")
	pythonExe := fakeRelocatablePython(t, pythonRoot, "3.14.3")
	app := application{system: defaultSystem()}
	cmd := testPackCommand()

	payload, selected, err := app.packInterpreter(cmd, "/nonexistent-uv", t.TempDir(), "3.14", packPythonOptions{root: pythonRoot})
	if err != nil {
		t.Fatalf("expected --python-root to work without uv: %v", err)
	}
	if selected != pythonExe || payload.Version != "3.14.3" {
		t.Fatalf("unexpected local root payload: %q %+v", selected, payload)
	}
	if _, _, err := app.packInterpreter(cmd, "/nonexistent-uv", t.TempDir(), "3.13", packPythonOptions{root: pythonRoot}); err == nil || !strings.Contains(err.Error(), "does not match required Python 3.13") {
		t.Fatalf("expected version mismatch error, got: %v", err)
	}
}

// TestPackInterpreterSupportsLocalArchivesAndBlocksTraversal verifies .tar.gz and .zip archives extract safely offline.
func TestPackInterpreterSupportsLocalArchivesAndBlocksTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX fake executables")
	}
	script := "#!/bin/sh\nbase=$(cd \"$(dirname \"$0\")/..\" && pwd)\nprintf '{\"Base\":\"%s\",\"Python\":\"bin/python3\",\"Version\":\"3.14.1\"}\\n' \"$base\"\n"
	tarArchive := filepath.Join(t.TempDir(), "cpython-3.14.tar.gz")
	writeTestTarGz(t, tarArchive, map[string]string{"python/bin/python3": script}, 0755)

	app := application{system: defaultSystem()}
	cmd := testPackCommand()
	payload, _, err := app.packInterpreter(cmd, "/nonexistent-uv", t.TempDir(), "3.14", packPythonOptions{archive: tarArchive})
	if err != nil {
		t.Fatalf("expected .tar.gz python archive to work offline: %v", err)
	}
	if payload.Version != "3.14.1" {
		t.Fatalf("unexpected tar.gz version: %+v", payload)
	}

	zipArchive := filepath.Join(t.TempDir(), "cpython-3.14.zip")
	writeTestZip(t, zipArchive, map[string]string{"python/bin/python3": script})
	payload, _, err = app.packInterpreter(cmd, "/nonexistent-uv", t.TempDir(), "3.14", packPythonOptions{archive: zipArchive})
	if err != nil {
		t.Fatalf("expected .zip python archive to work offline: %v", err)
	}
	if payload.Version != "3.14.1" {
		t.Fatalf("unexpected zip version: %+v", payload)
	}

	evilArchive := filepath.Join(t.TempDir(), "evil.tar.gz")
	writeTestTarGz(t, evilArchive, map[string]string{"../escape.txt": "nope"}, 0644)
	if _, _, err := app.packInterpreter(cmd, "/nonexistent-uv", t.TempDir(), "3.14", packPythonOptions{archive: evilArchive}); err == nil || !strings.Contains(err.Error(), "escapes destination") {
		t.Fatalf("expected path traversal rejection, got: %v", err)
	}
}

// TestPackInterpreterMirrorAndActionableFailureMessage verifies mirror propagation and corporate guidance on download failure.
func TestPackInterpreterMirrorAndActionableFailureMessage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX fake executables")
	}
	record := filepath.Join(t.TempDir(), "uv-mirror.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)

	failingUV := writeExecutable(t, `#!/bin/sh
printf 'UV\tMIRROR=%s\tARGS=%s\n' "${UV_PYTHON_INSTALL_MIRROR:-}" "$*" >> "$HARNEST_TEST_RECORD"
exit 2
`)
	app := application{system: defaultSystem()}
	cmd := testPackCommand()
	_, _, err := app.packInterpreter(cmd, failingUV, t.TempDir(), "3.14", packPythonOptions{mirror: "https://artifactory.corp.example/python-build-standalone"})
	if err == nil {
		t.Fatal("expected download error when uv fails")
	}
	for _, needle := range []string{"--python-mirror", "--python-archive", "--python-root", "--runtime"} {
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("expected actionable error to mention %q, got:\n%v", needle, err)
		}
	}
	calls := string(mustReadTestFile(t, record))
	if !strings.Contains(calls, "MIRROR=https://artifactory.corp.example/python-build-standalone") {
		t.Fatalf("expected UV_PYTHON_INSTALL_MIRROR to be forwarded, got:\n%s", calls)
	}
}

// TestUVEnvironmentForOSBridgesPythonMirrorFromEnvAndEmbeddedPack verifies precedence of explicit UV mirror over Harnest and pack defaults.
func TestUVEnvironmentForOSBridgesPythonMirrorFromEnvAndEmbeddedPack(t *testing.T) {
	env := map[string]string{}
	sys := defaultSystem()
	sys.getenv = func(key string) string { return env[key] }
	app := application{
		system: sys,
		embeddedPack: &packbinary.LoadedPack{
			Manifest: packbinary.Manifest{PythonMirror: "https://pack.corp.example/cpython"},
		},
	}

	fromPack := strings.Join(app.uvEnvironmentForOS("linux", nil, nil), "\n")
	if !strings.Contains(fromPack, "UV_PYTHON_INSTALL_MIRROR=https://pack.corp.example/cpython") {
		t.Fatalf("expected embedded pack pythonMirror fallback, got:\n%s", fromPack)
	}
	env[envPythonMirror] = "https://env.corp.example/cpython"
	fromEnv := strings.Join(app.uvEnvironmentForOS("linux", nil, nil), "\n")
	if !strings.Contains(fromEnv, "UV_PYTHON_INSTALL_MIRROR=https://env.corp.example/cpython") {
		t.Fatalf("expected HARNEST_PYTHON_MIRROR to override pack mirror, got:\n%s", fromEnv)
	}
	env["UV_PYTHON_INSTALL_MIRROR"] = "https://explicit-uv.corp.example/cpython"
	fromUV := strings.Join(app.uvEnvironmentForOS("linux", []string{"UV_PYTHON_INSTALL_MIRROR=https://explicit-uv.corp.example/cpython"}, nil), "\n")
	if !strings.Contains(fromUV, "UV_PYTHON_INSTALL_MIRROR=https://explicit-uv.corp.example/cpython") || strings.Contains(fromUV, "env.corp.example") {
		t.Fatalf("expected explicit UV_PYTHON_INSTALL_MIRROR to win, got:\n%s", fromUV)
	}
}

// TestExecutableOptionsValidatePythonFlags rejects incompatible flag combinations and non-HTTPS mirrors.
func TestExecutableOptionsValidatePythonFlags(t *testing.T) {
	cases := []struct {
		name    string
		options executableOptions
		want    string
	}{
		{
			name:    "directory format rejects python-archive",
			options: executableOptions{format: "directory", python: packPythonOptions{archive: "/tmp/py.tar.gz"}},
			want:    "require --format executable",
		},
		{
			name:    "attached runtime rejects python-root",
			options: executableOptions{format: "executable", runtime: "/tmp/pack", python: packPythonOptions{root: "/tmp/py"}},
			want:    "without --runtime",
		},
		{
			name:    "root and archive mutually exclusive",
			options: executableOptions{format: "executable", python: packPythonOptions{root: "/tmp/py", archive: "/tmp/py.tar.gz"}},
			want:    "cannot be combined",
		},
		{
			name:    "non-loopback http mirror rejected",
			options: executableOptions{format: "executable", python: packPythonOptions{mirror: "http://mirror.example.com/py"}},
			want:    "must use https://",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.options.validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got: %v", tc.want, err)
			}
		})
	}
}
