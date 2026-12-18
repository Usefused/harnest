// Detects optional Harnest runtime extras (cron, postgres, redis, a2a, telemetry) from project files without running Python.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/engine"
)

var (
	postgresFeaturePattern = regexp.MustCompile(`\b(?:harnest_postgres|PostgresStore|PostgresMemoryStore|PostgresTaskStore|store_postgres|memory_postgres|task_store_postgres)\b`)
	redisFeaturePattern    = regexp.MustCompile(`\b(?:harnest_redis|RedisStore|RedisMemoryStore|RedisTaskStore|store_redis|memory_redis|task_store_redis)\b`)
	cronImportPattern      = regexp.MustCompile(`(?:^|[;\s])(?:from\s+harnest\.cron\b|import\s+harnest\.cron\b|from\s+harnest\s+import\b[^\n#]*\bcron\b)`)
	a2aImportPattern       = regexp.MustCompile(`(?:^|[;\s])(?:from\s+harnest\.a2a\b|import\s+harnest\.a2a\b|from\s+harnest\s+import\b[^\n#]*\ba2a\b)`)
	telemetryCodePattern   = regexp.MustCompile(`@lifecycle\.telemetry_exporter\b|\bTelemetryExporter\b|\bconfigure_observability\b`)
	envReferencePattern    = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
)

// skippedFeatureDirectories lists workspace folders that never declare production runtime extras.
var skippedFeatureDirectories = map[string]struct{}{
	"tests":        {},
	"evals":        {},
	"node_modules": {},
	"dist":         {},
	"build":        {},
}

// optionalRuntimeFeatures summarizes optional Harnest wheel extras detected before Python runs.
type optionalRuntimeFeatures struct {
	HasCron      bool
	HasPostgres  bool
	HasRedis     bool
	HasA2A       bool
	HasTelemetry bool
}

// detectOptionalRuntimeFeatures inspects static config and authored files for optional extras.
func detectOptionalRuntimeFeatures(
	bundle engine.Bundle, rootDoc map[string]any, projectFiles []string,
) (optionalRuntimeFeatures, error) {
	features := optionalRuntimeFeatures{
		HasA2A: hasConfiguredA2A(bundle),
	}
	hasCronDir, err := hasProjectCronDirectories(bundle.Directory)
	if err != nil {
		return optionalRuntimeFeatures{}, err
	}
	features.HasCron = hasCronDir
	telemetryRequested := hasConfiguredTelemetry(bundle)
	if extTelemetry, err := hasExtensionTelemetryCapability(bundle.Directory); err != nil {
		return optionalRuntimeFeatures{}, err
	} else if extTelemetry {
		telemetryRequested = true
	}
	codeTelemetry, err := scanProjectPythonFeatures(bundle.Directory, &features)
	if err != nil {
		return optionalRuntimeFeatures{}, err
	}
	if codeTelemetry {
		telemetryRequested = true
	}
	// Never force Harnest's pinned telemetry extra when the project brings its own opentelemetry-* packages.
	if telemetryRequested {
		byoOTel, err := hasUserDeclaredOTel(rootDoc, projectFiles)
		if err != nil {
			return optionalRuntimeFeatures{}, err
		}
		features.HasTelemetry = !byoOTel
	}
	return features, nil
}

