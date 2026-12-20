// Package governance applies composed pack governance rules and stages Go/WASM/Python/process pack hooks into IR.
package governance

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

const (
	stagedPackHooksDir = "_harnest_pack_hooks"
	prebuiltGoHooksDir = "_prebuilt_hooks"
)

// ApplyToDocument enforces policy as non-relaxable floors/ceilings on doc and stages custom pack hook units into stageDir.
func ApplyToDocument(ctx context.Context, doc *agentir.Document, policy *ComposedPolicy, stageDir string) error {
	// Skip mutation cleanly when no document or pack policy is active.
	if doc == nil || policy == nil {
		return nil
	}
	if err := applyAuthFloor(doc, policy.Auth); err != nil {
		return err
	}
	if err := applyObservabilityFloor(doc, policy.Observability); err != nil {
		return err
	}
	applyDataFloor(doc, policy.Data)
	if err := applyModelsFloor(doc, policy.Models); err != nil {
		return err
	}
	applyOutputFloorToAgents(doc, policy.Output)
	hookBindings, err := stagePackHooks(ctx, doc, policy.Hooks, stageDir)
	if err != nil {
		return err
	}
	doc.Runtime.Governance = &agentir.GovernanceRuntimeSpec{
		Packs:        append([]agentir.GovernancePackRef(nil), policy.Packs...),
		Enforcement:  firstNonEmpty(policy.Enforcement, "strict"),
		Tools:        policy.Tools,
		Models:       policy.Models,
		OutputPolicy: policy.Output,
		Hooks:        hookBindings,
	}
	return nil
}

// applyAuthFloor installs required pack auth or rejects weaker/conflicting agent auth settings.
func applyAuthFloor(doc *agentir.Document, required *agentir.AuthRuntimeSpec) error {
	if required == nil || strings.TrimSpace(required.Mode) == "" || strings.EqualFold(required.Mode, "anonymous") {
		return nil
	}
	existing := doc.Runtime.Auth
	// Install pack auth verbatim when the agent omitted auth or left it anonymous.
	if existing == nil || strings.TrimSpace(existing.Mode) == "" || strings.EqualFold(existing.Mode, "anonymous") {
		doc.Runtime.Auth = cloneAuthSpec(required)
		return nil
	}
	// Reject agent auth modes that differ from the pack-mandated mode.
	if !strings.EqualFold(existing.Mode, required.Mode) {
		return fmt.Errorf("pack governance requires auth mode %q (agent configures %q)", required.Mode, existing.Mode)
	}
	existing.RequirePQ = existing.RequirePQ || required.RequirePQ
	existing.RequiredClaims = mergeClaims(existing.RequiredClaims, required.RequiredClaims)
	return nil
}

// applyObservabilityFloor forces telemetry and validates TLS/remote-bind rules declared by packs.
func applyObservabilityFloor(doc *agentir.Document, obs *ObservabilityGovernanceSpec) error {
	if obs == nil {
		return nil
	}
	if obs.RequireTelemetry {
		doc.Runtime.Telemetry.Enabled = true
		if doc.Runtime.Telemetry.EndpointEnv == nil && obs.EndpointEnv != nil {
			doc.Runtime.Telemetry.EndpointEnv = cloneStrPtr(obs.EndpointEnv)
		}
	}
	// Fail closed when a pack requires TLS and the agent bundle has no TLS configuration.
	if obs.RequireTLS && doc.Runtime.Server.TLS == nil {
		return fmt.Errorf("pack governance requires server TLS configuration")
	}
	// Block remote binds when a pack forbids unauthenticated external exposure.
	if obs.DisallowRemoteWithoutAuth && doc.Runtime.Server.AllowRemote && isAnonymousAuth(doc.Runtime.Auth) {
		return fmt.Errorf("pack governance forbids allowRemote without non-anonymous auth")
	}
	return nil
}

// isAnonymousAuth reports whether auth is unset or explicitly anonymous.
func isAnonymousAuth(auth *agentir.AuthRuntimeSpec) bool {
	return auth == nil || strings.TrimSpace(auth.Mode) == "" || strings.EqualFold(strings.TrimSpace(auth.Mode), "anonymous")
}

// applyDataFloor unions protected state prefixes and intersects runtime network/filesystem permissions.
func applyDataFloor(doc *agentir.Document, data *DataGovernanceSpec) {
	if data == nil {
		return
	}
	if len(data.ProtectedStatePrefixes) > 0 {
		combined := append(append([]string(nil), doc.Runtime.Server.ProtectedStatePrefixes...), data.ProtectedStatePrefixes...)
		doc.Runtime.Server.ProtectedStatePrefixes = uniqueSorted(combined)
	}
	if data.Permissions != nil {
		doc.Runtime.Permissions = mergePermissionsFloor(doc.Runtime.Permissions, data.Permissions)
	}
}

