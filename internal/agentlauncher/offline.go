// Package agentlauncher builds specialized launchers offline with the release's Go compiler, linker and target archives.
package agentlauncher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

const (
	featurePackage = "harnest.dev/harnest/internal/nativefeatures"
	mainPackage    = "harnest.dev/harnest/cmd/harnest-agent"
)

// releasePackage is a target archive or a package whose sources must see the agent's feature constants.
type releasePackage struct {
	Path, Object, Module string
	Files, Imports       []string
}

type offlineBuild struct {
	dir      string
	inputs   fs.FS
	plan     Plan
	packages []releasePackage
	needed   map[string]bool
}

// buildOffline isolates all intermediate files and never compiles or executes agent input.
func buildOffline(ctx context.Context, inputs fs.FS, plan Plan) ([]byte, error) {
	data, err := fs.ReadFile(inputs, "packages.json")
	if err != nil {
		return nil, err
	}
	b := offlineBuild{inputs: inputs, plan: plan, needed: map[string]bool{mainPackage: true, "runtime": true}}
	if err = json.Unmarshal(data, &b.packages); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "harnest-link-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	b.dir = dir
	if err = b.prepare(); err != nil {
		return nil, fmt.Errorf("prepare native launcher: %w", err)
	}
	return b.link(ctx)
}

// prepare follows the target dependency graph backwards so unused archives stay compressed.
func (b *offlineBuild) prepare() error {
	for _, tool := range []string{"compile", "link"} {
		if err := b.extract(toolName(tool), 0700); err != nil {
			return err
		}
	}
	for i := len(b.packages) - 1; i >= 0; i-- {
		pkg := &b.packages[i]
		if !b.needed[pkg.Path] {
			continue
		}
		if err := b.stagePackage(pkg); err != nil {
			return fmt.Errorf("%s: %w", pkg.Path, err)
		}
		for _, imp := range pkg.Imports {
			b.needed[imp] = true
		}
	}
	return b.writeConfig()
}

// stagePackage re-evaluates only Harnest constraints. Go already selected OS and architecture files at release time.
func (b *offlineBuild) stagePackage(pkg *releasePackage) error {
	if len(pkg.Files) == 0 {
		return b.extract(pkg.Object, 0600)
	}
	if pkg.Path == featurePackage {
		pkg.Files = []string{"features.go"}
		return os.WriteFile(filepath.Join(b.dir, "features.go"), b.plan.source(), 0600)
	}
	var selected []string
	for _, name := range pkg.Files {
		data, err := fs.ReadFile(b.inputs, name)
		if err != nil {
			return err
		}
		keep, err := b.selectFile(data)
		if err != nil {
			return err
		}
		if !keep {
			continue
		}
		if err := b.addSource(pkg, name, data); err != nil {
			return err
		}
		selected = append(selected, name)
	}
	pkg.Files = selected
	return nil
}

// selectFile shares the same build tags as contributor builds without accepting flags from the agent.
func (b *offlineBuild) selectFile(data []byte) (bool, error) {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.Contains(first, []byte("harnest_")) || !constraint.IsGoBuild(string(first)) {
		return true, nil
	}
	expr, err := constraint.Parse(string(first))
	if err != nil {
		return false, err
	}
	return expr.Eval(func(tag string) bool { return tag == "harnest_slim" || b.plan[strings.TrimPrefix(tag, "harnest_")] }), nil
}

// addSource records the selected imports so the linker inventory reflects the actual code.
func (b *offlineBuild) addSource(pkg *releasePackage, name string, data []byte) error {
	file, err := parser.ParseFile(token.NewFileSet(), name, data, parser.ImportsOnly)
	if err != nil {
		return err
	}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return err
		}
		pkg.Imports = append(pkg.Imports, path)
	}
	target := filepath.Join(b.dir, name)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0600)
}

// extract streams a single trusted release entry to avoid buffering the entire toolchain.
func (b *offlineBuild) extract(name string, mode fs.FileMode) error {
	in, err := b.inputs.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(b.dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// writeConfig retains Go module provenance for dependency audits of the final executable.
func (b *offlineBuild) writeConfig() error {
	var cfg strings.Builder
	var deps []string
	for _, pkg := range b.packages {
		if !b.needed[pkg.Path] {
			continue
		}
		fmt.Fprintf(&cfg, "packagefile %s=%s\n", pkg.Path, pkg.Object)
		if pkg.Module != "" {
			deps = append(deps, pkg.Module)
		}
	}
	if err := os.WriteFile(filepath.Join(b.dir, "imports"), []byte(cfg.String()), 0600); err != nil {
		return err
	}
	slices.Sort(deps)
	var info strings.Builder
	fmt.Fprintf(&info, "path\t%s\nmod\tharnest.dev/harnest\t(devel)\t\n", mainPackage)
	for _, dep := range slices.Compact(deps) {
		fmt.Fprintf(&info, "dep\t%s\n", dep)
	}
	fmt.Fprintf(&info, "build\tCGO_ENABLED=0\nbuild\tGOOS=%s\nbuild\tGOARCH=%s\n", runtime.GOOS, runtime.GOARCH)
	// The Go linker expects cmd/go's 16-byte modinfo sentinels around the text.
	fmt.Fprintf(&cfg, "modinfo %q\n", "\x30\x77\xaf\x0c\x92\x74\x08\x02\x41\xe1\xc1\x07\xe6\xd6\x18\xe6"+info.String()+"\xf9\x32\x43\x31\x86\x18\x20\x72\x00\x82\x42\x10\x41\x16\xd8\xf2")
	return os.WriteFile(filepath.Join(b.dir, "linkcfg"), []byte(cfg.String()), 0600)
}

// link compiles in Go's dependency order, using the same export data for all downstream packages.
func (b *offlineBuild) link(ctx context.Context) ([]byte, error) {
	var main string
	for _, pkg := range b.packages {
		if !b.needed[pkg.Path] || len(pkg.Files) == 0 {
			continue
		}
		path := pkg.Path
		if path == mainPackage {
			main = pkg.Object
			path = "main"
		}
		args := []string{"-pack", "-p", path, "-importcfg", "imports", "-trimpath", b.dir + "=>.", "-o", pkg.Object}
		if err := b.run(ctx, "compile", append(args, pkg.Files...)...); err != nil {
			return nil, err
		}
	}
	if main == "" {
		return nil, fmt.Errorf("release inputs missing native launcher")
	}
	if err := b.run(ctx, "link", "-s", "-w", "-importcfg", "linkcfg", "-o", "launcher", main); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(b.dir, "launcher"))
}

// toolName returns the release tool filename for the running platform.
func toolName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// run uses absolute paths and ignores ambient build settings that could change the target ABI.
func (b *offlineBuild) run(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(b.dir, toolName(tool)), args...)
	cmd.Dir = b.dir
	cmd.Env = []string{"GOOS=" + runtime.GOOS, "GOARCH=" + runtime.GOARCH, "GOROOT=" + b.dir, "TMPDIR=" + b.dir, "TEMP=" + b.dir}
	if data, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("native launcher %s: %w: %s", tool, err, data)
	}
	return nil
}
