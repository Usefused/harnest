// Runs the Python compiler for a bundle, then loads the compiled artifact and checks its manifest.

package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"harnest.dev/harnest/internal/frameworks"
	"harnest.dev/harnest/schemas"
)

const (
	compiledManifestFilename     = "harnest-manifest.json"
	compiledServerConfigFilename = "server.yaml"
)

type Compiler interface {
	Compile(context.Context, Bundle) (CompiledArtifact, error)
}

// PythonCompiler invokes the Python authoring compiler without a shell. Each
// agent is compiled into an isolated child of OutputRoot.
type PythonCompiler struct {
	Python     string
	OutputRoot string
	Stderr     io.Writer
}

func (c PythonCompiler) Compile(ctx context.Context, bundle Bundle) (CompiledArtifact, error) {
	outputDirectory, err := c.prepare(ctx, bundle)
	if err != nil {
		return CompiledArtifact{}, err
	}
	arguments := []string{"-m", "harnest.cli", "compile", bundle.Directory,
		"--output", outputDirectory,
		"--entrypoint", bundle.Config.Spec.Entrypoint,
		"--framework", bundle.Config.Spec.Framework.Name,
		"--mode", bundle.Config.Spec.Framework.EffectiveMode()}
	if bundle.Config.Spec.Interfaces.CLI {
		arguments = append(arguments, "--enable-cli")
	}
	command := exec.CommandContext(ctx, c.Python, arguments...)
	command.Stderr = c.Stderr
	command.Env = compilerEnvironment(bundle.Config.Spec.Environment)
	var stdout bytes.Buffer
	command.Stdout = &stdout
	if err := command.Run(); err != nil {
		return CompiledArtifact{}, fmt.Errorf("run harnest compile for %s: %w", bundle.Config.Metadata.Name, err)
	}
	stdoutManifest, err := decodeCompiledManifest(bytes.NewReader(stdout.Bytes()))
	if err != nil {
		return CompiledArtifact{}, fmt.Errorf("decode compiler output for %s: %w", bundle.Config.Metadata.Name, err)
	}
	artifact, err := loadCompiledArtifact(outputDirectory, bundle)
	if err != nil {
		return CompiledArtifact{}, err
	}
	if !compiledManifestsEqual(stdoutManifest, artifact.Manifest) {
		return CompiledArtifact{}, fmt.Errorf("compiler stdout manifest does not match %s", artifact.ManifestPath)
	}
	return artifact, nil
}

func (c PythonCompiler) prepare(ctx context.Context, bundle Bundle) (string, error) {
	if ctx == nil {
		return "", fmt.Errorf("compilation context is nil")
	}
	if strings.TrimSpace(c.Python) == "" {
		return "", fmt.Errorf("Python compiler executable is empty")
	}
	outputRoot, err := existingDirectory(c.OutputRoot)
	if err != nil {
		return "", fmt.Errorf("resolve compiler output root: %w", err)
	}
	output := filepath.Join(outputRoot, bundle.Config.Metadata.Name)
	info, err := os.Lstat(output)
	if err == nil && !info.IsDir() {
		return "", fmt.Errorf("compiler output %s must be a directory, not a symlink or file", output)
	}
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect compiler output %s: %w", output, err)
	}
	return output, nil
}

func compilerEnvironment(configured map[string]string) []string {
	environment := append([]string{}, os.Environ()...)
	keys := make([]string, 0, len(configured))
	for key := range configured {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		environment = append(environment, key+"="+configured[key])
	}
	return append(environment, "PYTHONDONTWRITEBYTECODE=1")
}

func existingDirectory(directory string) (string, error) {
	if strings.TrimSpace(directory) == "" {
		return "", fmt.Errorf("directory is required")
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", resolved)
	}
	return resolved, nil
}

func decodeCompiledManifest(reader io.Reader) (CompiledManifest, error) {
	var manifest CompiledManifest
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return CompiledManifest{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return CompiledManifest{}, fmt.Errorf("multiple JSON values are not allowed")
		}
		return CompiledManifest{}, fmt.Errorf("trailing data: %w", err)
	}
	return manifest, nil
}

// LoadCompiledArtifact validates a retained artifact against its current source.
// LoadCompiledArtifact validates a compiled artifact strictly against its authored bundle.
func LoadCompiledArtifact(directory string, source Bundle) (CompiledArtifact, error) {
	return loadCompiledArtifactWithPackExtensions(directory, source, "")
}

// LoadCompiledArtifactWithPackExtensions validates authored files against source and pack extension files against packExtensionsDir.
func LoadCompiledArtifactWithPackExtensions(directory string, source Bundle, packExtensionsDir string) (CompiledArtifact, error) {
	return loadCompiledArtifactWithPackExtensions(directory, source, packExtensionsDir)
}

