// Companion wheels tie the official Python adapters to the exact SDK build shipped by the CLI.
package runtimewheel

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// FromPath resolves a contributor's release wheel using only its declared siblings.
func FromPath(filename string) (Artifact, error) {
	directory := os.DirFS(filepath.Dir(filename))
	return loadArtifact(directory, filepath.Base(filename))
}

// loadArtifact checks the release manifest before exposing files to the package resolver.
func loadArtifact(directory fs.FS, name string) (Artifact, error) {
	contents, err := fs.ReadFile(directory, name)
	if err != nil {
		return Artifact{}, fmt.Errorf("read Harnest wheel: %w", err)
	}
	sdk := Artifact{Name: name, Contents: contents}
	manifest, err := adapterManifest(contents)
	if err != nil {
		return Artifact{}, err
	}
	for filename, digest := range manifest {
		adapter, err := readAdapter(directory, filename, digest)
		if err != nil {
			return Artifact{}, err
		}
		sdk.Adapters = append(sdk.Adapters, adapter)
	}
	return sdk, nil
}

// adapterManifest allows older standalone wheels without a release manifest.
func adapterManifest(contents []byte) (map[string]string, error) {
	archive, err := zip.NewReader(bytes.NewReader(contents), int64(len(contents)))
	if err != nil {
		return nil, fmt.Errorf("inspect Harnest wheel: %w", err)
	}
	for _, file := range archive.File {
		if file.Name != "harnest/frameworks/wheels.json" {
			continue
		}
		stream, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		var manifest map[string]string
		if err := json.NewDecoder(stream).Decode(&manifest); err != nil {
			return nil, fmt.Errorf("read adapter wheel manifest: %w", err)
		}
		return manifest, nil
	}
	return nil, nil
}

// readAdapter limits local resolution to same-directory, hash-matched distribution files.
func readAdapter(directory fs.FS, name, digest string) (Artifact, error) {
	if path.Base(name) != name || strings.ContainsAny(name, "\\:") || !strings.HasPrefix(name, "harnest_") || !strings.HasSuffix(name, ".whl") {
		return Artifact{}, fmt.Errorf("invalid adapter wheel name %q", name)
	}
	data, err := fs.ReadFile(directory, name)
	if err != nil {
		return Artifact{}, fmt.Errorf("read adapter wheel: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return Artifact{}, fmt.Errorf("adapter wheel %s does not match SDK manifest", name)
	}
	return Artifact{Name: name, Contents: data}, nil
}
