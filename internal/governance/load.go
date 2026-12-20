// Package governance loads, validates, and hashes pack.yaml manifests and referenced hook assets.
package governance

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
)

const packManifestFile = "pack.yaml"

var hookIDPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,62}$`)

// LoadPacks reads and validates multiple pack directories in order.
func LoadPacks(dirs []string) ([]*LoadedPack, error) {
	out := make([]*LoadedPack, 0, len(dirs))
	for _, dir := range dirs {
		trimmed := strings.TrimSpace(dir)
		// Ignore empty entries so callers can pass optional flag slices safely.
		if trimmed == "" {
			continue
		}
		pack, err := LoadPack(trimmed)
		if err != nil {
			return nil, err
		}
		out = append(out, pack)
	}
	return out, nil
}

// LoadPack reads pack.yaml from dir, validates manifest and governance rules, and computes a deterministic content digest.
func LoadPack(dir string) (*LoadedPack, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve pack dir %s: %w", dir, err)
	}
	manifestPath := filepath.Join(absDir, packManifestFile)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", manifestPath, err)
	}
	manifest, err := parsePackManifest(manifestPath, data)
	if err != nil {
		return nil, err
	}
	if err := validateGovernanceSpec(absDir, manifest.Governance); err != nil {
		return nil, fmt.Errorf("%s: %w", manifestPath, err)
	}
	digest, err := computeDirDigest(absDir)
	if err != nil {
		return nil, fmt.Errorf("digest pack %s: %w", absDir, err)
	}
	return &LoadedPack{Dir: absDir, Digest: digest, Manifest: manifest}, nil
}

// parsePackManifest strictly decodes YAML bytes and verifies required pack identity fields.
func parsePackManifest(path string, data []byte) (PackManifest, error) {
	var m PackManifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return PackManifest{}, fmt.Errorf("parse %s: %w", path, err)
	}
	// Require canonical apiVersion, name, and version fields on every pack.
	if m.APIVersion != "harnest.dev/pack/v1" || strings.TrimSpace(m.Name) == "" || strings.TrimSpace(m.Version) == "" {
		return PackManifest{}, fmt.Errorf("%s: requires apiVersion harnest.dev/pack/v1, name, and version", path)
	}
	// Default the stamped CLI command name to the pack name when omitted.
	if strings.TrimSpace(m.Command) == "" {
		m.Command = m.Name
	}
	return m, nil
}

// validateGovernanceSpec checks declarative rules and custom Go/WASM/Python/process hook declarations.
func validateGovernanceSpec(packDir string, spec *GovernanceSpec) error {
	// Packs without a governance block remain valid resource/branding packs.
	if spec == nil {
		return nil
	}
	if err := validateEnforcement(spec.Enforcement); err != nil {
		return err
	}
	if err := validateAuthSpec(spec.Auth); err != nil {
		return err
	}
	if err := validateToolsSpec(spec.Tools); err != nil {
		return err
	}
	if err := validateModelsSpec(spec.Models); err != nil {
		return err
	}
	if err := validateOutputSpec(spec.Output); err != nil {
		return err
	}
	return validatePackHooks(packDir, spec.Hooks)
}

// validateEnforcement accepts empty, strict, or warn enforcement modes.
func validateEnforcement(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "strict", "warn":
		return nil
	default:
		return fmt.Errorf("governance.enforcement: unsupported value %q (expected strict or warn)", mode)
	}
}

// validateAuthSpec checks that pack auth mode matches supported runtime authenticators.
func validateAuthSpec(auth *agentir.AuthRuntimeSpec) error {
	if auth == nil || strings.TrimSpace(auth.Mode) == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(auth.Mode)) {
	case "anonymous", "bearer_env", "header", "jwt_jwks":
		return nil
	default:
		return fmt.Errorf("governance.auth.mode: unsupported mode %q", auth.Mode)
	}
}

// validateToolsSpec validates tool allow/deny globs and approval rule entries.
func validateToolsSpec(tools *agentir.ToolGovernanceSpec) error {
	if tools == nil {
		return nil
	}
	if err := validateGlobs("governance.tools.allow", tools.Allow); err != nil {
		return err
	}
	if err := validateGlobs("governance.tools.deny", tools.Deny); err != nil {
		return err
	}
	for i, rule := range tools.RequireApproval {
		if err := validateApprovalRuleSpec(i, rule); err != nil {
			return err
		}
	}
	return nil
}

// validateApprovalRuleSpec verifies an approval rule declares valid tool globs and onDeny action.
func validateApprovalRuleSpec(idx int, rule agentir.GovernanceApprovalRule) error {
	label := fmt.Sprintf("governance.tools.requireApproval[%d]", idx)
	if len(rule.Tools) == 0 {
		return fmt.Errorf("%s.tools must be non-empty", label)
	}
	if err := validateGlobs(label+".tools", rule.Tools); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(rule.OnDeny)) {
	case "", "tell_model", "end_run":
		return nil
	default:
		return fmt.Errorf("%s.onDeny: unsupported value %q (expected tell_model or end_run)", label, rule.OnDeny)
	}
}

// validateModelsSpec validates provider/model glob allowlists and optional token budget ceilings.
func validateModelsSpec(models *agentir.ModelGovernanceSpec) error {
	if models == nil {
		return nil
	}
	if err := validateGlobs("governance.models.allowedProviders", models.AllowedProviders); err != nil {
		return err
	}
	if err := validateGlobs("governance.models.allowedModels", models.AllowedModels); err != nil {
		return err
	}
	return validateTokenPolicyBounds(models.TokenPolicy)
}

// validateTokenPolicyBounds checks positive token limits and supported onExceed behavior.
func validateTokenPolicyBounds(tp *agentir.TokenPolicySpec) error {
	if tp == nil {
		return nil
	}
	if tp.MaxInputTokens != nil && *tp.MaxInputTokens < 1 {
		return fmt.Errorf("governance.models.tokenPolicy.maxInputTokens must be >= 1")
	}
	if tp.MaxOutputTokens != nil && *tp.MaxOutputTokens < 1 {
		return fmt.Errorf("governance.models.tokenPolicy.maxOutputTokens must be >= 1")
	}
	if tp.MaxTotalTokens != nil && *tp.MaxTotalTokens < 1 {
		return fmt.Errorf("governance.models.tokenPolicy.maxTotalTokens must be >= 1")
	}
	if tp.OnExceed != nil {
		switch strings.ToLower(strings.TrimSpace(*tp.OnExceed)) {
		case "", "error", "truncate", "compact", "warn":
		default:
			return fmt.Errorf("governance.models.tokenPolicy.onExceed: unsupported value %q", *tp.OnExceed)
		}
	}
	return nil
}

// validateOutputSpec checks AgentMetadataMode when configured on pack output policy.
func validateOutputSpec(out *agentir.OutputPolicySpec) error {
	if out == nil || out.AgentMetadataMode == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(*out.AgentMetadataMode)) {
	case "", "suppress", "normalized", "raw":
		return nil
	default:
		return fmt.Errorf("governance.output.agentMetadataMode: unsupported value %q", *out.AgentMetadataMode)
	}
}

// validateGlobs rejects empty or syntactically invalid path.Match patterns.
func validateGlobs(label string, patterns []string) error {
	for i, pat := range patterns {
		if strings.TrimSpace(pat) == "" {
			return fmt.Errorf("%s[%d] must be non-empty", label, i)
		}
		if _, err := path.Match(strings.TrimSpace(pat), "sample"); err != nil {
			return fmt.Errorf("%s[%d] invalid glob %q: %w", label, i, pat, err)
		}
	}
	return nil
}

// validatePackHooks verifies canonical lifecycle phase names, hook IDs, unit kinds, and asset containment.
func validatePackHooks(packDir string, hooks map[string][]PackHookSpec) error {
	for phase, list := range hooks {
		// Reject unknown phase names so typos fail immediately during pack validation.
		if !IsValidHookPhase(phase) {
			return fmt.Errorf("governance.hooks: unsupported phase %q", phase)
		}
		for i, h := range list {
			if err := validateSinglePackHook(packDir, phase, i, h); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateSinglePackHook checks identity, runtime kind, mode, timeout, and file path containment for one hook.
func validateSinglePackHook(packDir, phase string, idx int, h PackHookSpec) error {
	label := fmt.Sprintf("governance.hooks.%s[%d]", phase, idx)
	if !hookIDPattern.MatchString(strings.TrimSpace(h.ID)) {
		return fmt.Errorf("%s.id %q must match %s", label, h.ID, hookIDPattern.String())
	}
	if h.TimeoutSeconds != nil && *h.TimeoutSeconds < 1 {
		return fmt.Errorf("%s.timeoutSeconds must be >= 1", label)
	}
	return validatePackHookRuntime(packDir, label, h)
}

// validatePackHookRuntime checks kind-specific required fields and verifies referenced files exist inside packDir.
func validatePackHookRuntime(packDir, label string, h PackHookSpec) error {
	kind := strings.ToLower(strings.TrimSpace(h.Kind))
	switch kind {
	case "go", "wasm", "python":
		return validatePackHookFile(packDir, label, kind, h.Path, h.Mode)
	case "process":
		if len(h.Command) == 0 || strings.TrimSpace(h.Command[0]) == "" {
			return fmt.Errorf("%s.command is required for kind=process", label)
		}
		return validateHookMode(label, h.Mode)
	default:
		return fmt.Errorf("%s.kind %q unsupported (expected go, wasm, python, or process)", label, h.Kind)
	}
}

// validatePackHookFile ensures a pack hook path stays inside packDir (no traversal/symlink escape) and exists.
func validatePackHookFile(packDir, label, kind, rel, mode string) error {
	if strings.TrimSpace(rel) == "" {
		return fmt.Errorf("%s.path is required for kind=%s", label, kind)
	}
	resolved, err := ResolveSafePackPath(packDir, rel)
	if err != nil {
		return fmt.Errorf("%s.path: %w", label, err)
	}
	if _, err := os.Stat(resolved); err != nil {
		return fmt.Errorf("%s.path %q not found: %w", label, rel, err)
	}
	return validateHookMode(label, mode)
}

// validateHookMode accepts empty, exec, or serve execution modes for process/Go hooks.
func validateHookMode(label, mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "exec", "serve":
		return nil
	default:
		return fmt.Errorf("%s.mode %q unsupported (expected exec or serve)", label, mode)
	}
}

// ResolveSafePackPath joins rel onto packDir and rejects traversal or symlink escapes outside packDir.
func ResolveSafePackPath(packDir, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	// Reject empty, absolute, or parent-escaping paths before touching the filesystem.
	if clean == "" || clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("path %q escapes pack root", rel)
	}
	absPack, err := filepath.EvalSymlinks(packDir)
	if err != nil {
		return "", fmt.Errorf("resolve pack root: %w", err)
	}
	joined := filepath.Join(absPack, clean)
	// Evaluate symlinks when the target already exists so symlink escapes cannot bypass containment.
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", rel, err)
	}
	relCheck, err := filepath.Rel(absPack, resolved)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes pack root via symlink", rel)
	}
	return resolved, nil
}

// computeDirDigest calculates a deterministic SHA-256 hex digest over all regular files inside dir.
func computeDirDigest(dir string) (string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
