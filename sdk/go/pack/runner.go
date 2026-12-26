// Package pack implements the CLI runner protocol used by Harnest to invoke compiled pack.go executables.
package pack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"text/template"
)

// Description is the JSON payload emitted by `--describe`.
type Description struct {
	SchemaVersion int             `json:"schemaVersion"`
	TemplatesDir  string          `json:"templatesDir,omitempty"`
	Options       []OptionSpec    `json:"options,omitempty"`
	Skills        []string        `json:"skills,omitempty"`
	Packages      []string        `json:"packages,omitempty"`
	HasInitialize bool            `json:"hasInitialize"`
	Migrations    []MigrationMeta `json:"migrations,omitempty"`
	Commands      []CommandMeta   `json:"commands,omitempty"`
}

// MigrationMeta describes one registered schema migration edge.
type MigrationMeta struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// CommandMeta describes one registered company subcommand.
type CommandMeta struct {
	Name string `json:"name"`
	Help string `json:"help,omitempty"`
}

// PlanRequest is the JSON input passed on stdin to `--plan-init` and `--plan-migrate`.
type PlanRequest struct {
	AgentName string            `json:"agentName"`
	PackDir   string            `json:"packDir"`
	Options   map[string]string `json:"options,omitempty"`
}

// PlanResponse is the JSON output emitted by `--plan-init` and `--plan-migrate`.
type PlanResponse struct {
	SchemaVersion int         `json:"schemaVersion"`
	Operations    []Operation `json:"operations"`
}

// Run executes p against process arguments and stdio, exiting with the command status code.
func Run(p *Pack) {
	os.Exit(Serve(p, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// Serve dispatches `--describe`, `--plan-init`, `--plan-migrate`, and `--run-command` cleanly for tests and binaries.
func Serve(p *Pack, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if p == nil || len(args) == 0 {
		fmt.Fprintln(stderr, "pack runner expects --describe, --plan-init, --plan-migrate, or --run-command")
		return 2
	}
	switch args[0] {
	case "--describe":
		return writeJSON(stdout, stderr, describePack(p))
	case "--plan-init":
		return runPlanInit(p, stdin, stdout, stderr)
	case "--plan-migrate":
		return runPlanMigrate(p, args[1:], stdin, stdout, stderr)
	case "--run-command":
		return runPackCommand(p, args[1:], stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown pack runner flag %q\n", args[0])
		return 2
	}
}

// describePack builds the inert JSON metadata description for p.
func describePack(p *Pack) Description {
	migrations := make([]MigrationMeta, 0, len(p.migrations))
	for _, m := range p.migrations {
		migrations = append(migrations, MigrationMeta{From: m.from, To: m.to})
	}
	commands := make([]CommandMeta, 0, len(p.commands))
	for _, c := range p.commands {
		commands = append(commands, CommandMeta{Name: c.name, Help: c.help})
	}
	return Description{
		SchemaVersion: p.schemaVersion,
		TemplatesDir:  p.templatesDir,
		Options:       p.options,
		Skills:        p.skills,
		Packages:      p.packages,
		HasInitialize: p.initFn != nil,
		Migrations:    migrations,
		Commands:      commands,
	}
}

// runPlanInit validates options, runs p.initFn, renders templates/static files, and emits PlanResponse.
func runPlanInit(p *Pack, stdin io.Reader, stdout, stderr io.Writer) int {
	if p.initFn == nil {
		return writeJSON(stdout, stderr, PlanResponse{SchemaVersion: p.schemaVersion})
	}
	var req PlanRequest
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		fmt.Fprintf(stderr, "decode plan request: %v\n", err)
		return 1
	}
	opts, err := p.resolveOptions(req.Options)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	ctx := &Context{AgentName: req.AgentName, PackDir: req.PackDir, Options: opts}
	plan, err := p.initFn(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "pack initialize failed: %v\n", err)
		return 1
	}
	ops, err := materializeOperations(p, ctx, plan)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return writeJSON(stdout, stderr, PlanResponse{SchemaVersion: p.schemaVersion, Operations: ops})
}

// runPlanMigrate finds the shortest registered migration chain from --from to --to and emits combined operations.
func runPlanMigrate(p *Pack, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fromVer, toVer, err := parseMigrationFlags(args)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	var req PlanRequest
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		fmt.Fprintf(stderr, "decode migration request: %v\n", err)
		return 1
	}
	path := findMigrationPath(p.migrations, fromVer, toVer)
	if len(path) == 0 && fromVer != toVer {
		fmt.Fprintf(stderr, "no migration path from schema %d to %d\n", fromVer, toVer)
		return 1
	}
	opts, err := p.resolveOptions(req.Options)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	ctx := &Context{AgentName: req.AgentName, PackDir: req.PackDir, Options: opts}
	var combined []Operation
	for _, step := range path {
		plan, err := step.fn(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "migration %d->%d failed: %v\n", step.from, step.to, err)
			return 1
		}
		ops, err := materializeOperations(p, ctx, plan)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		combined = append(combined, ops...)
	}
	return writeJSON(stdout, stderr, PlanResponse{SchemaVersion: toVer, Operations: combined})
}

