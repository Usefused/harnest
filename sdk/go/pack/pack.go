// Package pack provides pure-Go authoring primitives for Fused Harnest company packs (`pack.go`).
package pack

import (
	"fmt"
	"io"
	"strings"
)

// WritePolicy controls whether an operation fills missing content or updates pack-owned content.
type WritePolicy string

const (
	// IfMissing skips writing when the target file or YAML key already exists.
	IfMissing WritePolicy = "if_missing"
	// Managed updates the target file or YAML key only when ownership digest matches.
	Managed WritePolicy = "managed"
)

// OptionSpec describes one typed --option key accepted during `init` or `upgrade`.
type OptionSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Choices     []string `json:"choices,omitempty"`
}

// Config configures a Go-authored Harnest pack's schema version, templates, skills, packages, and options.
type Config struct {
	SchemaVersion int
	TemplatesDir  string
	Skills        []string
	Packages      []string
	Options       []OptionSpec
}

// InitFunc returns the declarative ChangePlan applied when initializing a new agent project.
type InitFunc func(ctx *Context) (*ChangePlan, error)

// MigrationFunc returns the declarative ChangePlan upgrading a project between two schema versions.
type MigrationFunc func(ctx *Context) (*ChangePlan, error)

// CommandFunc implements a company CLI subcommand exposed on a stamped branded binary or `harnest pack run`.
type CommandFunc func(ctx *CommandContext) error

type migrationEntry struct {
	from int
	to   int
	fn   MigrationFunc
}

type commandEntry struct {
	name string
	help string
	fn   CommandFunc
}

// Pack defines a company pack's lifecycle hooks (Initialize, Migration), custom CLI commands, skills, and packages.
type Pack struct {
	schemaVersion int
	templatesDir  string
	skills        []string
	packages      []string
	options       []OptionSpec
	initFn        InitFunc
	migrations    []migrationEntry
	commands      []commandEntry
}

// New constructs a Pack definition with optional schema version, templates folder, skills, packages, and options.
func New(cfg Config) *Pack {
	schema := cfg.SchemaVersion
	// Default schemaVersion to 1 when omitted so single-version packs participate in lock tracking.
	if schema <= 0 {
		schema = 1
	}
	return &Pack{
		schemaVersion: schema,
		templatesDir:  strings.TrimSpace(cfg.TemplatesDir),
		skills:        append([]string(nil), cfg.Skills...),
		packages:      append([]string(nil), cfg.Packages...),
		options:       append([]OptionSpec(nil), cfg.Options...),
	}
}

// Initialize registers the hook executed when initializing a new agent project with this pack.
func (p *Pack) Initialize(fn InitFunc) *Pack {
	p.initFn = fn
	return p
}

// Migration registers a version upgrade hook migrating an agent project from fromVersion to toVersion.
func (p *Pack) Migration(fromVersion, toVersion int, fn MigrationFunc) *Pack {
	p.migrations = append(p.migrations, migrationEntry{from: fromVersion, to: toVersion, fn: fn})
	return p
}

// Command registers a company-specific subcommand exposed via `harnest pack run` and stamped branded binaries.
func (p *Pack) Command(name, help string, fn CommandFunc) *Pack {
	p.commands = append(p.commands, commandEntry{name: strings.TrimSpace(name), help: strings.TrimSpace(help), fn: fn})
	return p
}

// AddSkills appends pack-relative coding-IDE skill directories to merge into `skills show|install`.
func (p *Pack) AddSkills(paths ...string) *Pack {
	for _, raw := range paths {
		cleaned := strings.TrimSpace(raw)
		if cleaned != "" && !containsString(p.skills, cleaned) {
			p.skills = append(p.skills, cleaned)
		}
	}
	return p
}

// AddPackages appends PEP 508 requirements or pack-relative wheel/directory paths to enforce in Python apps.
func (p *Pack) AddPackages(specs ...string) *Pack {
	for _, raw := range specs {
		cleaned := strings.TrimSpace(raw)
		if cleaned != "" && !containsString(p.packages, cleaned) {
			p.packages = append(p.packages, cleaned)
		}
	}
	return p
}

// Context carries validated options and declarative operation builders into Initialize and Migration hooks.
type Context struct {
	AgentName string
	PackDir   string
	Options   map[string]string
	files     *FilesBuilder
	yaml      *YAMLBuilder
}

// Option returns the resolved option value for name, or empty string when unset.
func (c *Context) Option(name string) string {
	if c == nil || c.Options == nil {
		return ""
	}
	return c.Options[name]
}

// Files returns the declarative file operation builder bound to this context.
func (c *Context) Files() *FilesBuilder {
	if c.files == nil {
		c.files = &FilesBuilder{}
	}
	return c.files
}

// YAML returns the declarative YAML key operation builder bound to this context.
func (c *Context) YAML() *YAMLBuilder {
	if c.yaml == nil {
		c.yaml = &YAMLBuilder{}
	}
	return c.yaml
}

// CommandContext provides arguments, directories, and standard streams to a registered Pack command.
type CommandContext struct {
	Args    []string
	PackDir string
	WorkDir string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
}

// containsString reports whether target appears inside list.
func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// resolveOptions validates caller options against OptionSpec definitions and applies declared defaults.
func (p *Pack) resolveOptions(raw map[string]string) (map[string]string, error) {
	resolved := make(map[string]string, len(raw)+len(p.options))
	for k, v := range raw {
		resolved[k] = v
	}
	for _, spec := range p.options {
		val, ok := resolved[spec.Name]
		// Apply default value when the caller omitted the option.
		if (!ok || val == "") && spec.Default != "" {
			val = spec.Default
			resolved[spec.Name] = val
			ok = true
		}
		if spec.Required && (!ok || strings.TrimSpace(val) == "") {
			return nil, fmt.Errorf("missing required option %q", spec.Name)
		}
		// Enforce declared enum choices whenever a non-empty value is supplied.
		if len(spec.Choices) > 0 && val != "" && !containsString(spec.Choices, val) {
			return nil, fmt.Errorf("option %q must be one of %v, got %q", spec.Name, spec.Choices, val)
		}
	}
	return resolved, nil
}