func loadCompiledArtifact(directory string, source Bundle) (CompiledArtifact, error) {
	return loadCompiledArtifactWithPackExtensions(directory, source, "")
}

func loadCompiledArtifactWithPackExtensions(directory string, source Bundle, packExtensionsDir string) (CompiledArtifact, error) {
	directory, err := existingDirectory(directory)
	if err != nil {
		return CompiledArtifact{}, fmt.Errorf("resolve compiled artifact: %w", err)
	}
	manifestPath, err := containedRegularFile(directory, filepath.Join(directory, compiledManifestFilename))
	if err != nil {
		return CompiledArtifact{}, fmt.Errorf("invalid compiled manifest: %w", err)
	}
	manifestFile, err := os.Open(manifestPath)
	if err != nil {
		return CompiledArtifact{}, fmt.Errorf("open compiled manifest: %w", err)
	}
	manifest, decodeErr := decodeCompiledManifest(manifestFile)
	closeErr := manifestFile.Close()
	if decodeErr != nil {
		return CompiledArtifact{}, fmt.Errorf("decode compiled manifest: %w", decodeErr)
	}
	if closeErr != nil {
		return CompiledArtifact{}, fmt.Errorf("close compiled manifest: %w", closeErr)
	}
	if err := validateCompiledManifest(directory, source, manifest, packExtensionsDir); err != nil {
		return CompiledArtifact{}, err
	}
	return CompiledArtifact{Directory: directory, ManifestPath: manifestPath, Manifest: manifest}, nil
}

func validateCompiledManifest(directory string, source Bundle, manifest CompiledManifest, packExtensionsDir string) error {
	if err := validateCompiledServerConfig(directory); err != nil {
		return err
	}
	if err := validateCompiledIdentity(source, manifest); err != nil {
		return err
	}
	if err := validateCompiledSourceWithPackExtensions(directory, source, manifest, packExtensionsDir); err != nil {
		return err
	}
	seen, err := validateCompiledFiles(directory, manifest.Files)
	if err != nil {
		return err
	}
	if err := requireCompiledFiles(seen); err != nil {
		return err
	}
	if err := validateCompiledTaskSources(manifest.Tasks, seen); err != nil {
		return err
	}
	if err := validateCompiledCronSources(manifest.Crons, seen); err != nil {
		return err
	}
	if expected := compiledManifestDigest(manifest.Files, manifest.Interfaces, manifest.Extensions, manifest.Tasks, manifest.Crons, manifest.RuntimeDependencies); manifest.Digest != expected {
		return fmt.Errorf("compiled manifest digest %q does not match %q", manifest.Digest, expected)
	}
	return validateCompiledFileSet(directory, seen)
}

func validateCompiledServerConfig(directory string) error {
	serverConfig := filepath.Join(directory, compiledServerConfigFilename)
	if _, err := containedRegularFile(directory, serverConfig); err != nil {
		return fmt.Errorf("invalid compiled server config: %w", err)
	}
	return nil
}

func validateCompiledIdentity(source Bundle, manifest CompiledManifest) error {
	if manifest.APIVersion != APIVersion || manifest.Kind != "CompiledAgent" {
		return fmt.Errorf("compiled manifest has unsupported apiVersion/kind %q/%q", manifest.APIVersion, manifest.Kind)
	}
	// The framework runtime name is a Python identifier, while the deployment name in
	// config.yaml is a DNS label and may contain hyphens. They are deliberately
	// separate identities; the deployment continues to be keyed by metadata.name.
	if !adkAgentNamePattern.MatchString(manifest.Name) {
		return fmt.Errorf("compiled manifest name %q is not a valid agent runtime name", manifest.Name)
	}
	if manifest.Framework.Name != source.Config.Spec.Framework.Name ||
		manifest.Framework.EffectiveMode() != source.Config.Spec.Framework.EffectiveMode() {
		return fmt.Errorf(
			"compiled manifest framework %s/%s does not match config %s/%s",
			manifest.Framework.Name,
			manifest.Framework.EffectiveMode(),
			source.Config.Spec.Framework.Name,
			source.Config.Spec.Framework.EffectiveMode(),
		)
	}
	return validateCompiledRuntimeIdentity(source, manifest)
}

