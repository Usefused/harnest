// Moves the retired spec.learning block into lifecycle/skills_improvement as part of `harnest upgrade`.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
)

// retiredLearning is the old spec.learning.skills block, which is a switch or a policy.
type retiredLearning struct {
	Enabled           *bool  `yaml:"enabled"`
	Mode              string `yaml:"mode"`
	RequireOutcome    bool   `yaml:"requireOutcome"`
	MinSuccessfulRuns int    `yaml:"minSuccessfulRuns"`
	MinPatternCount   int    `yaml:"minPatternCount"`
	Scope             string `yaml:"scope"`
	Approval          string `yaml:"approval"`
	Evaluation        string `yaml:"evaluation"`
}

// checked reports whether an evaluation stood between a draft and the agent.
func (r retiredLearning) checked() bool {
	return r.Approval == "automatic" || r.Mode == "automatic" || r.Evaluation == "required"
}

// separate reports whether skills were kept apart for a user, team or organization instead of being shared.
func (r retiredLearning) separate() bool {
	return r.Scope != "" && r.Scope != agentir.ScopeAgent
}

// upgradeLearningConfig replaces spec.learning with lifecycle files and reports whether the block was there.
func upgradeLearningConfig(command *cobra.Command, agentDir string, dryRun bool) (bool, error) {
	path := filepath.Join(agentDir, "config.yaml")
	raw, err := os.ReadFile(path)
	// Directories without a config have no settings to move.
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	block, rest, err := cutLearningBlock(raw)
	if err != nil || block == nil {
		return false, err
	}
	policy, enabled, err := decodeRetiredLearning(block)
	if err != nil {
		return false, err
	}
	files := map[string]string{}
	if enabled {
		files, err = learningReplacementFiles(agentDir, policy)
		if err != nil {
			return false, err
		}
	}
	if !dryRun {
		if err := writeLearningUpgrade(agentDir, path, rest, files); err != nil {
			return false, err
		}
	}
	reportLearningUpgrade(command, policy, files, dryRun)
	return true, nil
}

// cutLearningBlock returns the skills value and the file without the block. Every other line stays as the user wrote it.
func cutLearningBlock(raw []byte) (*yaml.Node, string, error) {
	var doc yaml.Node
	// A file that cannot be read is reported by the normal config check, with its line number.
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return nil, "", nil
	}
	_, spec := mappingEntry(doc.Content[0], "spec")
	key, value := mappingEntry(spec, "learning")
	if key == nil {
		return nil, "", nil
	}
	if spec.Style&yaml.FlowStyle != 0 {
		return nil, "", errors.New("config.yaml writes spec on one line; remove learning from it by hand and run `harnest upgrade` again")
	}
	lines := strings.SplitAfter(string(raw), "\n")
	start, end := key.Line-1, lastLine(value)
	// The comment above the block describes the setting that is going away.
	for start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "#") && key.HeadComment != "" {
		start--
	}
	_, skills := mappingEntry(value, "skills")
	if skills == nil {
		skills = value
	}
	return skills, strings.Join(append(lines[:start:start], lines[end:]...), ""), nil
}

// mappingEntry finds a key and its value in a YAML mapping.
func mappingEntry(node *yaml.Node, name string) (*yaml.Node, *yaml.Node) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == name {
			return node.Content[i], node.Content[i+1]
		}
	}
	return nil, nil
}

// lastLine returns the last line a YAML value uses.
func lastLine(node *yaml.Node) int {
	last := node.Line
	for _, child := range node.Content {
		last = max(last, lastLine(child))
	}
	return last
}

// decodeRetiredLearning reads the switch or the policy and says whether learning was on.
func decodeRetiredLearning(node *yaml.Node) (retiredLearning, bool, error) {
	var policy retiredLearning
	var enabled bool
	if node.Decode(&enabled) == nil {
		return policy, enabled, nil
	}
	if err := node.Decode(&policy); err != nil {
		return policy, false, fmt.Errorf("read spec.learning.skills: %w", err)
	}
	// Only an explicit enabled or a mode other than off switched the old feature on.
	if policy.Enabled != nil {
		return policy, *policy.Enabled, nil
	}
	return policy, policy.Mode != "" && policy.Mode != "off", nil
}

