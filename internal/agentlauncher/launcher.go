// Package agentlauncher supplies the native agent launcher and offline Go build inputs.
package agentlauncher

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
)

// embeddedInputs opens only the release asset compiled into this CLI.
func embeddedInputs() (*zip.Reader, error) {
	if len(embeddedLauncher) == 0 {
		return nil, fmt.Errorf("agent launcher missing; use a release build or build from the source checkout")
	}
	return zip.NewReader(bytes.NewReader(embeddedLauncher), int64(len(embeddedLauncher)))
}

// Embedded returns the release-matched Python pack launcher without staging the native compiler.
func Embedded() ([]byte, error) {
	inputs, err := embeddedInputs()
	if err != nil {
		return nil, err
	}
	return fs.ReadFile(inputs, "pack")
}
