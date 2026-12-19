// Package sdkgo embeds the Fused Go unit library files for zero-Python compilation and editor sync.
package sdkgo

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed go.mod unit/ctx.go unit/deadline.go unit/errors.go unit/host.go unit/protocol.go unit/run.go unit/schema.go unit/unit.go
var files embed.FS

// ExtractTo writes the embedded Go unit SDK files (go.mod and unit/*.go) into dst.
func ExtractTo(dst string) error {
	return fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == "." {
			return os.MkdirAll(dst, 0755)
		}
		target := filepath.Join(dst, filepath.FromSlash(path))
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := files.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
}
