// Release wheel tests verify SDK and adapter identity before installation.
package runtimewheel

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

func TestArtifactFromFSRequiresExactlyOneWheel(t *testing.T) {
	tests := []struct {
		name  string
		files fstest.MapFS
		want  string
	}{
		{name: "missing", files: fstest.MapFS{"assets/README.txt": {}}, want: "found 0"},
		{name: "multiple", files: fstest.MapFS{
			"assets/one.whl": {}, "assets/two.whl": {},
		}, want: "found 2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := artifactFromFS(test.files)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got error %v, want %q", err, test.want)
			}
		})
	}
}

func TestMetadataVersionReadsWheelDistributionMetadata(t *testing.T) {
	version, err := metadataVersion(testWheel(t, "0.1.2"))
	if err != nil {
		t.Fatal(err)
	}
	if version != "0.1.2" {
		t.Fatalf("got version %q", version)
	}
}

func TestArtifactForVersionRejectsCLIMismatch(t *testing.T) {
	files := fstest.MapFS{
		"assets/harnest-0.1.2-py3-none-any.whl": {
			Data: testWheel(t, "0.1.2"),
		},
	}
	artifact, err := artifactForVersion(files, "v0.1.2")
	if err != nil || artifact.Name != "harnest-0.1.2-py3-none-any.whl" {
		t.Fatalf("matching artifact = %#v, %v", artifact, err)
	}
	_, err = artifactForVersion(files, "0.1.3")
	if err == nil || !strings.Contains(err.Error(), "does not match CLI version") {
		t.Fatalf("got mismatch error %v", err)
	}
}

// TestDevelopmentBuildDiagnostics covers both source and release-prepared assets.
func TestDevelopmentBuildDiagnostics(t *testing.T) {
	// Release tooling may leave an ignored wheel in the checkout. Use explicit
	// asset fixtures so building a release cannot change the unit-test contract.
	tests := []struct {
		name  string
		files fstest.MapFS
		want  string
	}{
		{
			name:  "source checkout",
			files: fstest.MapFS{"assets/README.txt": {}},
			want:  "release binary must contain exactly one Harnest wheel; found 0",
		},
		{
			name: "release prepared checkout",
			files: fstest.MapFS{
				"assets/harnest-0.1.2-py3-none-any.whl": {Data: testWheel(t, "0.1.2")},
			},
			want: "embedded Harnest wheel version 0.1.2 does not match CLI version dev",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := artifactForVersion(test.files, "dev")
			if err == nil || err.Error() != test.want {
				t.Fatalf("got error %v, want %q", err, test.want)
			}
		})
	}
}

// TestReleaseAdapters checks both integrity and version validation before exposing local wheels.
func TestReleaseAdapters(t *testing.T) {
	const name = "harnest_example-0.1.2-py3-none-any.whl"
	for _, test := range []struct{ version, want string }{
		{"0.1.2", ""}, {"0.1.3", "does not match CLI version"},
	} {
		data := testWheel(t, test.version)
		manifest := fmt.Sprintf(`{"%s":"%x"}`, name, sha256.Sum256(data))
		files := fstest.MapFS{
			"assets/harnest-0.1.2-py3-none-any.whl": {Data: testWheel(t, "0.1.2", manifest)},
			"assets/" + name:                        {Data: data},
		}
		artifact, err := artifactForVersion(files, "0.1.2")
		if test.want != "" {
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("unexpected adapter validation error: %v", err)
			}
			continue
		}
		if err != nil || len(artifact.Adapters) != 1 || artifact.Adapters[0].Name != name {
			t.Fatalf("matching adapter missing: %v", err)
		}
		files["assets/"+name].Data = []byte("replaced")
		if _, err := artifactForVersion(files, "0.1.2"); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Fatalf("expected manifest mismatch, got %v", err)
		}
	}
}

// testWheel builds an in-memory release fixture with an optional adapter manifest.
func testWheel(t *testing.T, version string, manifest ...string) []byte {
	t.Helper()
	var contents bytes.Buffer
	writer := zip.NewWriter(&contents)
	metadata, err := writer.Create("harnest-" + version + ".dist-info/METADATA")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metadata.Write([]byte("Metadata-Version: 2.4\nName: harnest\nVersion: " + version + "\n")); err != nil {
		t.Fatal(err)
	}
	if len(manifest) > 0 {
		file, err := writer.Create("harnest/frameworks/wheels.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(manifest[0])); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return contents.Bytes()
}