// validateCompiledRuntimeIdentity keeps capability and entrypoint checks
// separate from framework naming so neither policy path exceeds the budget.
func validateCompiledRuntimeIdentity(source Bundle, manifest CompiledManifest) error {
	if manifest.Interfaces.CLI != source.Config.Spec.Interfaces.CLI {
		return fmt.Errorf(
			"compiled manifest CLI interface %t does not match config %t",
			manifest.Interfaces.CLI,
			source.Config.Spec.Interfaces.CLI,
		)
	}
	if err := validateCompiledCompatibility(manifest); err != nil {
		return err
	}
	if manifest.Entrypoint != "agent:root_agent" {
		return fmt.Errorf("compiled manifest entrypoint must be agent:root_agent, got %q", manifest.Entrypoint)
	}
	if manifest.SourceEntrypoint != source.Config.Spec.Entrypoint {
		return fmt.Errorf("compiled manifest sourceEntrypoint %q does not match %q", manifest.SourceEntrypoint, source.Config.Spec.Entrypoint)
	}
	if manifest.SourceDirectory != "source" {
		return fmt.Errorf("compiled manifest sourceDirectory must be source, got %q", manifest.SourceDirectory)
	}
	return nil
}

// validateCompiledCompatibility keeps framework and checkpoint ownership
// checks at the artifact boundary before any compiled source can be trusted.
func validateCompiledCompatibility(manifest CompiledManifest) error {
	if strings.TrimSpace(manifest.HarnestVersion) == "" {
		return fmt.Errorf("compiled manifest harnestVersion cannot be empty")
	}
	// The package identity is retained separately from the framework name so an
	// engine can diagnose dependency drift without importing the Python runtime.
	if err := validateCompiledDistribution(manifest.Framework); err != nil {
		return err
	}
	if strings.TrimSpace(manifest.Framework.Version) == "" {
		return fmt.Errorf("compiled manifest framework version cannot be empty")
	}
	if err := validateCompiledCheckpoint(manifest); err != nil {
		return err
	}
	if err := validateCompiledExtensions(manifest.Extensions); err != nil {
		return err
	}
	if err := validateCompiledTasks(manifest.Tasks, manifest.RuntimeDependencies); err != nil {
		return err
	}
	return validateCompiledCrons(manifest.Name, manifest.Crons, manifest.Tasks)
}

// validateCompiledDistribution checks the recorded framework package. A default
// framework must match this release's catalogue. A plugin framework is not in
// the catalogue, so the engine accepts the distribution the Python compiler
// read from the installed adapter's framework.json, provided it is well formed.
func validateCompiledDistribution(framework CompiledFramework) error {
	selected, known := frameworks.Lookup(framework.Name)
	if !known {
		if !frameworks.ValidDistribution(framework.Distribution) {
			return fmt.Errorf("compiled manifest framework distribution %q is not a valid package name", framework.Distribution)
		}
		return nil
	}
	if framework.Distribution != selected.Distribution {
		return fmt.Errorf("compiled manifest framework distribution %q does not match %q", framework.Distribution, selected.Distribution)
	}
	return nil
}

