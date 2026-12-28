// Package unitscaffold embeds multi-language unit, folder-guide, and project-manifest templates used by `harnest init` and `harnest add`.
package unitscaffold

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"text/template"
)

//go:embed all:files
var embedded embed.FS

const templateSuffix = ".tmpl"

var (
	templates = template.New("unitscaffold").Option("missingkey=error").Funcs(template.FuncMap{
		// quote writes a double-quoted string literal matching Go's %q formatting.
		"quote": strconv.Quote,
		// words turns snake_case into spaced words for comments and docstrings.
		"words": func(name string) string { return strings.ReplaceAll(name, "_", " ") },
		// pascal turns snake_case into the exported Go identifier declared by a unit file.
		"pascal": pascal,
	})
)

// init parses every embedded unit and manifest template so missing or malformed assets fail immediately.
func init() {
	err := fs.WalkDir(embedded, "files", func(name string, entry fs.DirEntry, err error) error {
		// Propagate filesystem traversal errors immediately.
		if err != nil {
			return err
		}
		// Skip directories and non-template clutter such as hidden OS metadata files.
		if entry.IsDir() || strings.HasPrefix(path.Base(name), ".") {
			return nil
		}
		relative := strings.TrimPrefix(name, "files/")
		// Parse only Go text/template assets into the shared template set.
		if !strings.HasSuffix(relative, templateSuffix) {
			return nil
		}
		data, err := embedded.ReadFile(name)
		// Fail startup if an embedded template cannot be read.
		if err != nil {
			return err
		}
		// Normalize CRLF endings so Windows checkouts render identical scaffolds.
		source := strings.ReplaceAll(string(data), "\r", "")
		_, err = templates.New(relative).Parse(source)
		return err
	})
	// Fail fast when embedded template loading or parsing fails.
	if err != nil {
		panic(fmt.Sprintf("load embedded unit templates: %v", err))
	}
}

// pascal maps a snake_case unit name to its exported Go identifier (refund_order -> RefundOrder).
func pascal(name string) string {
	var output strings.Builder
	for _, part := range strings.Split(name, "_") {
		// Skip empty segments from repeated underscores before capitalizing.
		if part != "" {
			output.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return output.String()
}

// Render fills a template under files/ with data, panicking on missing keys or unknown names.
func Render(name string, data map[string]any) string {
	// Reject non-template names so callers do not silently pass stale paths.
	if path.Ext(name) != templateSuffix {
		panic(fmt.Sprintf("unitscaffold: %q is not a template", name))
	}
	var output strings.Builder
	// Surface template execution errors loudly during tests and CLI generation.
	if err := templates.ExecuteTemplate(&output, name, data); err != nil {
		panic(fmt.Sprintf("unitscaffold: render %s: %v", name, err))
	}
	return output.String()
}