// applyModelsFloor validates native agent models against allowlists and enforces tokenPolicy ceilings.
func applyModelsFloor(doc *agentir.Document, models *agentir.ModelGovernanceSpec) error {
	if models == nil {
		return nil
	}
	for id, m := range doc.Models {
		// Fail closed at compile time when a native model endpoint violates pack allowlists.
		if err := CheckModelAllowed(models, m.Provider, m.Model); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
	}
	if models.TokenPolicy != nil {
		for id, ag := range doc.Agents {
			ag.TokenPolicy = mergeTokenPolicyFloor(ag.TokenPolicy, models.TokenPolicy)
			doc.Agents[id] = ag
		}
	}
	return nil
}

// applyOutputFloorToAgents enforces non-relaxable OutputPolicy floors on every native agent.
func applyOutputFloorToAgents(doc *agentir.Document, floor *agentir.OutputPolicySpec) {
	if floor == nil {
		return
	}
	for id, ag := range doc.Agents {
		ag.OutputPolicy = mergeOutputPolicyFloor(ag.OutputPolicy, floor)
		doc.Agents[id] = ag
	}
}

// stagePackHooks compiles or copies pack Go/WASM/Python/process hook units into stageDir and registers them in doc.Hooks.
func stagePackHooks(ctx context.Context, doc *agentir.Document, hooks []BoundPackHook, stageDir string) (map[string]agentir.HookList, error) {
	if len(hooks) == 0 {
		return nil, nil
	}
	// Require a writable artifact staging directory whenever pack hooks must be materialized.
	if strings.TrimSpace(stageDir) == "" {
		return nil, fmt.Errorf("pack governance hooks require a staging directory")
	}
	if doc.Hooks == nil {
		doc.Hooks = make(map[string]agentir.HookUnitSpec)
	}
	bindings := make(map[string]agentir.HookList)
	for _, h := range hooks {
		unitID, unitSpec, order, err := preparePackHookUnit(ctx, doc, h, stageDir)
		if err != nil {
			return nil, fmt.Errorf("pack %q hook %q (%s): %w", h.PackName, h.Spec.ID, h.Phase, err)
		}
		doc.Hooks[unitID] = unitSpec
		bindings[h.Phase] = append(bindings[h.Phase], agentir.HookRefSpec{Unit: unitID, Order: order})
	}
	return bindings, nil
}

// preparePackHookUnit stages one pack hook asset and builds its canonical agentir.HookUnitSpec.
func preparePackHookUnit(ctx context.Context, doc *agentir.Document, h BoundPackHook, stageDir string) (string, agentir.HookUnitSpec, int, error) {
	unitID := fmt.Sprintf("pack.%s.%s", h.PackName, h.Spec.ID)
	destDir := filepath.Join(stageDir, stagedPackHooksDir, h.PackName)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", agentir.HookUnitSpec{}, 0, err
	}
	rtSpec, err := buildHookRuntimeSpec(ctx, doc, h, destDir, stageDir)
	if err != nil {
		return "", agentir.HookUnitSpec{}, 0, err
	}
	var desc *string
	if strings.TrimSpace(h.Spec.Description) != "" {
		d := strings.TrimSpace(h.Spec.Description)
		desc = &d
	}
	order := DefaultPackHookOrder
	// Allow explicit hook ordering while keeping the default ahead of agent hooks.
	if h.Spec.Order != nil {
		order = *h.Spec.Order
	}
	return unitID, agentir.HookUnitSpec{
		Name:           unitID,
		Description:    desc,
		Runtime:        rtSpec,
		TimeoutSeconds: cloneIntPtr(h.Spec.TimeoutSeconds),
	}, order, nil
}

// buildHookRuntimeSpec dispatches staging by hook kind (go, wasm, python, process).
func buildHookRuntimeSpec(ctx context.Context, doc *agentir.Document, h BoundPackHook, destDir, stageDir string) (agentir.ToolRuntimeSpec, error) {
	switch strings.ToLower(strings.TrimSpace(h.Spec.Kind)) {
	case "wasm":
		return stageWasmHook(h, destDir, stageDir)
	case "python":
		return stagePythonHook(doc, h, destDir, stageDir)
	case "go":
		return stageGoHook(ctx, h, destDir, stageDir)
	case "process":
		sym := firstNonEmpty(h.Spec.Symbol, h.Spec.ID)
		mode := firstNonEmpty(h.Spec.Mode, "exec")
		return agentir.ToolRuntimeSpec{Kind: "process_unit", Command: append([]string(nil), h.Spec.Command...), Symbol: &sym, Entrypoint: &mode}, nil
	default:
		return agentir.ToolRuntimeSpec{}, fmt.Errorf("unsupported hook kind %q", h.Spec.Kind)
	}
}