// hasProjectCronDirectories checks root, subagent, extension, and plugin folders for active cron resources.
func hasProjectCronDirectories(root string) (bool, error) {
	if found, err := hasActiveCronFolder(root); err != nil || found {
		return found, err
	}
	if found, err := hasSubagentCronFolders(filepath.Join(root, "subagents")); err != nil || found {
		return found, err
	}
	// Extensions and agent plugins may ship scheduled tasks under their own cron/ folders.
	for _, folder := range []string{"agent-plugins", "extensions"} {
		if found, err := hasPackagedCronFolders(filepath.Join(root, folder)); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// hasActiveCronFolder detects non-hidden, non-example cron files under cron/ or crons/.
func hasActiveCronFolder(root string) (bool, error) {
	for _, folder := range []string{"cron", "crons"} {
		entries, err := optionalRegularDirectoryEntries(filepath.Join(root, folder))
		if err != nil {
			return false, err
		}
		if hasActiveRegularEntry(entries) {
			return true, nil
		}
	}
	return false, nil
}

// hasActiveRegularEntry ignores hidden and _-prefixed guides/examples such as _README.md or _example.py.
func hasActiveRegularEntry(entries []os.DirEntry) bool {
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if entry.Type()&os.ModeSymlink == 0 && entry.Type().IsRegular() {
			return true
		}
	}
	return false
}

// hasSubagentCronFolders checks nested folder subagents without rejecting flat subagent files.
func hasSubagentCronFolders(subagents string) (bool, error) {
	entries, err := optionalRegularDirectoryEntries(subagents)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		if found, err := hasActiveCronFolder(filepath.Join(subagents, entry.Name())); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// hasPackagedCronFolders scans installed agent plugins or extensions for active cron files.
func hasPackagedCronFolders(directory string) (bool, error) {
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") || !entry.IsDir() {
			continue
		}
		if found, err := hasActiveCronFolder(filepath.Join(directory, entry.Name())); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// hasConfiguredA2A checks config.yaml server.a2a and legacy server.yaml a2a settings.
func hasConfiguredA2A(bundle engine.Bundle) bool {
	// config.yaml server section owns standalone transport settings when present.
	if bundle.Config.Server != nil {
		return serverFlagMayBeEnabled(bundle.Config.Server.A2A)
	}
	data, err := readRegularDependencyFile(filepath.Join(bundle.Directory, "server.yaml"))
	if err != nil {
		return false
	}
	var legacy struct {
		A2A any `yaml:"a2a"`
	}
	if yaml.Unmarshal(data, &legacy) != nil {
		return false
	}
	return serverFlagMayBeEnabled(legacy.A2A)
}

// serverFlagMayBeEnabled treats explicit true and ${ENV} templates as needing the optional extra.
func serverFlagMayBeEnabled(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" || strings.EqualFold(trimmed, "false") || trimmed == "0" {
			return false
		}
		return strings.EqualFold(trimmed, "true") || envReferencePattern.MatchString(trimmed)
	default:
		return false
	}
}

// hasConfiguredTelemetry detects explicit Harnest OTel activation in config.yaml environment or secrets.
func hasConfiguredTelemetry(bundle engine.Bundle) bool {
	env := bundle.Config.Spec.Environment
	// Honor the standard OpenTelemetry SDK disable switch before inspecting other signals.
	if strings.EqualFold(strings.TrimSpace(env["OTEL_SDK_DISABLED"]), "true") {
		return false
	}
	if raw, exists := env["HARNEST_OTEL_ENABLED"]; exists && strings.TrimSpace(raw) != "" {
		return serverFlagMayBeEnabled(raw)
	}
	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
	} {
		if strings.TrimSpace(env[key]) != "" || hasSecretEnvironmentVariable(bundle.Config.Spec.Secrets, key) {
			return true
		}
	}
	return false
}

// hasSecretEnvironmentVariable checks whether a secret binding supplies one target environment variable.
func hasSecretEnvironmentVariable(secrets []engine.SecretBinding, name string) bool {
	for _, binding := range secrets {
		if binding.EnvironmentVariable == name {
			return true
		}
	}
	return false
}

// hasExtensionTelemetryCapability reports whether any active extension declares telemetry.exporter.
func hasExtensionTelemetryCapability(root string) (bool, error) {
	extensionsDir := filepath.Join(root, "extensions")
	entries, err := optionalRegularDirectoryEntries(extensionsDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") || !entry.IsDir() {
			continue
		}
		manifestPath := filepath.Join(extensionsDir, entry.Name(), "extension.yaml")
		if extensionDeclaresTelemetry(manifestPath) {
			return true, nil
		}
	}
	return false, nil
}

