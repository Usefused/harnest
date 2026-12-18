// Loads and validates an agent bundle's config.yaml and deployment plans.

package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/frameworks"
)

var (
	agentNamePattern                = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	adkAgentNamePattern             = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	pythonPattern                   = regexp.MustCompile(`^3\.(?:11|12|13|14)$`)
	entrypointPattern               = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*):([A-Za-z_][A-Za-z0-9_]*)$`)
	environmentNamePattern          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretEnvironmentNamePattern    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	compiledExtensionVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
)

func DecodePlan(reader io.Reader) (DeploymentPlan, error) {
	if reader == nil {
		return DeploymentPlan{}, fmt.Errorf("decode deployment plan: reader is nil")
	}
	var plan DeploymentPlan
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return DeploymentPlan{}, fmt.Errorf("decode deployment plan: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return DeploymentPlan{}, fmt.Errorf("decode deployment plan: multiple JSON values are not allowed")
		}
		return DeploymentPlan{}, fmt.Errorf("decode deployment plan: trailing data: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return DeploymentPlan{}, err
	}
	return plan, nil
}

func (p DeploymentPlan) Validate() error {
	if p.APIVersion != APIVersion || p.Kind != "DeploymentPlan" {
		return fmt.Errorf("unsupported deployment plan %q/%q", p.APIVersion, p.Kind)
	}
	if strings.TrimSpace(p.ProjectRoot) == "" {
		return fmt.Errorf("deployment plan projectRoot is required")
	}
	if p.Parallelism < 1 {
		return fmt.Errorf("deployment plan parallelism must be at least 1")
	}
	if len(p.Sources) == 0 {
		return fmt.Errorf("deployment plan requires at least one source")
	}
	for sourceIndex, source := range p.Sources {
		if err := validatePlanSource(sourceIndex, source); err != nil {
			return err
		}
	}
	return nil
}

func validatePlanSource(index int, source AgentSource) error {
	if strings.TrimSpace(source.Root) == "" {
		return fmt.Errorf("deployment plan source %d root is required", index)
	}
	for _, patterns := range [][]string{source.Include, source.Exclude} {
		if err := validateSourcePatterns(index, patterns); err != nil {
			return err
		}
	}
	return nil
}

func validateSourcePatterns(index int, patterns []string) error {
	for _, pattern := range patterns {
		if pattern == "" {
			return fmt.Errorf("deployment plan source %d contains an empty pattern", index)
		}
		if filepath.Base(pattern) != pattern {
			return fmt.Errorf("deployment plan source %d pattern %q must match a direct child name", index, pattern)
		}
		if _, err := filepath.Match(pattern, "agent"); err != nil {
			return fmt.Errorf("deployment plan source %d has invalid pattern %q: %w", index, pattern, err)
		}
	}
	return nil
}

// LoadBundle reads, defaults, and validates an agent directory into a Bundle.
func LoadBundle(directory string) (Bundle, error) {
	directory, err := resolveBundleDirectory(directory)
	if err != nil {
		return Bundle{}, err
	}
	configPath, cardPath, err := requiredCoreBundlePaths(directory)
	if err != nil {
		return Bundle{}, err
	}
	if err := validateBundleResourceDirectories(directory); err != nil {
		return Bundle{}, err
	}

	var config AgentConfig
	if err := decodeYAMLFile(configPath, &config); err != nil {
		return Bundle{}, err
	}
	var card AgentCard
	if err := decodeYAMLFile(cardPath, &card); err != nil {
		return Bundle{}, err
	}
	instructionsPath, err := applyDefaultsAndValidateBundle(directory, &config, card)
	if err != nil {
		return Bundle{}, err
	}
	digest, err := digestDirectory(directory)
	if err != nil {
		return Bundle{}, err
	}
	return Bundle{
		Directory: directory, ConfigPath: configPath, CardPath: cardPath, InstructionsPath: instructionsPath,
		Config: config, Card: card, Digest: digest, LoadedAt: nowUTC(),
	}, nil
}

func resolveBundleDirectory(directory string) (string, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", fmt.Errorf("resolve agent directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve agent directory symlinks: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat agent directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("agent directory %s is not a directory", resolved)
	}
	return resolved, nil
}

// requiredCoreBundlePaths resolves config.yaml and agent-card.yaml required for all bundles.
func requiredCoreBundlePaths(directory string) (string, string, error) {
	config, err := requiredBundleFile(directory, "config.yaml")
	if err != nil {
		return "", "", err
	}
	card, err := requiredBundleFile(directory, "agent-card.yaml")
	return config, card, err
}

// resolveOptionalInstructions validates instructions.md when present and returns its path or empty string.
func resolveOptionalInstructions(directory string) (string, error) {
	candidate := filepath.Join(directory, "instructions.md")
	// Skip instructions.md check when absent in declarative agent.yaml bundles.
	if _, err := os.Lstat(candidate); os.IsNotExist(err) {
		return "", nil
	}
	path, err := requiredBundleFile(directory, "instructions.md")
	if err != nil {
		return "", err
	}
	if err := validateInstructions(path); err != nil {
		return "", err
	}
	return path, nil
}

func requiredBundleFile(directory, name string) (string, error) {
	resolved, err := containedRegularFile(directory, filepath.Join(directory, name))
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", name, err)
	}
	return resolved, nil
}

func validateInstructions(path string) error {
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read instructions.md: %w", err)
	}
	if !utf8.Valid(contents) {
		return fmt.Errorf("invalid instructions.md: content must be UTF-8")
	}
	if strings.TrimSpace(string(contents)) == "" {
		return fmt.Errorf("invalid instructions.md: content is empty")
	}
	return nil
}

// validateBundleResourceDirectories checks canonical and legacy roots before loading code.
func validateBundleResourceDirectories(directory string) error {
	legacy := filepath.Join(directory, "mcp_servers")
	// Fail closed on the removed mcp_servers/ layout before scanning active folders.
	if _, err := os.Lstat(legacy); err == nil {
		return fmt.Errorf("unsupported legacy MCP directory %s; use mcp", legacy)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect legacy MCP directory %s: %w", legacy, err)
	}
	if err := rejectLegacyDirectory(directory, "plugins", "agent-plugins/"); err != nil {
		return err
	}
	if err := rejectLegacyDirectory(directory, "evals", "tests/evals/"); err != nil {
		return err
	}
	for _, name := range []string{"lib", "tools", "tasks", "cron", "subagents", "mcp", "extensions", "lifecycle", "agent-plugins", "sandbox", "skills", "tests/evals"} {
		if err := validateOptionalBundleDirectory(directory, name); err != nil {
			return err
		}
	}
	return nil
}

// rejectLegacyDirectory prevents silently dropping resources or creating competing layouts.
func rejectLegacyDirectory(root, name, replacement string) error {
	path := filepath.Join(root, name)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("unsupported legacy %s directory %s; use %s (run 'harnest upgrade')", name, path, replacement)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect legacy %s directory %s: %w", name, path, err)
	}
	return nil
}

func decodeYAMLFile(path string, target any) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decodeBundleYAMLValue(decoder, target); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode %s: multiple YAML documents are not allowed", path)
		}
		return fmt.Errorf("decode %s: trailing data: %w", path, err)
	}
	return nil
}

// decodeBundleYAMLValue drops retired agent hints while keeping other YAML strict.
func decodeBundleYAMLValue(decoder *yaml.Decoder, target any) error {
	config, ok := target.(*AgentConfig)
	if !ok {
		return decoder.Decode(target)
	}
	var document map[string]yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return err
	}
	if node, ok := document["spec"]; ok && (node.Kind == yaml.MappingNode || node.Kind == yaml.AliasNode) {
		var spec map[string]yaml.Node
		if err := node.Decode(&spec); err != nil {
			return err
		}
		delete(spec, "resources")
		delete(spec, "scaling")
		if err := checkAgentPolicies(spec); err != nil {
			return err
		}
		if err := node.Encode(spec); err != nil {
			return err
		}
		document["spec"] = node
	}
	// Decode the remaining document strictly, so ignoring these two retired
	// fields cannot hide misspellings in active settings or nested objects.
	// Keep YAML nodes so numeric-looking environment strings retain their spelling.
	contents, err := yaml.Marshal(document)
	if err != nil {
		return err
	}
	filtered := yaml.NewDecoder(bytes.NewReader(contents))
	filtered.KnownFields(true)
	return filtered.Decode(config)
}

// checkAgentPolicies rejects retired execution settings before strict decoding.
func checkAgentPolicies(spec map[string]yaml.Node) error {
	if _, present := spec["durability"]; present {
		return fmt.Errorf("remove spec.durability from config.yaml. Return the provider from @lifecycle.storage.durability and declare recoverable work with harnest.durable")
	}
	return checkEvaluationYAML(spec["evaluation"])
}

// applyDefaultsAndValidateBundle defaults omitted framework/entrypoint/runtime fields and validates the bundle.
func applyDefaultsAndValidateBundle(directory string, config *AgentConfig, card AgentCard) (string, error) {
	// Default omitted spec.framework.name to the native Go Harnest runtime.
	config.Spec.Framework.Name = config.Spec.Framework.EffectiveName()
	if err := resolveBundleEntrypoint(directory, config); err != nil {
		return "", err
	}
	// Route declarative YAML entrypoints separately from Python module:symbol bundles.
	if isYAMLEntrypoint(config.Spec.Entrypoint) {
		return validateDeclarativeBundle(directory, config, card)
	}
	instructionsPath, err := requiredBundleFile(directory, "instructions.md")
	if err != nil {
		return "", err
	}
	if err := validateInstructions(instructionsPath); err != nil {
		return "", err
	}
	if err := validateBundle(directory, *config, card); err != nil {
		return "", err
	}
	return instructionsPath, nil
}

// resolveBundleEntrypoint fills omitted spec.entrypoint from agent.yaml when present.
func resolveBundleEntrypoint(directory string, config *AgentConfig) error {
	// Keep explicit entrypoints untouched.
	if strings.TrimSpace(config.Spec.Entrypoint) != "" {
		return nil
	}
	// Fall back to declarative agent.yaml when spec.entrypoint is omitted.
	if _, err := containedRegularFile(directory, filepath.Join(directory, "agent.yaml")); err == nil {
		config.Spec.Entrypoint = "agent.yaml"
		return nil
	}
	return fmt.Errorf("%s/config.yaml: spec.entrypoint is required when agent.yaml is absent", directory)
}

// isYAMLEntrypoint reports whether an entrypoint path targets a declarative YAML file.
func isYAMLEntrypoint(entrypoint string) bool {
	lower := strings.ToLower(strings.TrimSpace(entrypoint))
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

// validateDeclarativeBundle validates a declarative agent.yaml bundle and computes runtime defaults.
func validateDeclarativeBundle(directory string, config *AgentConfig, card AgentCard) (string, error) {
	instructionsPath, err := resolveOptionalInstructions(directory)
	if err != nil {
		return "", err
	}
	entryPath, err := containedRegularFile(directory, filepath.Join(directory, config.Spec.Entrypoint))
	if err != nil {
		return "", fmt.Errorf("%s/config.yaml: invalid agent.yaml entrypoint: %w", directory, err)
	}
	doc, err := agentir.LoadAgentYAML(entryPath)
	if err != nil {
		return "", fmt.Errorf("%s/%s: %w", directory, config.Spec.Entrypoint, err)
	}
	if err := applyDeclarativeRuntimeDefaults(directory, config, doc); err != nil {
		return "", err
	}
	if err := validateDeclarativeConfig(directory, *config); err != nil {
		return "", err
	}
	if err := validateAgentCard(directory, card); err != nil {
		return "", err
	}
	return instructionsPath, nil
}

// applyDeclarativeRuntimeDefaults defaults runtime.packaging from agent.yaml Python usage and validates consistency.
func applyDeclarativeRuntimeDefaults(directory string, config *AgentConfig, doc *agentir.Document) error {
	// Default packaging based on whether agent.yaml requires Python execution.
	if config.Spec.Runtime.Packaging == "" {
		if doc.Runtime.Python.Required {
			config.Spec.Runtime.Packaging = "host"
		} else {
			config.Spec.Runtime.Packaging = "none"
		}
	}
	return validateRuntimePackaging(directory, config.Spec.Runtime.Packaging, doc.Runtime.Python.Required, config.Spec.Entrypoint)
}

// validateRuntimePackaging checks allowed packaging modes and rejects "none" when Python is required.
func validateRuntimePackaging(directory, packaging string, pythonRequired bool, reason string) error {
	// Reject unknown packaging modes early while allowing empty strings to take bundle defaults.
	switch packaging {
	case "":
		return nil
	case "none", "host", "embedded", "container":
		// Contradictory packaging "none" cannot execute Python bundles, python_unit tools, hooks, or stdio Python loops.
		if pythonRequired && packaging == "none" {
			return fmt.Errorf("%s/config.yaml: spec.runtime.packaging cannot be %q when %s requires Python", directory, "none", reason)
		}
		return nil
	default:
		return fmt.Errorf("%s/config.yaml: unsupported spec.runtime.packaging %q", directory, packaging)
	}
}

// validateDeclarativeConfig validates config.yaml fields for a declarative agent.yaml bundle.
func validateDeclarativeConfig(directory string, config AgentConfig) error {
	if err := validateConfigHeader(directory, config); err != nil {
		return err
	}
	if err := validateFrameworkSelection(directory, config.Spec.Framework); err != nil {
		return err
	}
	// Validate optional Python version only when explicitly specified.
	if config.Spec.Runtime.Version != "" && !pythonPattern.MatchString(config.Spec.Runtime.Version) {
		return fmt.Errorf("%s/config.yaml: unsupported Python version %q", directory, config.Spec.Runtime.Version)
	}
	// Validate optional dependencyFile only when explicitly specified.
	if config.Spec.Runtime.DependencyFile != "" {
		if err := validateDependencyProject(directory, config); err != nil {
			return err
		}
	}
	return validateCommonSpecFields(directory, config)
}

func validateBundle(directory string, config AgentConfig, card AgentCard) error {
	if err := validateAgentConfig(directory, config); err != nil {
		return err
	}
	return validateAgentCard(directory, card)
}

// validateAgentConfig validates supported agent settings without deployment policy.
func validateAgentConfig(directory string, config AgentConfig) error {
	if err := validateConfigIdentity(directory, config); err != nil {
		return err
	}
	if err := validateFrameworkRuntime(directory, config); err != nil {
		return err
	}
	if err := validateDependencyProject(directory, config); err != nil {
		return err
	}
	return validateCommonSpecFields(directory, config)
}

// validateCommonSpecFields validates environment names, evaluation, learning, units, and secrets.
func validateCommonSpecFields(directory string, config AgentConfig) error {
	for name := range config.Spec.Environment {
		if !environmentNamePattern.MatchString(name) {
			return fmt.Errorf("%s/config.yaml: invalid environment variable name %q", directory, name)
		}
	}
	if err := config.Spec.Evaluation.validate(); err != nil {
		return err
	}
	if err := config.Spec.Learning.validate(); err != nil {
		return fmt.Errorf("%s: %w", directory, err)
	}
	if err := validateCompiledUnits(directory, config.Spec.Units); err != nil {
		return err
	}
	return validateSecrets(directory, config)
}

// validateCompiledUnits checks per-language process settings. Zero values mean
// "use the default", matching the omitempty YAML encoding.
func validateCompiledUnits(directory string, units CompiledUnits) error {
	for name, settings := range units {
		if err := validateUnitProgram(name, settings); err != nil {
			return fmt.Errorf("%s/config.yaml: spec.units.%s: %w", directory, name, err)
		}
		if err := validateUnitProcess(directory, name, settings); err != nil {
			return err
		}
	}
	return validateUnitSuffixes(units)
}

// validateUnitProcess checks one language's settings.
func validateUnitProcess(directory, language string, settings CompiledUnitProcess) error {
	if settings.Mode != "" && settings.Mode != "exec" && settings.Mode != "serve" {
		return fmt.Errorf("%s/config.yaml: spec.units.%s.mode must be exec or serve", directory, language)
	}
	if settings.TimeoutSeconds < 0 || settings.TimeoutSeconds > 3600 {
		return fmt.Errorf("%s/config.yaml: spec.units.%s.timeoutSeconds must be between 1 and 3600", directory, language)
	}
	if settings.MaxConcurrency < 0 || settings.MaxConcurrency > 256 {
		return fmt.Errorf("%s/config.yaml: spec.units.%s.maxConcurrency must be between 1 and 256", directory, language)
	}
	return nil
}

// validateConfigHeader checks apiVersion, kind, and DNS label metadata.name.
func validateConfigHeader(directory string, config AgentConfig) error {
	if config.APIVersion != APIVersion || config.Kind != "Agent" {
		return fmt.Errorf("%s/config.yaml: unsupported apiVersion/kind %q/%q", directory, config.APIVersion, config.Kind)
	}
	if !agentNamePattern.MatchString(config.Metadata.Name) {
		return fmt.Errorf("%s/config.yaml: metadata.name must be a lowercase DNS label", directory)
	}
	return nil
}

func validateConfigIdentity(directory string, config AgentConfig) error {
	if err := validateConfigHeader(directory, config); err != nil {
		return err
	}
	parts := entrypointPattern.FindStringSubmatch(config.Spec.Entrypoint)
	if parts == nil {
		return fmt.Errorf("%s/config.yaml: spec.entrypoint must use module:symbol syntax", directory)
	}
	modulePath := filepath.Join(directory, filepath.FromSlash(strings.ReplaceAll(parts[1], ".", "/"))+".py")
	if _, err := containedRegularFile(directory, modulePath); err != nil {
		return fmt.Errorf("%s/config.yaml: entrypoint module does not exist: %w", directory, err)
	}
	return nil
}

func validateDependencyProject(directory string, config AgentConfig) error {
	if config.Spec.Runtime.DependencyFile == "" {
		return fmt.Errorf("%s/config.yaml: dependencyFile is required", directory)
	}
	if config.Spec.Runtime.DependencyFile != "pyproject.toml" {
		return fmt.Errorf("%s/config.yaml: dependencyFile must be pyproject.toml", directory)
	}
	dependencyPath := filepath.Join(directory, config.Spec.Runtime.DependencyFile)
	if _, err := containedRegularFile(directory, dependencyPath); err != nil {
		return fmt.Errorf("%s/config.yaml: dependencyFile does not exist: %w", directory, err)
	}
	return nil
}

// validateFrameworkSelection validates framework name (including native "harnest"), package, and mode.
func validateFrameworkSelection(directory string, framework AgentFramework) error {
	name := framework.EffectiveName()
	// Allow built-in Go-native "harnest" framework without a plugin package.
	if name == "harnest" {
		if framework.Package != "" {
			return fmt.Errorf("%s/config.yaml: spec.framework.package is only for framework plugins; harnest is built in", directory)
		}
	} else if err := frameworks.ValidateSelection(name, framework.Package); err != nil {
		return fmt.Errorf("%s/config.yaml: %w", directory, err)
	}
	if mode := framework.EffectiveMode(); mode != "managed" && mode != "advanced" {
		return fmt.Errorf("%s/config.yaml: spec.framework.mode must be managed or advanced", directory)
	}
	return nil
}

func validateFrameworkRuntime(directory string, config AgentConfig) error {
	if err := validateFrameworkSelection(directory, config.Spec.Framework); err != nil {
		return err
	}
	if !pythonPattern.MatchString(config.Spec.Runtime.Version) {
		return fmt.Errorf("%s/config.yaml: unsupported Python version %q", directory, config.Spec.Runtime.Version)
	}
	// Python module:symbol bundles always require Python unless packaged via host, embedded, or container.
	return validateRuntimePackaging(directory, config.Spec.Runtime.Packaging, true, config.Spec.Entrypoint)
}

func validateSecrets(directory string, config AgentConfig) error {
	seenSecrets := make(map[string]struct{}, len(config.Spec.Secrets))
	for _, secret := range config.Spec.Secrets {
		if !secretEnvironmentNamePattern.MatchString(secret.EnvironmentVariable) || strings.TrimSpace(secret.SecretRef) == "" {
			return fmt.Errorf("%s/config.yaml: every secret needs a valid environmentVariable and secretRef", directory)
		}
		if _, exists := config.Spec.Environment[secret.EnvironmentVariable]; exists {
			return fmt.Errorf("%s/config.yaml: environment variable %q has both a literal and secret value", directory, secret.EnvironmentVariable)
		}
		if _, exists := seenSecrets[secret.EnvironmentVariable]; exists {
			return fmt.Errorf("%s/config.yaml: duplicate secret environment variable %q", directory, secret.EnvironmentVariable)
		}
		seenSecrets[secret.EnvironmentVariable] = struct{}{}
	}
	return nil
}

func validateAgentCard(directory string, card AgentCard) error {
	if card.Name == "" || card.Description == "" || card.Version == "" {
		return fmt.Errorf("%s/agent-card.yaml: name, description, and version are required", directory)
	}
	if len(card.SupportedInterfaces) == 0 || len(card.DefaultInputModes) == 0 || len(card.DefaultOutputModes) == 0 || len(card.Skills) == 0 {
		return fmt.Errorf("%s/agent-card.yaml: supportedInterfaces, default modes, and skills are required", directory)
	}
	if err := validateSupportedInterfaces(directory, card.SupportedInterfaces); err != nil {
		return err
	}
	if err := validateDefaultModes(directory, card); err != nil {
		return err
	}
	return validateCardSkills(directory, card.Skills)
}

func validateSupportedInterfaces(directory string, interfaces []AgentInterface) error {
	for _, supportedInterface := range interfaces {
		if strings.TrimSpace(supportedInterface.ProtocolBinding) == "" || strings.TrimSpace(supportedInterface.ProtocolVersion) == "" {
			return fmt.Errorf("%s/agent-card.yaml: every supported interface needs url, protocolBinding, and protocolVersion", directory)
		}
		parsedURL, err := url.ParseRequestURI(supportedInterface.URL)
		if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
			return fmt.Errorf("%s/agent-card.yaml: invalid supported interface URL %q", directory, supportedInterface.URL)
		}
	}
	return nil
}

func validateDefaultModes(directory string, card AgentCard) error {
	for _, modes := range [][]string{card.DefaultInputModes, card.DefaultOutputModes} {
		for _, mode := range modes {
			if strings.TrimSpace(mode) == "" {
				return fmt.Errorf("%s/agent-card.yaml: default modes cannot contain empty values", directory)
			}
		}
	}
	return nil
}

func validateCardSkills(directory string, skills []AgentSkill) error {
	seenSkills := make(map[string]struct{}, len(skills))
	for _, skill := range skills {
		if skill.ID == "" || skill.Name == "" || skill.Description == "" || len(skill.Tags) == 0 {
			return fmt.Errorf("%s/agent-card.yaml: every skill needs id, name, description, and tags", directory)
		}
		if _, exists := seenSkills[skill.ID]; exists {
			return fmt.Errorf("%s/agent-card.yaml: duplicate skill id %q", directory, skill.ID)
		}
		seenSkills[skill.ID] = struct{}{}
	}
	return nil
}

func containedRegularFile(root, candidate string) (string, error) {
	if !within(root, candidate) {
		return "", fmt.Errorf("path %s escapes %s", candidate, root)
	}
	unresolvedInfo, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	if !unresolvedInfo.Mode().IsRegular() {
		return "", fmt.Errorf("path %s is not a regular file", candidate)
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if !within(root, resolved) {
		return "", fmt.Errorf("path %s resolves outside %s", candidate, root)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("path %s is not a regular file", candidate)
	}
	return resolved, nil
}

// validateOptionalBundleDirectory checks each parent before walking the resource tree.
func validateOptionalBundleDirectory(root, name string) error {
	directory := root
	// A linked tests/ parent could redirect eval discovery outside the agent.
	for _, part := range strings.Split(name, "/") {
		directory = filepath.Join(directory, part)
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect optional bundle directory %s: %w", directory, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("optional bundle path %s must be a directory, not a symlink or file", directory)
		}
	}
	return filepath.WalkDir(directory, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("inspect bundle resource %s: %w", path, walkErr)
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundle resource %s must not be a symlink", path)
		}
		entryInfo, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect bundle resource %s: %w", path, err)
		}
		if !entryInfo.Mode().IsRegular() {
			return fmt.Errorf("bundle resource %s must be a regular file", path)
		}
		return nil
	})
}

func within(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
