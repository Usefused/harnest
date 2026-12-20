// Tests Windows Python discovery, environment merging, TLS defaults, and runtime install fallbacks.

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFindAllPathCandidatesSkipsWindowsAppsStubsFirst verifies later real PATH Pythons beat earlier Store stubs.
func TestFindAllPathCandidatesSkipsWindowsAppsStubsFirst(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "AppData", "Local", "Microsoft", "WindowsApps")
	realDir := filepath.Join(root, "Programs", "Python", "Python312")
	storePython := createEmptyTestFile(t, filepath.Join(storeDir, "python.exe"))
	realPython := createEmptyTestFile(t, filepath.Join(realDir, "python.exe"))

	// Place WindowsApps first and quote the real install path as Windows PATH entries often do.
	pathValue := storeDir + `;"` + realDir + `";` + realDir
	got := findAllPathCandidates(pathValue, []string{"python"}, ';', true)
	if len(got) != 2 || got[0] != realPython || got[1] != storePython {
		t.Fatalf("findAllPathCandidates = %v, want [%q %q]", got, realPython, storePython)
	}
}

// TestParsePyLauncherListOrdersSupportedVersionsFirst verifies `py -0p` parsing with spaces, quotes, and pymanager tags.
func TestParsePyLauncherListOrdersSupportedVersionsFirst(t *testing.T) {
	output := strings.Join([]string{
		"Installed Pythons found by py Launcher for Windows",
		` -V:3.10          C:\Python310\python.exe`,
		` -V:3.12          C:\Program Files\Python312\python.exe`,
		` -V:3.13          (not installed)`,
		` -V:PythonCore/3.14-64 *   C:\Users\alice\AppData\Local\Python\pythoncore-3.14-64\python.exe`,
		` -3.11-64         "C:\Users\alice\AppData\Local\Programs\Python\Python311\python.exe"`,
		` -V:3.14          C:\Users\alice\AppData\Local\Microsoft\WindowsApps\python3.14.exe`,
	}, "\r\n")

	got := parsePyLauncherList(output)
	want := []string{
		`C:\Users\alice\AppData\Local\Python\pythoncore-3.14-64\python.exe`,
		`C:\Program Files\Python312\python.exe`,
		`C:\Users\alice\AppData\Local\Programs\Python\Python311\python.exe`,
		`C:\Python310\python.exe`,
		`C:\Users\alice\AppData\Local\Microsoft\WindowsApps\python3.14.exe`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("parsePyLauncherList =\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestStandardWindowsPythonCandidatesFindsUnpathedInstalls verifies standard Windows Python folders are ranked newest first.
func TestStandardWindowsPythonCandidatesFindsUnpathedInstalls(t *testing.T) {
	root := t.TempDir()
	localAppData := filepath.Join(root, "LocalAppData")
	home := filepath.Join(root, "Home")
	py312 := createEmptyTestFile(t, filepath.Join(localAppData, "Programs", "Python", "Python312", "python.exe"))
	py314 := createEmptyTestFile(t, filepath.Join(localAppData, "Python", "pythoncore-3.14-64", "python.exe"))
	pyenv313 := createEmptyTestFile(t, filepath.Join(home, ".pyenv", "pyenv-win", "versions", "3.13.2", "python.exe"))
	conda := createEmptyTestFile(t, filepath.Join(home, "miniconda3", "python.exe"))

	env := map[string]string{"LOCALAPPDATA": localAppData}
	got := standardWindowsPythonCandidates(func(key string) string { return env[key] }, home)
	want := []string{py314, pyenv313, py312, conda}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("standardWindowsPythonCandidates =\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestResolveBootstrapPythonDefersWindowsAppsStubAndResolvesRealAlias verifies WindowsApps stubs do not shadow real installs.
func TestResolveBootstrapPythonDefersWindowsAppsStubAndResolvesRealAlias(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "Microsoft", "WindowsApps")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	brokenStoreStub := writeNamedExecutable(t, storeDir, "python.exe", "#!/bin/sh\nexit 90\n")
	realPython := writeExecutable(t, "#!/bin/sh\nprintf '%s\\n%s\\n' '3.12.8' \"$0\"\n")

	sys := defaultSystem()
	sys.lookPath = func(candidate string) (string, error) {
		// Simulate PATH returning only the Microsoft Store stub for `python`.
		if candidate == "python" {
			return brokenStoreStub, nil
		}
		return "", os.ErrNotExist
	}
	sys.discoverPythons = func(context.Context) []string { return []string{realPython} }
	app := application{system: sys}

	selected, err := app.resolveBootstrapPython(context.Background(), "")
	if err != nil || selected != realPython {
		t.Fatalf("resolveBootstrapPython = (%q, %v), want %q", selected, err, realPython)
	}

	// When a working Store alias is the only Python installed, resolve it to its real sys.executable target.
	workingStoreAlias := writeNamedExecutable(t, storeDir, "python3.12.exe", "#!/bin/sh\nprintf '3.12.8\\n"+realPython+"\\n'\n")
	sys.lookPath = func(candidate string) (string, error) {
		if candidate == "python3.12" {
			return workingStoreAlias, nil
		}
		return "", os.ErrNotExist
	}
	sys.discoverPythons = func(context.Context) []string { return nil }
	app = application{system: sys}

	resolved, err := app.resolveBootstrapPython(context.Background(), "")
	if err != nil || resolved != realPython {
		t.Fatalf("resolved WindowsApps alias = (%q, %v), want %q", resolved, err, realPython)
	}
}

// TestResolvePythonDefersWindowsAppsAlias verifies resolvePython prefers discovered direct installs over Store aliases.
func TestResolvePythonDefersWindowsAppsAlias(t *testing.T) {
	storeAlias := filepath.Join("/Users/test", "AppData", "Local", "Microsoft", "WindowsApps", "python.exe")
	realPython := filepath.Join("/Users/test", "AppData", "Local", "Programs", "Python", "Python313", "python.exe")
	sys := defaultSystem()
	sys.userHomeDir = func() (string, error) { return "/nonexistent-home", nil }
	sys.lookPath = func(name string) (string, error) {
		// Expose only the WindowsApps alias via lookPath so platform discovery must win.
		if name == "python" || name == "python3" {
			return storeAlias, nil
		}
		return "", os.ErrNotExist
	}
	sys.discoverPythons = func(context.Context) []string { return []string{realPython} }
	app := application{system: sys}

	selection, err := app.resolvePython()
	if err != nil || selection.Executable != realPython {
		t.Fatalf("resolvePython = (%#v, %v), want %q", selection, err, realPython)
	}
}

// TestMergedEnvironmentForOSHandlesWindowsCaseAndDriveVars verifies Windows case-insensitive overrides and hidden drive entries.
func TestMergedEnvironmentForOSHandlesWindowsCaseAndDriveVars(t *testing.T) {
	base := []string{
		`=C:=C:\Windows\System32`,
		`=D:=D:\Workspace`,
		`Path=C:\Windows`,
		`uv_python_install_dir=C:\old-python`,
		`TEMP=C:\Temp`,
	}
	overrides := map[string]string{
		"PATH":                  `C:\NewPath`,
		"UV_PYTHON_INSTALL_DIR": `C:\Users\alice\.harnest\python`,
	}
	merged := mergedEnvironmentForOS("windows", base, overrides)
	joined := strings.Join(merged, "\n")
	assertContainsAll(t, "windows merged env", joined, []string{
		`=C:=C:\Windows\System32`,
		`=D:=D:\Workspace`,
		`PATH=C:\NewPath`,
		`UV_PYTHON_INSTALL_DIR=C:\Users\alice\.harnest\python`,
		`TEMP=C:\Temp`,
	})
	// Old differently-cased entries must be replaced rather than duplicated.
	if strings.Contains(joined, "Path=C:\\Windows") || strings.Contains(joined, "uv_python_install_dir=C:\\old-python") {
		t.Fatalf("merged Windows env retained stale cased duplicates:\n%s", joined)
	}
}

// TestUVEnvironmentForOSEnablesWindowsSystemCertsByDefault verifies Windows and macOS default UV_SYSTEM_CERTS=true without clobbering opt-outs.
func TestUVEnvironmentForOSEnablesWindowsSystemCertsByDefault(t *testing.T) {
	env := map[string]string{}
	sys := defaultSystem()
	sys.getenv = func(key string) string { return env[key] }
	app := application{system: sys}

	winDefault := strings.Join(app.uvEnvironmentForOS("windows", nil, nil), "\n")
	if !strings.Contains(winDefault, "UV_SYSTEM_CERTS=true") {
		t.Fatalf("expected UV_SYSTEM_CERTS=true on Windows, got:\n%s", winDefault)
	}
	macDefault := strings.Join(app.uvEnvironmentForOS("darwin", nil, nil), "\n")
	if !strings.Contains(macDefault, "UV_SYSTEM_CERTS=true") {
		t.Fatalf("expected UV_SYSTEM_CERTS=true on macOS, got:\n%s", macDefault)
	}
	linuxDefault := strings.Join(app.uvEnvironmentForOS("linux", nil, nil), "\n")
	if strings.Contains(linuxDefault, "UV_SYSTEM_CERTS=") {
		t.Fatalf("unexpected UV_SYSTEM_CERTS on Linux:\n%s", linuxDefault)
	}
	// Honor an explicit caller opt-out cleanly on both Windows and macOS.
	env["UV_SYSTEM_CERTS"] = "false"
	winOptOut := strings.Join(app.uvEnvironmentForOS("windows", []string{"UV_SYSTEM_CERTS=false"}, nil), "\n")
	if !strings.Contains(winOptOut, "UV_SYSTEM_CERTS=false") || strings.Contains(winOptOut, "UV_SYSTEM_CERTS=true") {
		t.Fatalf("expected explicit UV_SYSTEM_CERTS=false to be preserved on Windows, got:\n%s", winOptOut)
	}
	macOptOut := strings.Join(app.uvEnvironmentForOS("darwin", []string{"UV_SYSTEM_CERTS=false"}, nil), "\n")
	if !strings.Contains(macOptOut, "UV_SYSTEM_CERTS=false") || strings.Contains(macOptOut, "UV_SYSTEM_CERTS=true") {
		t.Fatalf("expected explicit UV_SYSTEM_CERTS=false to be preserved on macOS, got:\n%s", macOptOut)
	}
}

// TestRuntimeInstallManagedPythonEnablesAutomaticDownloadsAndRequiresUV verifies UV_PYTHON_DOWNLOADS=automatic and missing-uv diagnostics.
func TestRuntimeInstallManagedPythonEnablesAutomaticDownloadsAndRequiresUV(t *testing.T) {
	record := filepath.Join(t.TempDir(), "managed-downloads-uv.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)
	t.Setenv("UV_PYTHON_DOWNLOADS", "")
	t.Setenv("HARNEST_UV", "")

	systemUV := writeExecutable(t, `#!/bin/sh
printf 'SYSUV\tDOWNLOADS=%s\tARGS=%s\n' "${UV_PYTHON_DOWNLOADS:-}" "$*" >> "$HARNEST_TEST_RECORD"
if [ "$1" = "venv" ]; then
  for target in "$@"; do :; done
  /bin/mkdir -p "$target/bin"
  printf '%s\n' '#!/bin/sh' > "$target/bin/python"
  /bin/chmod 0755 "$target/bin/python"
fi
`)
	sys := defaultSystem()
	sys.embeddedWheel = testEmbeddedWheel(t)
	sys.lookPath = func(name string) (string, error) {
		// Expose only the test uv stub so runtime install takes the managed-Python path.
		if name == "uv" || name == systemUV {
			return systemUV, nil
		}
		return "", os.ErrNotExist
	}
	runtimeDirectory := filepath.Join(t.TempDir(), "runtime")

	// Managed Python installation must succeed with UV_PYTHON_DOWNLOADS=automatic injected.
	if _, _, err := executeForTest(t, sys, "runtime", "install", "--directory", runtimeDirectory); err != nil {
		t.Fatalf("expected managed Python install with system uv to succeed, got: %v", err)
	}
	calls := string(mustReadTestFile(t, record))
	assertContainsAll(t, "managed uv automatic download calls", calls, []string{
		"SYSUV\tDOWNLOADS=automatic\tARGS=venv --python 3.14 --managed-python --clear " + runtimeDirectory,
		"SYSUV\tDOWNLOADS=automatic\tARGS=pip install --python " + runtimePythonPath(runtimeDirectory),
	})

	// When neither a supported Python nor uv is present, runtime install must surface the missing-uv error.
	noUVSys := defaultSystem()
	noUVSys.embeddedWheel = testEmbeddedWheel(t)
	noUVSys.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	_, _, err := executeForTest(t, noUVSys, "runtime", "install", "--directory", filepath.Join(t.TempDir(), "missing-uv"))
	// Ensure callers see both the missing host Python context and the uv installation hint.
	if err == nil || !strings.Contains(err.Error(), "uv executable not found on PATH (install uv or set HARNEST_UV)") {
		t.Fatalf("expected missing uv error during managed bootstrap, got: %v", err)
	}
}

// TestRuntimeInstallFallsBackToUVSystemDiscoveryWhenManagedDownloadFails verifies offline hosts fall back to uv only-system discovery.
func TestRuntimeInstallFallsBackToUVSystemDiscoveryWhenManagedDownloadFails(t *testing.T) {
	record := filepath.Join(t.TempDir(), "only-system-uv.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)

	fakeUV := writeNamedExecutable(t, t.TempDir(), "uv", `#!/bin/sh
printf 'UV\tARGS=%s\n' "$*" >> "$HARNEST_TEST_RECORD"
if [ "$1" = "venv" ]; then
  for arg in "$@"; do
    if [ "$arg" = "--managed-python" ]; then
      exit 2
    fi
  done
  for target in "$@"; do :; done
  /bin/mkdir -p "$target/bin"
  printf '%s\n' '#!/bin/sh' > "$target/bin/python"
  /bin/chmod 0755 "$target/bin/python"
fi
`)
	sys := defaultSystem()
	sys.embeddedWheel = testEmbeddedWheel(t)
	sys.lookPath = func(name string) (string, error) {
		// Expose only the offline-simulating uv stub on PATH.
		if name == "uv" || name == fakeUV {
			return fakeUV, nil
		}
		return "", os.ErrNotExist
	}
	runtimeDirectory := filepath.Join(t.TempDir(), "runtime")

	// Offline managed download failure must fall back to uv --python-preference only-system.
	if _, _, err := executeForTest(t, sys, "runtime", "install", "--directory", runtimeDirectory); err != nil {
		t.Fatalf("expected uv only-system fallback to succeed, got: %v", err)
	}
	calls := string(mustReadTestFile(t, record))
	assertContainsAll(t, "only-system uv fallback calls", calls, []string{
		"ARGS=venv --python 3.14 --managed-python --clear " + runtimeDirectory,
		"ARGS=venv --python >=3.11,<3.15 --python-preference only-system --clear " + runtimeDirectory,
		"ARGS=pip install --python " + runtimePythonPath(runtimeDirectory),
	})
}

// TestRuntimeInstallHostPythonFallsBackToStdlibVenvWhenUVFails verifies a discovered host Python tries stdlib venv before managed download.
func TestRuntimeInstallHostPythonFallsBackToStdlibVenvWhenUVFails(t *testing.T) {
	record := filepath.Join(t.TempDir(), "host-stdlib-fallback.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)

	hostPython := writeExecutable(t, `#!/bin/sh
printf 'HOST\t%s\n' "$*" >> "$HARNEST_TEST_RECORD"
if [ "$1" = "-c" ]; then
  printf '%s\n' '3.12.7'
  exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "venv" ]; then
  /bin/mkdir -p "$3/bin"
  printf '%s\n' '#!/bin/sh' 'printf "PIP\t%s\n" "$*" >> "$HARNEST_TEST_RECORD"' > "$3/bin/python"
  /bin/chmod 0755 "$3/bin/python"
  exit 0
fi
exit 1
`)
	failingUV := writeNamedExecutable(t, t.TempDir(), "uv", "#!/bin/sh\nexit 2\n")
	sys := defaultSystem()
	sys.embeddedWheel = testEmbeddedWheel(t)
	sys.lookPath = func(name string) (string, error) {
		// Expose a working host Python 3.12 alongside a failing uv binary to exercise stdlib venv fallback.
		if name == "python3.12" {
			return hostPython, nil
		}
		// Route uv lookups to the failing stub so uv venv fails before stdlib venv runs.
		if name == "uv" || name == failingUV {
			return failingUV, nil
		}
		return "", os.ErrNotExist
	}
	runtimeDirectory := filepath.Join(t.TempDir(), "runtime")

	// Host Python stdlib venv + pip must succeed when uv fails to create the environment.
	if _, _, err := executeForTest(t, sys, "runtime", "install", "--directory", runtimeDirectory); err != nil {
		t.Fatalf("expected stdlib venv fallback to succeed, got: %v", err)
	}
	calls := string(mustReadTestFile(t, record))
	assertContainsAll(t, "stdlib venv fallback calls", calls, []string{
		"HOST\t-m venv " + runtimeDirectory,
		"PIP\t-m pip --disable-pip-version-check install --upgrade ",
	})
}

// createEmptyTestFile creates parent directories and writes an empty regular file for path-discovery tests.
func createEmptyTestFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(""), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
