// Tests runtime pack integrity, sharing and executable attachment.
package agentpack

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fixturePython uses native executable naming without needing an installed Python.
func fixturePython() string {
	if runtime.GOOS == "windows" {
		return "python/python.exe"
	}
	return "python/bin/python3"
}

// fixturePack creates two paths sharing one object, plus an executable interpreter stand-in.
func fixturePack(t *testing.T, root, store string) Manifest {
	t.Helper()
	if err := SupportedHost(); err != nil {
		t.Skip(err)
	}
	source := filepath.Join(t.TempDir(), "source")
	writeFixture(t, source, fixturePython(), []byte("#!/bin/sh\nexit 0\n"), 0755)
	writeFixture(t, source, "packages/one.py", []byte("shared dependency"), 0644)
	writeFixture(t, source, "packages/two.py", []byte("shared dependency"), 0644)
	files, err := ScanTree(source, "", store)
	if err != nil {
		t.Fatal(err)
	}
	m := Manifest{Format: Format, OS: runtime.GOOS, Arch: runtime.GOARCH, Python: fixturePython(), Version: "3.12.1", Harnest: "1.0", Inputs: []string{"agent"}, Files: files}
	m.Seal()
	for _, f := range files {
		if err := LinkObject(filepath.Join(store, f.Object), filepath.Join(root, "objects", f.Object), f); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteManifest(root, m); err != nil {
		t.Fatal(err)
	}
	return m
}

// writeFixture retains authored executable bits so permission-sensitive identities are tested.
func writeFixture(t *testing.T, root, name string, data []byte, mode os.FileMode) {
	t.Helper()
	target := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, mode); err != nil {
		t.Fatal(err)
	}
}

// assertShared verifies physical disk deduplication rather than equal file contents.
func assertShared(t *testing.T, left, right string) {
	t.Helper()
	a, err := os.Stat(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(right)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a, b) {
		t.Fatalf("expected hardlinked dependency files: %s and %s", left, right)
	}
}

// TestPacksAndRuntimeTreesDeduplicate proves sharing across packs, versions, and launch caches.
func TestPacksAndRuntimeTreesDeduplicate(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	first := filepath.Join(root, "one")
	second := filepath.Join(root, "two")
	m := fixturePack(t, first, store)
	n := fixturePack(t, second, store)
	n.Inputs = []string{"different agent"}
	n.Seal()
	if err := WriteManifest(second, n); err != nil {
		t.Fatal(err)
	}
	object := m.Files[0].Object
	assertShared(t, filepath.Join(first, "objects", object), filepath.Join(second, "objects", object))
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 unique objects, got %d", len(entries))
	}
	cache := filepath.Join(root, "cache")
	a, err := Materialize(first, cache, m)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Materialize(second, cache, n)
	if err != nil {
		t.Fatal(err)
	}
	assertShared(t, filepath.Join(a, "packages/one.py"), filepath.Join(a, "packages/two.py"))
	assertShared(t, filepath.Join(a, "packages/one.py"), filepath.Join(b, "packages/one.py"))
	// Packs remain independently portable even when the build store is removed.
	if err := os.RemoveAll(store); err != nil {
		t.Fatal(err)
	}
	if _, err := Materialize(first, filepath.Join(root, "fresh-cache"), m); err != nil {
		t.Fatal(err)
	}
}

// TestMaterializeConcurrent makes simultaneous launches converge on one verified tree.
func TestMaterializeConcurrent(t *testing.T) {
	root := t.TempDir()
	pack := filepath.Join(root, "pack")
	m := fixturePack(t, pack, filepath.Join(root, "store"))
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := Materialize(pack, filepath.Join(root, "cache"), m); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
}