// parseMigrationFlags extracts integer --from and --to schema versions.
func parseMigrationFlags(args []string) (int, int, error) {
	var fromVer, toVer int
	var hasFrom, hasTo bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--from":
			if i+1 >= len(args) {
				return 0, 0, fmt.Errorf("--from requires a version integer")
			}
			v, err := strconv.Atoi(args[i+1])
			if err != nil {
				return 0, 0, fmt.Errorf("invalid --from %q: %w", args[i+1], err)
			}
			fromVer, hasFrom = v, true
			i++
		case "--to":
			if i+1 >= len(args) {
				return 0, 0, fmt.Errorf("--to requires a version integer")
			}
			v, err := strconv.Atoi(args[i+1])
			if err != nil {
				return 0, 0, fmt.Errorf("invalid --to %q: %w", args[i+1], err)
			}
			toVer, hasTo = v, true
			i++
		}
	}
	if !hasFrom || !hasTo {
		return 0, 0, fmt.Errorf("--plan-migrate requires --from and --to")
	}
	return fromVer, toVer, nil
}

// findMigrationPath computes the shortest ordered migration sequence from start to target using BFS.
func findMigrationPath(edges []migrationEntry, start, target int) []migrationEntry {
	if start == target {
		return nil
	}
	type node struct {
		ver  int
		path []migrationEntry
	}
	queue := []node{{ver: start}}
	visited := map[int]bool{start: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range edges {
			if e.from != cur.ver || visited[e.to] {
				continue
			}
			nextPath := append(append([]migrationEntry(nil), cur.path...), e)
			if e.to == target {
				return nextPath
			}
			visited[e.to] = true
			queue = append(queue, node{ver: e.to, path: nextPath})
		}
	}
	return nil
}

// materializeOperations expands from_template and from_file into concrete write_text payloads inside PackDir.
func materializeOperations(p *Pack, ctx *Context, plan *ChangePlan) ([]Operation, error) {
	if plan == nil {
		return nil, nil
	}
	out := make([]Operation, 0, len(plan.Operations))
	for _, op := range plan.Operations {
		switch op.Kind {
		case "from_template":
			rendered, err := renderPackTemplate(p, ctx, op.Template)
			if err != nil {
				return nil, err
			}
			op.Kind = "write_text"
			op.Content = rendered
			op.Template = ""
		case "from_file":
			raw, err := os.ReadFile(filepath.Join(ctx.PackDir, filepath.FromSlash(op.SourcePath)))
			if err != nil {
				return nil, fmt.Errorf("read pack file %q: %w", op.SourcePath, err)
			}
			op.Kind = "write_text"
			op.Content = string(raw)
			op.SourcePath = ""
		}
		out = append(out, op)
	}
	return out, nil
}

// renderPackTemplate executes a Go text/template with both direct option keys and .AgentName/.Options.
func renderPackTemplate(p *Pack, ctx *Context, rel string) (string, error) {
	tplRoot := ctx.PackDir
	if p.templatesDir != "" {
		tplRoot = filepath.Join(ctx.PackDir, filepath.FromSlash(p.templatesDir))
	}
	raw, err := os.ReadFile(filepath.Join(tplRoot, filepath.FromSlash(rel)))
	if err != nil {
		return "", fmt.Errorf("read template %q: %w", rel, err)
	}
	tpl, err := template.New(rel).Option("missingkey=zero").Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parse template %q: %w", rel, err)
	}
	// Expose option keys at top level alongside AgentName and Options for ergonomic templates.
	data := make(map[string]any, len(ctx.Options)+2)
	for k, v := range ctx.Options {
		data[k] = v
	}
	data["AgentName"] = ctx.AgentName
	data["Options"] = ctx.Options
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render template %q: %w", rel, err)
	}
	return buf.String(), nil
}

// runPackCommand locates and invokes a registered company command.
func runPackCommand(p *Pack, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "--run-command requires a command name")
		return 2
	}
	name := args[0]
	cmdArgs := args[1:]
	// Strip an optional "--" separator inserted by CLI dispatchers.
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	cwd, _ := os.Getwd()
	for _, cmd := range p.commands {
		if cmd.name != name {
			continue
		}
		err := cmd.fn(&CommandContext{
			Args:    cmdArgs,
			PackDir: os.Getenv("HARNEST_PACK_DIR"),
			WorkDir: cwd,
			Stdin:   stdin,
			Stdout:  stdout,
			Stderr:  stderr,
		})
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stderr, "unknown pack command %q\n", name)
	return 2
}

// writeJSON encodes v as JSON to stdout and returns a POSIX exit code.
func writeJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "encode json: %v\n", err)
		return 1
	}
	return 0
}