var compiledTaskNamePattern = regexp.MustCompile(`^harnest\.[A-Za-z_][A-Za-z0-9_]*\.tasks\.(cron\.)?[A-Za-z_][A-Za-z0-9_]*$`)
var compiledTaskQueuePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~-]{0,63}$`)
var compiledCronNamePattern = regexp.MustCompile(`^harnest\.[A-Za-z_][A-Za-z0-9_]*\.cron\.[A-Za-z_][A-Za-z0-9_]*$`)

// generatedUnitDeclaration matches immutable custom-program declarations for tools, tasks, crons, and private hooks.
var generatedUnitDeclaration = regexp.MustCompile(`^(tools|tasks|cron|hooks)/[a-z][a-z0-9_]*\.unit$`)
var compiledCronSourcePattern = regexp.MustCompile(`^cron/([A-Za-z_][A-Za-z0-9_]*)$`)

var compiledCronFieldLimits = [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}

// validateCompiledTasks validates storage-backed tasks without a queue-library
// requirement. Old backend-specific artifacts must be recompiled, not inferred.
func validateCompiledTasks(tasks []CompiledTask, dependencies []string) error {
	if len(dependencies) != 0 {
		return fmt.Errorf("compiled manifest cannot declare queue runtime dependencies; configure task storage and recompile the agent")
	}
	seen := make(map[string]struct{}, len(tasks))
	for index, task := range tasks {
		if err := validateCompiledTask(index, task, seen); err != nil {
			return err
		}
		seen[task.Name] = struct{}{}
	}
	return nil
}

// validateCompiledTask keeps one declaration's identity and policy checks cohesive.
func validateCompiledTask(index int, task CompiledTask, seen map[string]struct{}) error {
	if !compiledTaskNamePattern.MatchString(task.Name) {
		return fmt.Errorf("compiled task %d has invalid stable name %q", index, task.Name)
	}
	if _, exists := seen[task.Name]; exists {
		return fmt.Errorf("compiled manifest contains duplicate task %q", task.Name)
	}
	if !compiledTaskQueuePattern.MatchString(task.Queue) {
		return fmt.Errorf("compiled task %q has invalid queue", task.Name)
	}
	if task.MaxRetries < 0 || task.MaxRetries > 100 {
		return fmt.Errorf("compiled task %q has invalid maxRetries", task.Name)
	}
	return nil
}

// validateCompiledTaskSources binds explicit and cron-generated tasks to immutable sources.
func validateCompiledTaskSources(tasks []CompiledTask, files map[string]struct{}) error {
	for _, task := range tasks {
		path := "source/" + task.Source
		if !validCompiledTaskSource(task) {
			return fmt.Errorf("compiled task %q has invalid source %q", task.Name, task.Source)
		}
		if _, exists := files[path]; !exists {
			return fmt.Errorf("compiled task %q source is not manifest-bound", task.Name)
		}
	}
	return nil
}

// validCompiledTaskSource keeps generated cron identities tied to their filename
// while preserving the released source contract for explicitly authored tasks.
func validCompiledTaskSource(task CompiledTask) bool {
	_, name, implicit := strings.Cut(task.Name, ".tasks.cron.")
	// Dynamic-only cron targets have no schedule record, so validate their
	// source identity here rather than relying on fixed-schedule validation.
	if implicit {
		return hasUnitSourceSuffix(task.Source) && strings.TrimSuffix(task.Source, filepath.Ext(task.Source)) == "cron/"+name
	}
	return strings.HasPrefix(task.Source, "tasks/") && hasUnitSourceSuffix(task.Source)
}

// hasUnitSourceSuffix reports whether a source path uses a supported unit language.
func hasUnitSourceSuffix(source string) bool {
	suffix := path.Ext(source)
	// Custom programs emit one immutable protocol declaration per unit.
	return suffix == ".py" || suffix == ".unit" || schemas.UnitSourceSuffix(suffix)
}

// validateCompiledCrons binds stable schedule identities to compiled task names.
func validateCompiledCrons(application string, crons []CompiledCron, tasks []CompiledTask) error {
	taskNames := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		taskNames[task.Name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(crons))
	previousSource := ""
	for index, cron := range crons {
		if err := validateCompiledCron(application, index, previousSource, cron, seen, taskNames); err != nil {
			return err
		}
		seen[cron.Name] = struct{}{}
		previousSource = cron.Source
	}
	return nil
}

// validateCompiledCron verifies one public schedule without loading Python code.
func validateCompiledCron(
	application string,
	index int,
	previousSource string,
	cron CompiledCron,
	seen, taskNames map[string]struct{},
) error {
	if !compiledCronNamePattern.MatchString(cron.Name) {
		return fmt.Errorf("compiled cron %d has invalid stable name %q", index, cron.Name)
	}
	if _, exists := seen[cron.Name]; exists {
		return fmt.Errorf("compiled manifest contains duplicate cron %q", cron.Name)
	}
	if err := validateCompiledCronIdentity(application, cron); err != nil {
		return err
	}
	if index > 0 && cron.Source <= previousSource {
		return fmt.Errorf("compiled manifest crons must be strictly sorted by source")
	}
	if cron.Timezone != "UTC" {
		return fmt.Errorf("compiled cron %q timezone must be UTC", cron.Name)
	}
	if err := validateCompiledCronSchedule(cron.Schedule); err != nil {
		return fmt.Errorf("compiled cron %q has invalid schedule: %w", cron.Name, err)
	}
	if _, exists := taskNames[cron.Task]; !exists {
		return fmt.Errorf("compiled cron %q references unknown task %q", cron.Name, cron.Task)
	}
	return nil
}

// validateCompiledCronIdentity derives the manifest name from its source file so
// records cannot rename schedules independently from compiler discovery.
func validateCompiledCronIdentity(application string, cron CompiledCron) error {
	matches := compiledCronSourcePattern.FindStringSubmatch(strings.TrimSuffix(cron.Source, path.Ext(cron.Source)))
	if matches == nil || !hasUnitSourceSuffix(cron.Source) {
		return fmt.Errorf("compiled cron %q has invalid source %q", cron.Name, cron.Source)
	}
	expected := "harnest." + application + ".cron." + matches[1]
	if cron.Name != expected {
		return fmt.Errorf("compiled cron name %q does not match stable source name %q", cron.Name, expected)
	}
	return nil
}

// validateCompiledCronSchedule mirrors the compiler's numeric five-column MVP
// grammar before a schedule reaches the durable task backend.
func validateCompiledCronSchedule(schedule string) error {
	return ValidateCronSchedule(schedule)
}

// ValidateCronSchedule validates the shared numeric five-column UTC contract.
// CLI scaffolding uses the same parser as compiled schedule validation.
func ValidateCronSchedule(schedule string) error {
	if schedule == "" || schedule != strings.TrimSpace(schedule) {
		return fmt.Errorf("must be non-empty text without outer whitespace")
	}
	fields := strings.Fields(schedule)
	if len(fields) != len(compiledCronFieldLimits) {
		return fmt.Errorf("must contain exactly five columns")
	}
	for index, field := range fields {
		if err := validateCompiledCronField(field, compiledCronFieldLimits[index]); err != nil {
			return err
		}
	}
	return nil
}

// validateCompiledCronField accepts comma-separated values from one cron column.
func validateCompiledCronField(field string, limits [2]int) error {
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("invalid cron field %q", field)
		}
		if err := validateCompiledCronFieldPart(part, limits); err != nil {
			return err
		}
	}
	return nil
}

// validateCompiledCronFieldPart accepts a wildcard, integer, or ascending range
// and an optional positive step, matching the Python authoring boundary.
func validateCompiledCronFieldPart(value string, limits [2]int) error {
	base, err := compiledCronBase(value)
	if err != nil {
		return err
	}
	if base == "*" {
		return nil
	}
	lower, upper, err := compiledCronRange(base, value)
	if err != nil {
		return err
	}
	if lower < limits[0] || lower > upper || upper > limits[1] {
		return fmt.Errorf("cron field component is out of range: %q", value)
	}
	return nil
}

// compiledCronBase validates an optional step and returns its range component.
func compiledCronBase(value string) (string, error) {
	base, step, stepped := strings.Cut(value, "/")
	if !stepped {
		return base, nil
	}
	stepValue, valid := compiledCronInteger(step)
	if strings.Contains(step, "/") || !valid || stepValue < 1 {
		return "", fmt.Errorf("invalid cron step %q", value)
	}
	return base, nil
}

// compiledCronRange parses one integer or ascending range after step removal.
func compiledCronRange(base, original string) (int, int, error) {
	start, end, ranged := strings.Cut(base, "-")
	lower, validStart := compiledCronInteger(start)
	if !validStart {
		return 0, 0, fmt.Errorf("invalid cron field component %q", original)
	}
	if !ranged {
		return lower, lower, nil
	}
	upper, validEnd := compiledCronInteger(end)
	if !validEnd || strings.Contains(end, "-") {
		return 0, 0, fmt.Errorf("invalid cron field component %q", original)
	}
	return lower, upper, nil
}

// compiledCronInteger deliberately accepts ASCII digits only because cron
// backends do not interpret Unicode decimal characters as numeric fields.
func compiledCronInteger(value string) (int, bool) {
	if value == "" {
		return 0, false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.Atoi(value)
	return parsed, err == nil
}

// validateCompiledCronSources binds every schedule to one immutable source file.
func validateCompiledCronSources(crons []CompiledCron, files map[string]struct{}) error {
	for _, cron := range crons {
		if _, exists := files["source/"+cron.Source]; !exists {
			return fmt.Errorf("compiled cron %q source is not manifest-bound", cron.Name)
		}
	}
	return nil
}

// validateCompiledExtensions checks provenance and dependency order before Go
// trusts the graph emitted by the Python compiler.
func validateCompiledExtensions(extensions []CompiledExtension) error {
	seen := make(map[string]struct{}, len(extensions))
	for index, extension := range extensions {
		if err := validateCompiledExtension(index, extension, seen); err != nil {
			return err
		}
		seen[extension.Name] = struct{}{}
	}
	return nil
}

// validateCompiledExtension accepts only one dependency-resolved provenance record.
func validateCompiledExtension(index int, extension CompiledExtension, seen map[string]struct{}) error {
	if err := validateCompiledExtensionIdentity(index, extension, seen); err != nil {
		return err
	}
	for _, dependency := range extension.Requires {
		if _, exists := seen[dependency]; !exists {
			// Earlier-only dependencies prove the manifest is already in startup
			// order without maintaining a second graph implementation in Go.
			return fmt.Errorf("compiled extension %q requires unresolved extension %q", extension.Name, dependency)
		}
	}
	return validateCompiledExtensionCapabilities(extension)
}

// validateCompiledExtensionIdentity rejects ambiguous provenance before graph checks.
func validateCompiledExtensionIdentity(index int, extension CompiledExtension, seen map[string]struct{}) error {
	if strings.Contains(extension.Name, ".") || !entrypointPattern.MatchString(extension.Name+":extension") {
		return fmt.Errorf("compiled extension %d has invalid name %q", index, extension.Name)
	}
	if !compiledExtensionVersionPattern.MatchString(extension.Version) {
		return fmt.Errorf("compiled extension %q has invalid semantic version %q", extension.Name, extension.Version)
	}
	if !validCompiledExtensionDigest(extension.Digest) {
		return fmt.Errorf("compiled extension %q has invalid digest", extension.Name)
	}
	if _, exists := seen[extension.Name]; exists {
		return fmt.Errorf("compiled manifest contains duplicate extension %q", extension.Name)
	}
	return nil
}

// validateCompiledExtensionCapabilities checks sorted authority and dependency records.
func validateCompiledExtensionCapabilities(extension CompiledExtension) error {
	if !strictlySortedExtensionCapabilities(extension.Capabilities) {
		return fmt.Errorf("compiled extension %q capabilities must be sorted and unique", extension.Name)
	}
	if unknown := unknownCompiledExtensionCapability(extension.Capabilities); unknown != "" {
		return fmt.Errorf("compiled extension %q has unknown capability %q", extension.Name, unknown)
	}
	if !strictlySortedExtensionDependencies(extension.Dependencies) {
		return fmt.Errorf("compiled extension %q dependencies must be sorted and unique", extension.Name)
	}
	return nil
}

// strictlySortedExtensionDependencies rejects empty or ambiguous PEP 508 records.
func strictlySortedExtensionDependencies(values []string) bool {
	for index, value := range values {
		if strings.TrimSpace(value) == "" || (index > 0 && values[index-1] >= value) {
			return false
		}
	}
	return true
}

// validCompiledExtensionDigest keeps extension identity aligned with source digest framing.
func validCompiledExtensionDigest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

// strictlySortedExtensionCapabilities rejects ambiguous or duplicate authority records.
func strictlySortedExtensionCapabilities(values []string) bool {
	for index, value := range values {
		if strings.TrimSpace(value) == "" || (index > 0 && values[index-1] >= value) {
			return false
		}
	}
	return true
}

// unknownCompiledExtensionCapability returns the first undeclared authority term.
func unknownCompiledExtensionCapability(values []string) string {
	for _, value := range values {
		if !schemas.KnownExtensionCapability(value) {
			return value
		}
	}
	return ""
}

// validateCompiledCheckpoint rejects silently substituted storage without
// requiring the Go engine to import either Python framework.
func validateCompiledCheckpoint(manifest CompiledManifest) error {
	checkpoint := manifest.Checkpoint
	// Require an explicit disabled marker so missing metadata still fails validation.
	if checkpoint == (CompiledCheckpoint{Owner: "none", Framework: "none", Schema: "none"}) {
		return nil
	}
	if strings.TrimSpace(checkpoint.Schema) == "" {
		return fmt.Errorf("compiled manifest checkpoint schema cannot be empty")
	}
	if checkpoint.Owner == "harnest" && checkpoint.Framework == "portable" {
		return nil
	}
	if checkpoint.Owner == manifest.Framework.Name &&
		checkpoint.Framework == manifest.Framework.Name {
		return nil
	}
	return fmt.Errorf(
		"compiled checkpoint ownership %q/%q does not match framework %q",
		checkpoint.Owner,
		checkpoint.Framework,
		manifest.Framework.Name,
	)
}

// validateCompiledSource binds retained files to the source snapshot without requiring project-only content.
func validateCompiledSource(directory string, source Bundle, manifest CompiledManifest) error {
	return validateCompiledSourceWithPackExtensions(directory, source, manifest, "")
}

// validateCompiledSourceWithPackExtensions verifies retained files against authored source or embedded pack extensions.
func validateCompiledSourceWithPackExtensions(directory string, source Bundle, manifest CompiledManifest, packExtensionsDir string) error {
	_, err := existingDirectory(filepath.Join(directory, filepath.FromSlash(manifest.SourceDirectory)))
	if err != nil {
		return fmt.Errorf("resolve compiled source directory: %w", err)
	}
	resolvedPackExtensions := ""
	if packExtensionsDir != "" {
		// Canonicalize symlinks (such as /var -> /private/var on macOS) to match containedRegularFile checks.
		resolvedPackExtensions, err = existingDirectory(packExtensionsDir)
		if err != nil {
			return fmt.Errorf("resolve pack extensions directory: %w", err)
		}
	}
	currentDigest, err := digestDirectory(source.Directory)
	if err != nil {
		return fmt.Errorf("digest source bundle: %w", err)
	}
	if currentDigest != source.Digest {
		return fmt.Errorf("source bundle changed during compilation: %q does not match %q", currentDigest, source.Digest)
	}
	// Python owns content selection. Go verifies every retained byte against its
	// original source (or embedded pack extension root); validateCompiledFiles checks the copy.
	for _, record := range manifest.Files {
		relative, retained := strings.CutPrefix(record.Path, manifest.SourceDirectory+"/")
		if !retained {
			continue
		}
		if err := validateCompiledSourceRecord(source.Directory, resolvedPackExtensions, relative, record); err != nil {
			return fmt.Errorf("compiled source differs from authored source: %w", err)
		}
	}
	return nil
}

// validateCompiledSourceRecord checks authored files against sourceRoot and pack-owned extensions against packExtensionsDir.
func validateCompiledSourceRecord(sourceRoot, packExtensionsDir, relative string, record CompiledFile) error {
	if extRel, ok := strings.CutPrefix(relative, "extensions/"); ok && packExtensionsDir != "" {
		// Pack-owned extensions live in the materialized pack cache rather than the authored repo.
		if _, err := os.Lstat(filepath.Join(packExtensionsDir, filepath.FromSlash(extRel))); err == nil {
			record.Path = extRel
			return validateCompiledRecordFile(packExtensionsDir, record)
		}
	}
	// Custom unit declarations are generated in the compiler cache, then
	// staged under the resource folders to bind tool, task, cron, and hook identities.
	if generatedUnitDeclaration.MatchString(relative) {
		relative = ".harnest/units/.declarations/" + relative
	}
	record.Path = relative
	return validateCompiledRecordFile(sourceRoot, record)
}

func validateCompiledFiles(directory string, files []CompiledFile) (map[string]struct{}, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("compiled manifest files cannot be empty")
	}
	seen := make(map[string]struct{}, len(files))
	previous := ""
	for index, record := range files {
		if err := validateCompiledRecordMetadata(index, previous, record); err != nil {
			return nil, err
		}
		previous = record.Path
		seen[record.Path] = struct{}{}
		if err := validateCompiledRecordFile(directory, record); err != nil {
			return nil, err
		}
	}
	return seen, nil
}

func validateCompiledRecordMetadata(index int, previous string, record CompiledFile) error {
	if !validCompiledPath(record.Path) {
		return fmt.Errorf("compiled manifest file %d has unsafe path %q", index, record.Path)
	}
	if index > 0 && record.Path <= previous {
		return fmt.Errorf("compiled manifest files must be strictly sorted by path")
	}
	if len(record.SHA256) != 64 {
		return fmt.Errorf("compiled manifest file %q has invalid sha256", record.Path)
	}
	if _, err := hex.DecodeString(record.SHA256); err != nil {
		return fmt.Errorf("compiled manifest file %q has invalid sha256: %w", record.Path, err)
	}
	if record.Size < 0 {
		return fmt.Errorf("compiled manifest file %q has negative size", record.Path)
	}
	return nil
}

func validateCompiledRecordFile(directory string, record CompiledFile) error {
	filePath, err := containedRegularFile(directory, filepath.Join(directory, filepath.FromSlash(record.Path)))
	if err != nil {
		return fmt.Errorf("invalid compiled file %q: %w", record.Path, err)
	}
	actualHash, actualSize, err := hashFile(filePath)
	if err != nil {
		return err
	}
	if actualHash != record.SHA256 || actualSize != record.Size {
		return fmt.Errorf("compiled file %q does not match manifest hash and size", record.Path)
	}
	return nil
}

func requireCompiledFiles(seen map[string]struct{}) error {
	for _, required := range []string{"__init__.py", "agent.py", "source/config.yaml", "source/agent-card.yaml", "source/instructions.md"} {
		if _, exists := seen[required]; !exists {
			return fmt.Errorf("compiled manifest is missing required file %q", required)
		}
	}
	return nil
}

// compiledManifestDigest binds files and canonical runtime capability metadata.
func compiledManifestDigest(files []CompiledFile, interfaces CompiledInterfaces, extensions []CompiledExtension, tasks []CompiledTask, crons []CompiledCron, dependencies []string) string {
	aggregate := sha256.New()
	for _, record := range files {
		_, _ = io.WriteString(aggregate, record.Path)
		_, _ = io.WriteString(aggregate, "\x00")
		_, _ = io.WriteString(aggregate, record.SHA256)
		_, _ = io.WriteString(aggregate, "\x00")
		_, _ = io.WriteString(aggregate, strconv.FormatInt(record.Size, 10))
		_, _ = io.WriteString(aggregate, "\n")
	}
	// Interface policy changes executable artifact behavior, so it belongs in
	// the same immutable identity as runtime extensions, tasks, and schedules.
	writeCompiledDigestField(aggregate, "interface.cli", strconv.FormatBool(interfaces.CLI))
	for _, extension := range extensions {
		// The manifest is not one of its own file records, so extension provenance
		// needs explicit framing inside the verified aggregate identity.
		writeCompiledDigestField(aggregate, "extension.name", extension.Name)
		writeCompiledDigestField(aggregate, "extension.version", extension.Version)
		writeCompiledDigestField(aggregate, "extension.digest", extension.Digest)
		writeCompiledDigestField(aggregate, "extension.requires", strconv.Itoa(len(extension.Requires)))
		for _, dependency := range extension.Requires {
			writeCompiledDigestField(aggregate, "extension.require", dependency)
		}
		writeCompiledDigestField(aggregate, "extension.capabilities", strconv.Itoa(len(extension.Capabilities)))
		for _, capability := range extension.Capabilities {
			writeCompiledDigestField(aggregate, "extension.capability", capability)
		}
		writeCompiledDigestField(aggregate, "extension.dependencies", strconv.Itoa(len(extension.Dependencies)))
		for _, requirement := range extension.Dependencies {
			writeCompiledDigestField(aggregate, "extension.dependency", requirement)
		}
	}
	for _, task := range tasks {
		writeCompiledDigestField(aggregate, "task.name", task.Name)
		writeCompiledDigestField(aggregate, "task.source", task.Source)
		writeCompiledDigestField(aggregate, "task.queue", task.Queue)
		writeCompiledDigestField(aggregate, "task.max_retries", strconv.Itoa(task.MaxRetries))
	}
	for _, cron := range crons {
		writeCompiledDigestField(aggregate, "cron.name", cron.Name)
		writeCompiledDigestField(aggregate, "cron.source", cron.Source)
		writeCompiledDigestField(aggregate, "cron.schedule", cron.Schedule)
		writeCompiledDigestField(aggregate, "cron.timezone", cron.Timezone)
		writeCompiledDigestField(aggregate, "cron.task", cron.Task)
	}
	for _, dependency := range dependencies {
		writeCompiledDigestField(aggregate, "runtime.dependency", dependency)
	}
	return "sha256:" + hex.EncodeToString(aggregate.Sum(nil))
}

// writeCompiledDigestField uses length framing shared with the Python compiler.
func writeCompiledDigestField(writer io.Writer, label, value string) {
	_, _ = io.WriteString(writer, label)
	_, _ = io.WriteString(writer, "\x00")
	_, _ = io.WriteString(writer, strconv.Itoa(len([]byte(value))))
	_, _ = io.WriteString(writer, ":")
	_, _ = io.WriteString(writer, value)
	_, _ = io.WriteString(writer, "\n")
}

func validCompiledPath(value string) bool {
	return value != "" && value != "." && !path.IsAbs(value) && path.Clean(value) == value &&
		!strings.HasPrefix(value, "../") && !strings.Contains(value, "\\") &&
		value != compiledManifestFilename && value != compiledServerConfigFilename
}

func hashFile(filePath string) (string, int64, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, fmt.Errorf("open compiled file %s: %w", filePath, err)
	}
	hash := sha256.New()
	size, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil {
		return "", 0, fmt.Errorf("hash compiled file %s: %w", filePath, copyErr)
	}
	if closeErr != nil {
		return "", 0, fmt.Errorf("close compiled file %s: %w", filePath, closeErr)
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

func validateCompiledFileSet(directory string, expected map[string]struct{}) error {
	actual := make(map[string]struct{}, len(expected))
	err := filepath.WalkDir(directory, collectCompiledFile(directory, actual))
	if err != nil {
		return fmt.Errorf("inspect compiled artifact: %w", err)
	}
	for filePath := range actual {
		if _, exists := expected[filePath]; !exists {
			return fmt.Errorf("compiled artifact contains unmanifested file %q", filePath)
		}
	}
	return nil
}

func collectCompiledFile(directory string, actual map[string]struct{}) fs.WalkDirFunc {
	return func(filePath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if filePath == directory || entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("compiled artifact contains symlink %s", filePath)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("compiled artifact contains non-regular file %s", filePath)
		}
		relative, err := filepath.Rel(directory, filePath)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		// server.yaml is intentionally mutable deployment policy. Every other
		// runtime file remains immutable and covered by the manifest digest.
		if relative != compiledManifestFilename && relative != compiledServerConfigFilename {
			actual[relative] = struct{}{}
		}
		return nil
	}
}

func compiledManifestsEqual(left, right CompiledManifest) bool {
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}
