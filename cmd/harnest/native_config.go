// Merges config.yaml sections into compiled agent-ir documents and stages optional embedded Python project dependencies.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
)

// mergeBundleConfigIntoIR applies all config.yaml runtime sections onto doc while preserving existing IR defaults.
func mergeBundleConfigIntoIR(doc *agentir.Document, bundle engine.Bundle) {
	mergeServerSettingsIntoIR(&doc.Runtime.Server, bundle.Config.Server)
	mergeProtectedStatePrefixesIntoIR(&doc.Runtime.Server, bundle.Directory)
	mergeStorageSettingsIntoIR(&doc.Runtime.Storage, bundle.Config.Spec.Storage)
	mergeTelemetrySettingsIntoIR(&doc.Runtime.Telemetry, bundle.Config.Spec.Telemetry)
	mergeAuthSettingsIntoIR(&doc.Runtime, bundle.Config.Spec.Auth)
	mergePermissionsIntoIR(&doc.Runtime, bundle.Config.Spec.Permissions)
	mergeSecretsIntoIR(&doc.Runtime, bundle.Config.Spec.Secrets)
	mergeLearningIntoIR(&doc.Runtime, bundle.Config.Spec.Learning)
	mergePythonRuntimeIntoIR(&doc.Runtime.Python, bundle.Config.Spec.Runtime)
}

// mergeProtectedStatePrefixesIntoIR reads protectedStatePrefixes from config.yaml or legacy server.yaml into IR.
func mergeProtectedStatePrefixesIntoIR(dst *agentir.ServerRuntimeSpec, bundleDir string) {
	if strings.TrimSpace(bundleDir) == "" {
		return
	}
	if prefixes := readProtectedPrefixesFromFile(filepath.Join(bundleDir, "config.yaml"), true); len(prefixes) > 0 {
		dst.ProtectedStatePrefixes = prefixes
		return
	}
	if prefixes := readProtectedPrefixesFromFile(filepath.Join(bundleDir, "server.yaml"), false); len(prefixes) > 0 {
		dst.ProtectedStatePrefixes = prefixes
	}
}

// rawProtectedPrefixesDoc captures camelCase and snake_case protectedStatePrefixes fields from YAML.
type rawProtectedPrefixesDoc struct {
	ProtectedStatePrefixes      []string `yaml:"protectedStatePrefixes"`
	ProtectedStatePrefixesSnake []string `yaml:"protected_state_prefixes"`
	Server                      *struct {
		ProtectedStatePrefixes      []string `yaml:"protectedStatePrefixes"`
		ProtectedStatePrefixesSnake []string `yaml:"protected_state_prefixes"`
	} `yaml:"server"`
}

// readProtectedPrefixesFromFile parses protectedStatePrefixes from config.yaml (server block) or server.yaml.
func readProtectedPrefixesFromFile(path string, serverOnly bool) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc rawProtectedPrefixesDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	if doc.Server != nil {
		if list := firstNonEmptySlice(doc.Server.ProtectedStatePrefixes, doc.Server.ProtectedStatePrefixesSnake); len(list) > 0 {
			return append([]string(nil), list...)
		}
	}
	// Ignore root-level keys in config.yaml because Agent config nests server settings under `server:`.
	if serverOnly {
		return nil
	}
	return append([]string(nil), firstNonEmptySlice(doc.ProtectedStatePrefixes, doc.ProtectedStatePrefixesSnake)...)
}