// extensionDeclaresTelemetry inspects one extension.yaml manifest for the telemetry.exporter capability.
func extensionDeclaresTelemetry(manifestPath string) bool {
	data, err := readRegularDependencyFile(manifestPath)
	if err != nil {
		return false
	}
	var manifest struct {
		Capabilities []string `yaml:"capabilities"`
	}
	if yaml.Unmarshal(data, &manifest) != nil {
		return false
	}
	return containsString(manifest.Capabilities, "telemetry.exporter")
}

// scanProjectPythonFeatures inspects active authored Python files without following symlinks.
func scanProjectPythonFeatures(root string, features *optionalRuntimeFeatures) (bool, error) {
	telemetryRequested := false
	err := walkActivePythonFiles(root, func(path string) error {
		contents, readErr := readRegularDependencyFile(path)
		if readErr != nil {
			return readErr
		}
		if matchPythonSourceFeatures(string(contents), features) {
			telemetryRequested = true
		}
		return nil
	})
	return telemetryRequested, err
}

// walkActivePythonFiles visits regular authored .py files while skipping hidden, private, and test trees.
func walkActivePythonFiles(directory string, visit func(path string) error) error {
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := visitActivePythonEntry(directory, entry, visit); err != nil {
			return err
		}
	}
	return nil
}

// visitActivePythonEntry recurses into active directories or visits regular Python source files.
func visitActivePythonEntry(directory string, entry os.DirEntry, visit func(path string) error) error {
	name := entry.Name()
	// Skip dotfiles, _-prefixed scaffold examples, and symlinks to preserve bundle isolation.
	if isIgnoredFeatureEntry(name, entry.Type()) {
		return nil
	}
	path := filepath.Join(directory, name)
	if entry.IsDir() {
		if _, skipped := skippedFeatureDirectories[name]; skipped {
			return nil
		}
		return walkActivePythonFiles(path, visit)
	}
	if entry.Type().IsRegular() && filepath.Ext(name) == ".py" {
		return visit(path)
	}
	return nil
}

// isIgnoredFeatureEntry excludes dotfiles, _-prefixed examples, and symlinks from feature scans.
func isIgnoredFeatureEntry(name string, mode os.FileMode) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || mode&os.ModeSymlink != 0
}

// matchPythonSourceFeatures scans non-comment lines for optional Harnest storage, protocol, and telemetry imports.
func matchPythonSourceFeatures(source string, features *optionalRuntimeFeatures) bool {
	telemetryRequested := false
	matchers := []struct {
		pattern *regexp.Regexp
		target  *bool
	}{
		{postgresFeaturePattern, &features.HasPostgres},
		{redisFeaturePattern, &features.HasRedis},
		{cronImportPattern, &features.HasCron},
		{a2aImportPattern, &features.HasA2A},
		{telemetryCodePattern, &telemetryRequested},
	}
	for _, line := range strings.Split(source, "\n") {
		trimmed := strings.TrimSpace(line)
		// Ignore blank and pure comment lines so documentation notes do not trigger extra installs.
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, matcher := range matchers {
			if !*matcher.target && matcher.pattern.MatchString(trimmed) {
				*matcher.target = true
			}
		}
	}
	return telemetryRequested
}

// hasUserDeclaredOTel reports whether the agent or any extension brings its own opentelemetry-* package.
func hasUserDeclaredOTel(rootDoc map[string]any, projectFiles []string) (bool, error) {
	if requirementsContainOTel(authoredDependencyRequirements(rootDoc)) {
		return true, nil
	}
	// Check extension pyproject.toml files too so a team extension providing OTel never collides with harnest[telemetry].
	for _, projectPath := range projectFiles {
		document, err := readProjectDocument(projectPath, "extension")
		if err != nil {
			return false, err
		}
		if requirementsContainOTel(authoredDependencyRequirements(document)) {
			return true, nil
		}
	}
	return false, nil
}

// requirementsContainOTel matches any PEP 508 requirement naming an opentelemetry-* distribution.
func requirementsContainOTel(requirements []string) bool {
	for _, requirement := range requirements {
		name := normalizedRequirementName(requirement)
		if name == "opentelemetry" || strings.HasPrefix(name, "opentelemetry-") {
			return true
		}
	}
	return false
}
