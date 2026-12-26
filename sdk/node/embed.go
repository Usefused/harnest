// Package sdknode embeds the Fused Node/TypeScript @harnest/unit library files for zero-Python bundling and editor sync.
package sdknode

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed package.json app.js decisions.js features.js fields.js index.js index.d.ts models.js models.d.ts portable.js portable.d.ts protocol.js runtime.js schema.js sidecar.js
var files embed.FS

// ExtractTo writes the embedded @harnest/unit library files into dst.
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