// firstNonEmptySlice returns a when non-empty, otherwise b.
func firstNonEmptySlice(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

// mergePythonRuntimeIntoIR overlays explicit Python version and packaging preferences from config.yaml.
func mergePythonRuntimeIntoIR(dst *agentir.PythonRuntimeSpec, src engine.PythonRuntime) {
	// Preserve IR-detected version unless config.yaml declares an explicit override.
	if v := strings.TrimSpace(src.Version); v != "" {
		version := v
		dst.Version = &version
	}
	// Preserve IR-detected packaging unless config.yaml declares an explicit override.
	if p := strings.TrimSpace(src.Packaging); p != "" {
		dst.Packaging = p
	}
}

// mergeServerSettingsIntoIR copies protocol toggles, limits, timeouts, bind settings, principal, and TLS into doc.Runtime.Server.
func mergeServerSettingsIntoIR(dst *agentir.ServerRuntimeSpec, src *engine.AgentServerSettings) {
	// Leave IR server defaults untouched when config.yaml omits the server block.
	if src == nil {
		return
	}
	applyServerBoolToggle(&dst.A2A, src.A2A)
	applyServerBoolToggle(&dst.AGUI, src.AGUI)
	applyServerBoolToggle(&dst.Live, src.Live)
	applyServerBoolToggle(&dst.OpenAPI, src.OpenAPI)
	applyServerBoolToggle(&dst.FrameworkServer, src.FrameworkServer)
	// Honor server.playground.enabled when declared.
	if src.Playground != nil {
		applyServerBoolToggle(&dst.Playground, src.Playground.Enabled)
	}
	mergeServerTopLevelFieldsIntoIR(dst, src)
	mergeServerLimitsIntoIR(dst, src.Limits)
	mergeServerHTTPIntoIR(dst, src.HTTP)
	mergeServerTLSIntoIR(dst, src.TLS)
}

// mergeServerTopLevelFieldsIntoIR copies direct server.host, port, allowRemote, maxConcurrentRequests, and agentPrincipal fields.
func mergeServerTopLevelFieldsIntoIR(dst *agentir.ServerRuntimeSpec, src *engine.AgentServerSettings) {
	applyServerStringField(&dst.Host, src.Host)
	applyServerPortField(&dst.Port, src.Port)
	applyServerBoolToggle(&dst.AllowRemote, src.AllowRemote)
	applyServerPositiveIntField(&dst.MaxConcurrentRequests, src.MaxConcurrentRequests)
	applyServerStringField(&dst.AgentPrincipal, src.AgentPrincipal)
}

// applyServerStringField updates dst when raw is a non-empty string after trimming.
func applyServerStringField(dst **string, raw any) {
	s, ok := raw.(string)
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(s)
	// Ignore empty strings so existing IR defaults stay intact.
	if trimmed != "" {
		*dst = &trimmed
	}
}

// applyServerPortField updates dst when raw parses to a valid TCP port (1-65535).
func applyServerPortField(dst **int, raw any) {
	if p, ok := parseConfigInt64(raw); ok && p >= 1 && p <= 65535 {
		port := int(p)
		*dst = &port
	}
}

// applyServerPositiveIntField updates dst when raw parses to a strictly positive integer.
func applyServerPositiveIntField(dst **int, raw any) {
	if n, ok := parseConfigInt64(raw); ok && n > 0 {
		val := int(n)
		*dst = &val
	}
}

// applyServerBoolToggle updates dst only when raw decodes cleanly to a boolean toggle.
func applyServerBoolToggle(dst *bool, raw any) {
	if on, ok := serverFeatureEnabled(raw); ok {
		*dst = on
	}
}

// mergeServerLimitsIntoIR copies positive maxRequestBytes limits from config.yaml.
func mergeServerLimitsIntoIR(dst *agentir.ServerRuntimeSpec, limits *engine.AgentServerLimits) {
	if limits == nil {
		return
	}
	if n, ok := parseConfigInt64(limits.MaxRequestBytes); ok && n > 0 {
		limit := n
		dst.MaxRequestBytes = &limit
	}
}

// mergeServerHTTPIntoIR copies host, port, allowRemote, maxConcurrentRequests, and requestTimeoutSeconds from server.http.
func mergeServerHTTPIntoIR(dst *agentir.ServerRuntimeSpec, h *engine.AgentHTTPSettings) {
	if h == nil {
		return
	}
	applyServerStringField(&dst.Host, h.Host)
	applyServerPortField(&dst.Port, h.Port)
	applyServerBoolToggle(&dst.AllowRemote, h.AllowRemote)
	applyServerPositiveIntField(&dst.MaxConcurrentRequests, h.MaxConcurrentRequests)
	if secs, ok := parseConfigFloat64(h.RequestTimeoutSeconds); ok && secs > 0 {
		timeout := secs
		dst.RequestTimeoutSeconds = &timeout
	}
}

// mergeServerTLSIntoIR copies server.tls certFile, keyFile, caCerts, and clientAuth into doc.Runtime.Server.TLS.
func mergeServerTLSIntoIR(dst *agentir.ServerRuntimeSpec, tls *engine.ServerTLSSpec) {
	if tls == nil {
		return
	}
	cert, _ := trimmedConfigString(tls.CertFile)
	key, _ := trimmedConfigString(tls.KeyFile)
	ca, hasCA := trimmedConfigString(tls.CACerts)
	clientAuth, _ := trimmedConfigString(tls.ClientAuth)
	// Skip creating an empty TLS block when none of the TLS fields are populated.
	if cert == "" && key == "" && !hasCA && clientAuth == "" {
		return
	}
	spec := &agentir.TLSRuntimeSpec{
		CertFile:   cert,
		KeyFile:    key,
		ClientAuth: clientAuth,
	}
	if hasCA {
		spec.CACerts = &ca
	}
	dst.TLS = spec
}

// trimmedConfigString extracts a trimmed non-empty string from an untyped YAML scalar.
func trimmedConfigString(raw any) (string, bool) {
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	return trimmed, trimmed != ""
}

// mergeStorageSettingsIntoIR overlays declarative storage backend configs onto doc.Runtime.Storage.
func mergeStorageSettingsIntoIR(dst *agentir.StorageRuntimeSpec, src *engine.StorageSettings) {
	// Skip when config.yaml does not declare a storage section.
	if src == nil {
		return
	}
	dst.Sessions = pickStorageBackend(dst.Sessions, src.Sessions)
	dst.Durability = pickStorageBackend(dst.Durability, src.Durability)
	dst.Assets = pickStorageBackend(dst.Assets, src.Assets)
	dst.Memory = pickStorageBackend(dst.Memory, src.Memory)
	dst.Feedback = pickStorageBackend(dst.Feedback, src.Feedback)
	dst.Evals = pickStorageBackend(dst.Evals, src.Evals)
	mergeCustomStorageBackends(dst, src.Custom)
}

// pickStorageBackend converts a config.yaml backend entry when provided, else retains the existing IR entry.
func pickStorageBackend(existing *agentir.StorageBackendSpec, src *engine.StorageBackendConfig) *agentir.StorageBackendSpec {
	if src == nil || strings.TrimSpace(src.Kind) == "" {
		return existing
	}
	return toIRStorageBackend(*src)
}

// toIRStorageBackend maps one engine StorageBackendConfig into its canonical IR representation.
func toIRStorageBackend(src engine.StorageBackendConfig) *agentir.StorageBackendSpec {
	spec := &agentir.StorageBackendSpec{Kind: strings.TrimSpace(src.Kind)}
	if urlEnv := strings.TrimSpace(src.URLEnv); urlEnv != "" {
		spec.URLEnv = &urlEnv
	}
	if path := strings.TrimSpace(src.Path); path != "" {
		spec.Path = &path
	}
	return spec
}

// mergeCustomStorageBackends merges named custom storage backends from config.yaml into dst.Custom.
func mergeCustomStorageBackends(dst *agentir.StorageRuntimeSpec, custom map[string]engine.StorageBackendConfig) {
	if len(custom) == 0 {
		return
	}
	if dst.Custom == nil {
		dst.Custom = make(map[string]agentir.StorageBackendSpec, len(custom))
	}
	for name, cfg := range custom {
		// Ignore incomplete custom backend entries with no kind.
		if strings.TrimSpace(cfg.Kind) == "" {
			continue
		}
		dst.Custom[name] = *toIRStorageBackend(cfg)
	}
}

// mergeTelemetrySettingsIntoIR copies OpenTelemetry enablement and endpoint env reference into doc.Runtime.Telemetry.
func mergeTelemetrySettingsIntoIR(dst *agentir.TelemetryRuntimeSpec, src *engine.TelemetryConfig) {
	if src == nil {
		return
	}
	dst.Enabled = src.Enabled
	if endpointEnv := strings.TrimSpace(src.EndpointEnv); endpointEnv != "" {
		dst.EndpointEnv = &endpointEnv
	}
}

// mergeAuthSettingsIntoIR overlays config.yaml authentication settings onto doc.Runtime.Auth.
func mergeAuthSettingsIntoIR(dst *agentir.RuntimeSpec, src *engine.AuthSettings) {
	// Keep IR auth settings intact when config.yaml omits spec.auth.
	if src == nil {
		return
	}
	auth := &agentir.AuthRuntimeSpec{
		Mode:      strings.TrimSpace(src.Mode),
		RequirePQ: src.RequirePQ,
	}
	if tokenEnv := strings.TrimSpace(src.TokenEnv); tokenEnv != "" {
		auth.TokenEnv = &tokenEnv
	}
	if header := strings.TrimSpace(src.HeaderName); header != "" {
		auth.HeaderName = &header
	}
	if jwksEnv := strings.TrimSpace(src.JWKSURLEnv); jwksEnv != "" {
		auth.JWKSURLEnv = &jwksEnv
	}
	if len(src.RequiredClaims) > 0 {
		auth.RequiredClaims = cloneStringMap(src.RequiredClaims)
	}
	dst.Auth = auth
}

// mergePermissionsIntoIR copies outbound network and filesystem permission lists into doc.Runtime.Permissions.
func mergePermissionsIntoIR(dst *agentir.RuntimeSpec, src engine.Permissions) {
	hasNet := len(src.Network.Outbound) > 0
	hasRO := len(src.Filesystem.ReadOnly) > 0
	hasRW := len(src.Filesystem.ReadWrite) > 0
	// Avoid allocating an empty permissions object when config.yaml declares no bounds.
	if !hasNet && !hasRO && !hasRW {
		return
	}
	dst.Permissions = &agentir.PermissionsSpec{
		NetworkOutbound:     append([]string(nil), src.Network.Outbound...),
		FilesystemReadOnly:  append([]string(nil), src.Filesystem.ReadOnly...),
		FilesystemReadWrite: append([]string(nil), src.Filesystem.ReadWrite...),
	}
}

// mergeSecretsIntoIR copies secretRef bindings into doc.Runtime.Secrets in deterministic order.
func mergeSecretsIntoIR(dst *agentir.RuntimeSpec, src []engine.SecretBinding) {
	if len(src) == 0 {
		return
	}
	out := make([]agentir.SecretBindingSpec, 0, len(src))
	for _, s := range src {
		out = append(out, agentir.SecretBindingSpec{
			EnvironmentVariable: s.EnvironmentVariable,
			SecretRef:           s.SecretRef,
		})
	}
	dst.Secrets = out
}

// mergeLearningIntoIR translates config.yaml spec.learning.skills policy onto doc.Runtime.Learning.
func mergeLearningIntoIR(dst *agentir.RuntimeSpec, src *engine.AgentLearning) {
	if src == nil {
		return
	}
	if enabled, ok := src.Skills.(bool); ok {
		dst.Learning = &agentir.LearningRuntimeSpec{SkillsEnabled: enabled}
		return
	}
	fields, ok := src.Skills.(map[string]any)
	if !ok {
		return
	}
	dst.Learning = decodeLearningPolicy(fields)
}

// decodeLearningPolicy converts a detailed spec.learning.skills YAML map into LearningRuntimeSpec.
func decodeLearningPolicy(fields map[string]any) *agentir.LearningRuntimeSpec {
	spec := &agentir.LearningRuntimeSpec{}
	if v, ok := fields["enabled"].(bool); ok {
		spec.SkillsEnabled = v
	}
	if v, ok := fields["requireOutcome"].(bool); ok {
		spec.RequireOutcome = v
	}
	if n, ok := parseConfigInt64(fields["minSuccessfulRuns"]); ok && n > 0 {
		spec.MinSuccessfulRuns = int(n)
	}
	if v, ok := fields["scope"].(string); ok {
		spec.Scope = strings.TrimSpace(v)
	}
	if v, ok := fields["approval"].(string); ok {
		spec.Approval = strings.TrimSpace(v)
	}
	if v, ok := fields["evaluation"].(string); ok {
		spec.Evaluation = strings.TrimSpace(v)
	}
	return spec
}

// cloneStringMap returns a shallow copy of a string map so IR mutations do not alias bundle config.
func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// shouldUseDeclarativeBundle reports whether a zero-code native bundle loads via agentir.LoadDeclarativeBundle.
func shouldUseDeclarativeBundle(bundle engine.Bundle, hasExplicit bool) bool {
	// Defer to explicit CLI or config.yaml module:symbol entrypoints.
	if hasExplicit {
		return false
	}
	// Defer to Go app or Python IR emission when a programmatic root or Go lifecycle/extension exists.
	if hasNativeGoApp(bundle.Directory) || fileExists(filepath.Join(bundle.Directory, "agent.py")) {
		return false
	}
	return fileExists(filepath.Join(bundle.Directory, "instructions.md"))
}

// nativePythonRequirements mirrors the Python pack's base requirements and explicitly selected extras.
func nativePythonRequirements(bundleDir string) ([]string, error) {
	selection, err := readCompileSelection(bundleDir)
	if err != nil {
		return nil, err
	}
	project := filepath.Join(bundleDir, "pyproject.toml")
	// Plain stdlib workers can run without a Python project manifest.
	if !fileExists(project) && len(selection.Extras) == 0 {
		return nil, nil
	}
	document, err := readProjectDocument(project, "native agent")
	if err != nil {
		return nil, err
	}
	base, err := projectDocumentRequirements(document, "native agent")
	if err != nil {
		return nil, err
	}
	extras, err := compileExtraRequirements(document, selection.Extras)
	if err != nil {
		return nil, err
	}
	return uniqueSorted(append(base, extras...)), nil
}

// stagePythonProjectDeps installs third-party pyproject.toml dependencies into the staged embedded CPython runtime.
func (a *application) stagePythonProjectDeps(
	command *cobra.Command,
	bundleDir, runtimeDir, uv string,
	options packPythonOptions,
) error {
	requirements, err := nativePythonRequirements(bundleDir)
	if err != nil || len(requirements) == 0 {
		return err
	}
	pyBin := findStagedPythonBinary(filepath.Join(runtimeDir, "python"))
	if pyBin == "" {
		return fmt.Errorf("embedded Python interpreter missing")
	}
	siteDir := filepath.Join(runtimeDir, "site-packages")
	if err := os.MkdirAll(siteDir, 0755); err != nil {
		return err
	}
	args := buildPythonDepsInstallArgs(requirements, pyBin, siteDir, uv, options)
	tool := uv
	if tool == "" {
		tool = pyBin
	}
	proc := a.system.commandContext(command.Context(), tool, args...)
	proc.Dir = bundleDir
	// A self-contained executable must never silently ship with missing dependencies.
	if err := runCommand(proc, command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr()); err != nil {
		return fmt.Errorf("stage embedded Python dependencies: %w", err)
	}
	return nil
}

// findStagedPythonBinary locates the Python executable inside a dereferenced embedded CPython tree.
func findStagedPythonBinary(pythonRoot string) string {
	candidates := []string{
		filepath.Join(pythonRoot, "bin", "python3"),
		filepath.Join(pythonRoot, "bin", "python"),
		filepath.Join(pythonRoot, "python.exe"),
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

// buildPythonDepsInstallArgs constructs uv or pip target install arguments honoring offline mirrors when supplied.
func buildPythonDepsInstallArgs(requirements []string, pyBin, siteDir, uv string, options packPythonOptions) []string {
	// Resolve the declared runtime requirements and their transitive dependencies,
	// without building a second copy of the agent as an installed wheel.
	args := []string{"-m", "pip", "install", "--target", siteDir}
	flag := "--index-url"
	if uv != "" {
		args = []string{"pip", "install", "--python", pyBin, "--target", siteDir}
		flag = "--default-index"
	}
	args = appendMirrorFlag(args, flag, options.mirror)
	return append(append(args, "--"), requirements...)
}

// appendMirrorFlag attaches an explicit package index URL when provided.
func appendMirrorFlag(args []string, flag, mirror string) []string {
	if trimmed := strings.TrimSpace(mirror); trimmed != "" {
		return append(args, flag, trimmed)
	}
	return args
}