// stageWasmHook copies a validated .wasm module into the staged bundle and binds a wazero runtime spec.
func stageWasmHook(h BoundPackHook, destDir, stageDir string) (agentir.ToolRuntimeSpec, error) {
	src, err := ResolveSafePackPath(h.PackDir, h.Spec.Path)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	dst := filepath.Join(destDir, filepath.Base(src))
	if err := copyFileWithMode(src, dst, 0o644); err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	rel, err := filepath.Rel(stageDir, dst)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	mod := filepath.ToSlash(rel)
	return agentir.ToolRuntimeSpec{Kind: "wasm", Module: &mod}, nil
}

// stagePythonHook copies a Python hook module into the staged bundle and enables host python_unit packaging.
func stagePythonHook(doc *agentir.Document, h BoundPackHook, destDir, stageDir string) (agentir.ToolRuntimeSpec, error) {
	src, err := ResolveSafePackPath(h.PackDir, h.Spec.Path)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	dst := filepath.Join(destDir, filepath.Base(src))
	if err := copyFileWithMode(src, dst, 0o644); err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	rel, err := filepath.Rel(stageDir, dst)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	// Pass the relative .py path directly so sdk/python/unit loads it cleanly even for hyphenated pack names.
	mod := filepath.ToSlash(rel)
	sym := firstNonEmpty(h.Spec.Symbol, "handle")
	// Mark Python as required in host mode so applyPackagingAndCopySDK extracts embedded stdlib sdk/python/unit.
	doc.Runtime.Python.Required = true
	if doc.Runtime.Python.Packaging == "" || doc.Runtime.Python.Packaging == "none" {
		doc.Runtime.Python.Packaging = "host"
	}
	return agentir.ToolRuntimeSpec{Kind: "python_unit", Module: &mod, Symbol: &sym}, nil
}

// stageGoHook copies a prebuilt executable binary or compiles a Go hook source into a process_unit binary.
func stageGoHook(ctx context.Context, h BoundPackHook, destDir, stageDir string) (agentir.ToolRuntimeSpec, error) {
	src, err := ResolveSafePackPath(h.PackDir, h.Spec.Path)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	binPath := filepath.Join(destDir, h.Spec.ID)
	if err := materializeGoHookBinary(ctx, h.PackDir, h.Spec.ID, src, binPath); err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	rel, err := filepath.Rel(stageDir, binPath)
	if err != nil {
		return agentir.ToolRuntimeSpec{}, err
	}
	sym := firstNonEmpty(h.Spec.Symbol, h.Spec.ID)
	mode := firstNonEmpty(h.Spec.Mode, "exec")
	return agentir.ToolRuntimeSpec{Kind: "process_unit", Command: []string{filepath.ToSlash(rel)}, Symbol: &sym, Entrypoint: &mode}, nil
}

// materializeGoHookBinary prefers a prebuilt binary from pack stamping, copies precompiled executables, or builds Go source.
func materializeGoHookBinary(ctx context.Context, packDir, hookID, src, binPath string) error {
	// Check _prebuilt_hooks/<id> first so stamped pack binaries work without a local Go toolchain.
	prebuilt := filepath.Join(packDir, prebuiltGoHooksDir, hookID)
	if info, err := os.Stat(prebuilt); err == nil && !info.IsDir() {
		return copyFileWithMode(prebuilt, binPath, 0o755)
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	// Copy precompiled binaries directly when path does not reference .go source or a package directory.
	if !info.IsDir() && !strings.HasSuffix(src, ".go") {
		return copyFileWithMode(src, binPath, 0o755)
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, src)
	cmd.Dir = packDir
	if info.IsDir() {
		cmd.Dir = src
		cmd.Args = []string{"go", "build", "-o", binPath, "."}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build go hook %s: %w: %s", src, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PrecompileGoHooks builds any source-based Go pack hooks into <dstPackDir>/_prebuilt_hooks/<id> for binary stamping.
func PrecompileGoHooks(ctx context.Context, pack *LoadedPack, dstPackDir string) error {
	if pack == nil || pack.Manifest.Governance == nil {
		return nil
	}
	for _, list := range pack.Manifest.Governance.Hooks {
		for _, h := range list {
			if !strings.EqualFold(strings.TrimSpace(h.Kind), "go") {
				continue
			}
			src, err := ResolveSafePackPath(pack.Dir, h.Path)
			if err != nil {
				return err
			}
			outPath := filepath.Join(dstPackDir, prebuiltGoHooksDir, h.ID)
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				return err
			}
			if err := materializeGoHookBinary(ctx, pack.Dir, h.ID, src, outPath); err != nil {
				return fmt.Errorf("precompile go hook %q: %w", h.ID, err)
			}
		}
	}
	return nil
}

// copyFileWithMode copies a regular file from src to dst with explicit permission bits.
func copyFileWithMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