// TestObjectCorruptionAndPermissionIdentity catches both damaged bytes and executable-bit aliasing.
func TestObjectCorruptionAndPermissionIdentity(t *testing.T) {
	root := t.TempDir()
	pack := filepath.Join(root, "pack")
	m := fixturePack(t, pack, filepath.Join(root, "store"))
	f := m.Files[0]
	object := filepath.Join(pack, "objects", f.Object)
	if err := os.Chmod(object, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, bytes.Repeat([]byte("x"), int(f.Size)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(object, 0444); err != nil {
		t.Fatal(err)
	}
	if _, err := Materialize(pack, filepath.Join(root, "cache"), m); err == nil {
		t.Fatal("corrupt object accepted")
	}
}

// TestObjectPermissionIdentity keeps native executables distinct from plain data.
func TestObjectPermissionIdentity(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "same-bytes")
	if err := os.WriteFile(source, []byte("same"), 0644); err != nil {
		t.Fatal(err)
	}
	regular, err := StoreFile(source, filepath.Join(root, "modes"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if err := os.Rename(source, source+".exe"); err != nil {
			t.Fatal(err)
		}
		source += ".exe"
	}
	executable, err := StoreFile(source, filepath.Join(root, "modes"))
	if err != nil {
		t.Fatal(err)
	}
	if regular.Object == executable.Object {
		t.Fatal("executable and data file share mutable permissions")
	}
}

// TestManifestRejectsUnsafeTrees validates paths before creating directories or links.
func TestManifestRejectsUnsafeTrees(t *testing.T) {
	root := t.TempDir()
	m := fixturePack(t, filepath.Join(root, "pack"), filepath.Join(root, "store"))
	for _, bad := range []File{{Path: "../outside", Object: m.Files[0].Object}, {Path: "packages", Link: "../../outside"}, {Path: "packages", Link: "python"}, {Path: fixturePython(), Link: "/outside"}} {
		t.Run(bad.Path+bad.Link, func(t *testing.T) {
			n := m
			n.Files = append(append([]File{}, m.Files...), bad)
			n.Seal()
			if err := n.Validate(); err == nil {
				t.Fatal("unsafe runtime manifest accepted")
			}
		})
	}
	m.OS = "other"
	m.Seal()
	if _, err := Materialize(filepath.Join(root, "pack"), filepath.Join(root, "cache"), m); err == nil {
		t.Fatal("incompatible platform accepted")
	}
}

// TestExecutableAttachmentDoesNotCopyDependencies distinguishes references from opt-in embedding.
func TestExecutableAttachmentDoesNotCopyDependencies(t *testing.T) {
	root := t.TempDir()
	pack := filepath.Join(root, "pack")
	m := fixturePack(t, pack, filepath.Join(root, "store"))
	writeFixture(t, pack, "compiler/node/index.js", []byte("build only"), 0644)
	artifact := filepath.Join(root, "artifact")
	writeFixture(t, artifact, "agent.py", []byte("agent"), 0644)
	for _, embedded := range []bool{false, true} {
		output := filepath.Join(root, "executable")
		if err := (RuntimePayload{Manifest: m, Pack: pack, Embedded: embedded}).WriteExecutable(output, []byte("native launcher"), artifact, nil); err != nil {
			t.Fatal(err)
		}
		archive, metadata, err := ReadExecutable(output)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range archive.File {
			if strings.HasPrefix(f.Name, "runtime/compiler/") {
				t.Fatal("compiler files leaked into the deployed runtime")
			}
			found = found || strings.HasPrefix(f.Name, "runtime/objects/")
		}
		archive.Close()
		if found != embedded || metadata.Runtime.Digest != m.Digest {
			t.Fatal("runtime attachment policy changed")
		}
	}
}

// TestExtractionRejectsTraversal ensures appended archives cannot write outside their staging root.
func TestExtractionRejectsTraversal(t *testing.T) {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	file, err := writer.Create("agent/../escape")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte("bad")); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(buffer.Bytes()), int64(buffer.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if err = ExtractPrefix(&Archive{Reader: reader}, "agent", t.TempDir()); err == nil {
		t.Fatal("traversal accepted")
	}
}

// TestCachedRuntimeRejectsInjectedModules protects the cache reuse path, not only initial extraction.
func TestCachedRuntimeRejectsInjectedModules(t *testing.T) {
	root := t.TempDir()
	pack := filepath.Join(root, "pack")
	cache := filepath.Join(root, "cache")
	m := fixturePack(t, pack, filepath.Join(root, "store"))
	tree, err := Materialize(pack, cache, m)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, tree, "packages/injected.py", []byte("untrusted"), 0600)
	if _, err := Materialize(pack, cache, m); err == nil || !strings.Contains(err.Error(), "unmanifested") {
		t.Fatalf("injected module accepted: %v", err)
	}
}

// TestVerifiedCopyFallbackPublishesCompleteBytes exercises the no-hardlink path independently of the host filesystem.
func TestVerifiedCopyFallbackPublishesCompleteBytes(t *testing.T) {
	root := t.TempDir()
	m := fixturePack(t, filepath.Join(root, "pack"), filepath.Join(root, "store"))
	f := m.Files[0]
	source := filepath.Join(root, "store", f.Object)
	destination := filepath.Join(root, "copied")
	if err := copyExclusive(source, destination, f); err != nil {
		t.Fatal(err)
	}
	if err := VerifyObject(destination, f); err != nil {
		t.Fatal(err)
	}
	if err := copyExclusive(source, destination, f); err != nil {
		t.Fatal(err)
	}
}

// TestScanTreeHeadlessPruning verifies headless pruning strips desktop and test bloat while retaining metadata.
func TestScanTreeHeadlessPruning(t *testing.T) {
	if _, err := ParsePruneProfile("invalid"); err == nil {
		t.Fatal("unsupported prune profile accepted")
	}
	source := filepath.Join(t.TempDir(), "runtime")
	keep := []string{
		"python/bin/python3",
		"python/lib/python3.14/os.py",
		"python/lib/python3.14/lib-dynload/_json.so",
		"python/lib/libpython3.14.dylib",
		"packages/harnest/__init__.py",
		"packages/harnest-0.4.0.dist-info/METADATA",
		"packages/harnest-0.4.0.dist-info/RECORD",
		"packages/botocore/data/endpoints.json",
		"packages/litellm/proxy/proxy_server.py",
		"packages/google/adk/cli/cli.py",
	}
	prune := []string{
		"python/lib/python3.14/test/test_os.py",
		"python/lib/python3.14/idlelib/idle.py",
		"python/lib/python3.14/tkinter/__init__.py",
		"python/lib/python3.14/turtledemo/demo.py",
		"python/lib/python3.14/turtle.py",
		"python/lib/python3.14/ensurepip/__init__.py",
		"python/lib/libtcl8.6.dylib",
		"python/lib/tcl8.6/init.tcl",
		"python/lib/tk8.6/tk.tcl",
		"python/lib/python3.14/lib-dynload/_tkinter.cpython-314.so",
		"python/include/python3.14/Python.h",
		"python/Include/Python.h",
		"python/libs/python314.lib",
		"python/share/man/man1/python3.1",
		"python/share/doc/README",
		"python/tcl/init.tcl",
		"python/DLLs/_tkinter.pyd",
		"python/DLLs/tcl86t.dll",
		"python/DLLs/tk86t.dll",
		"python/lib/libpython3.14.a",
		"python/lib/pkgconfig/python3.pc",
		"python/lib/python3.14/__pycache__/os.cpython-314.pyc",
		"python/lib/python3.14/os.pyc",
		"packages/google/adk/cli/browser/index.html",
		"packages/litellm/proxy/_experimental/out/bundle.js",
		"packages/litellm/proxy/swagger/swagger-ui.js",
		"packages/litellm/proxy/_lazy_openapi_snapshot.json",
		"packages/botocore/data/s3/2006-03-01/service-2.json",
		"packages/httpx/tests/test_client.py",
		"packages/urllib3/test/test_pool.py",
		"packages/pkg/.pytest_cache/state",
		"packages/pkg/.mypy_cache/state",
		"packages/pkg/.ruff_cache/state",
	}
	for _, rel := range append(append([]string{}, keep...), prune...) {
		writeFixture(t, source, rel, []byte("data:"+rel), 0644)
	}
	store := filepath.Join(t.TempDir(), "store")
	full, err := ScanTree(source, "", store)
	if err != nil {
		t.Fatal(err)
	}
	fullPaths := scannedPathSet(full)
	if !fullPaths["python/lib/python3.14/tkinter/__init__.py"] || !fullPaths["packages/httpx/tests/test_client.py"] {
		t.Fatal("default ScanTree pruned files unexpectedly")
	}
	pruned, err := ScanTreeWithOptions(source, "", store, ScanOptions{Prune: PruneHeadless})
	if err != nil {
		t.Fatal(err)
	}
	prunedPaths := scannedPathSet(pruned)
	assertPruneOutcome(t, prunedPaths, keep, prune)
}

// scannedPathSet indexes scanned files by normalized manifest path for test assertions.
func scannedPathSet(files []File) map[string]bool {
	paths := make(map[string]bool, len(files))
	for _, file := range files {
		paths[file.Path] = true
	}
	return paths
}

// assertPruneOutcome verifies every required runtime file survived and every bloat path was excluded.
func assertPruneOutcome(t *testing.T, actual map[string]bool, keep, prune []string) {
	t.Helper()
	for _, path := range keep {
		if !actual[path] {
			t.Errorf("headless prune removed required path %q", path)
		}
	}
	for _, path := range prune {
		if actual[path] {
			t.Errorf("headless prune kept bloat path %q", path)
		}
	}
}

// TestWriteNativeExecutable verifies native Go executable payloads round-trip cleanly with or without embedded runtime files.
func TestWriteNativeExecutable(t *testing.T) {
	artifact := filepath.Join(t.TempDir(), "artifact")
	writeFixture(t, artifact, "agent-ir.json", []byte(`{"apiVersion":"harnest.dev/ir/v1"}`), 0644)
	launcher := []byte("#!/bin/sh\necho launcher\n")

	assertPlainNativeExecutable(t, launcher, artifact)
	assertEmbeddedNativeExecutable(t, launcher, artifact)
}

// assertPlainNativeExecutable checks zero-Python native packaging preserves NativeGo without a runtime/ tree.
func assertPlainNativeExecutable(t *testing.T, launcher []byte, artifact string) {
	t.Helper()
	plainOut := filepath.Join(t.TempDir(), "native-agent")
	if err := WriteNativeExecutable(plainOut, launcher, artifact, "", "", map[string]string{"FOO": "bar"}); err != nil {
		t.Fatalf("WriteNativeExecutable plain: %v", err)
	}
	arc, meta, err := ReadExecutable(plainOut)
	if err != nil {
		t.Fatalf("ReadExecutable plain: %v", err)
	}
	defer arc.Close()
	if !meta.NativeGo || meta.Embedded || meta.Environment["FOO"] != "bar" {
		t.Fatalf("unexpected plain metadata: %+v", meta)
	}
	extracted := filepath.Join(t.TempDir(), "extract-plain")
	if err := ExtractPrefix(arc, "agent", extracted); err != nil {
		t.Fatalf("ExtractPrefix agent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extracted, "agent-ir.json")); err != nil {
		t.Fatalf("missing extracted agent-ir.json: %v", err)
	}
}

// assertEmbeddedNativeExecutable checks hybrid native packaging retains custom digest and runtime/ tree.
func assertEmbeddedNativeExecutable(t *testing.T, launcher []byte, artifact string) {
	t.Helper()
	rtDir := filepath.Join(t.TempDir(), "rt")
	writeFixture(t, rtDir, "python/bin/python3", []byte("py"), 0755)
	embedOut := filepath.Join(t.TempDir(), "native-embed")
	digest := strings.Repeat("a", 64)
	if err := WriteNativeExecutable(embedOut, launcher, artifact, rtDir, digest, nil); err != nil {
		t.Fatalf("WriteNativeExecutable embedded: %v", err)
	}
	arc, meta, err := ReadExecutable(embedOut)
	if err != nil {
		t.Fatalf("ReadExecutable embedded: %v", err)
	}
	defer arc.Close()
	if !meta.NativeGo || !meta.Embedded || meta.Runtime.Digest != digest {
		t.Fatalf("unexpected embedded metadata: %+v", meta)
	}
}