// learningReplacementFiles returns the lifecycle files that keep the old behavior, leaving existing ones alone.
func learningReplacementFiles(agentDir string, policy retiredLearning) (map[string]string, error) {
	lang := detectNativeProjectUnitLanguage(agentDir)
	extension := lifecycleExtension(lang)
	files := map[string]string{}
	opts := skillsImprovementOptions{Runs: agentir.DefaultSkillRuns, SameTools: true, RequireOutcome: policy.RequireOutcome}
	for _, runs := range []int{policy.MinPatternCount, policy.MinSuccessfulRuns} {
		if runs > 0 {
			opts.Runs = runs
		}
	}
	// Skills of one user or team must not reach everyone, so the narrower scope replaces both.
	if policy.separate() {
		opts.Scope = agentir.ScopeUser
	}
	for name, source := range map[string]string{
		"models":                         renderLifecycleDefault("models", lang),
		agentir.FeatureSkillsImprovement: renderSkillsImprovement(lang, opts),
	} {
		exists, err := lifecycleFileExists(agentDir, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			files["lifecycle/"+name+extension] = source
		}
	}
	return files, nil
}

// lifecycleFileExists reports whether lifecycle/ already has the file in any language.
func lifecycleFileExists(agentDir, name string) (bool, error) {
	matches, err := filepath.Glob(filepath.Join(agentDir, "lifecycle", name+".*"))
	return len(matches) > 0, err
}

// writeLearningUpgrade adds the lifecycle files first, so a failure never leaves the project without the setting.
func writeLearningUpgrade(agentDir, configPath, config string, files map[string]string) error {
	needsGo := false
	for _, rel := range sortedFileNames(files) {
		target := filepath.Join(agentDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := createScaffoldFile(target, files[rel]); err != nil {
			return err
		}
		needsGo = needsGo || strings.HasSuffix(rel, ".go")
	}
	if needsGo {
		if err := ensureNativeGoProjectManifestAndSDK(agentDir); err != nil {
			return err
		}
	}
	info, err := os.Stat(configPath)
	if err != nil {
		return err
	}
	return os.WriteFile(configPath, []byte(config), info.Mode().Perm())
}

// reportLearningUpgrade lists the changes and what behaves differently now.
func reportLearningUpgrade(command *cobra.Command, policy retiredLearning, files map[string]string, dryRun bool) {
	out := command.OutOrStdout()
	removed, added := "Removed", "Added"
	if dryRun {
		removed, added = "Would remove", "Would add"
	}
	fmt.Fprintf(out, "%s spec.learning from config.yaml\n", removed)
	for _, rel := range sortedFileNames(files) {
		fmt.Fprintf(out, "%s %s\n", added, rel)
	}
	// A disabled block leaves nothing to explain.
	if len(files) == 0 {
		return
	}
	fmt.Fprintln(out, "REVIEW set SMALL_MODEL, SMALL_MODEL_BASE_URL and SMALL_MODEL_API_KEY; a model now writes the skill drafts")
	fmt.Fprintln(out, "REVIEW set spec.storage.skills (or sessions) to a database in config.yaml, or drafts are lost on every restart")
	if policy.checked() {
		fmt.Fprintln(out, "REVIEW skills are no longer evaluated before their release; each draft now waits for `harnest skills learning approve`. To release skills by your own rule, call ReleaseSkill from OnProposal in lifecycle/skills_improvement")
	}
	if policy.separate() && policy.Scope != agentir.ScopeUser {
		fmt.Fprintf(out, "REVIEW learning was separate for each %s, which no longer exists; skills are now separate for each signed-in user, and the earlier ones are no longer loaded. Set the scope to agent to share new skills with everyone\n", policy.Scope)
	}
}

// sortedFileNames returns the names in a stable order for output and writes.
func sortedFileNames(files map[string]string) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
