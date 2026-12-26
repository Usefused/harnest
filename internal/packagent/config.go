// Merges a team's config.yaml into the pack's: a team can fill in what the pack leaves empty and nothing else.
package packagent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gopkg.in/yaml.v3"
)

// reservedSettings choose which agent runs, so they always come from the pack even when it leaves them out.
var reservedSettings = []string{"pack", "spec.entrypoint", "spec.framework"}

// identitySettings describe the team's own agent.
var identitySettings = []string{"metadata.name", "metadata.displayName", "metadata.labels"}

// mergeConfig writes the combined config.yaml.
func (c *composer) mergeConfig() error {
	base, err := readMapping(filepath.Join(c.Base, "config.yaml"))
	if err != nil {
		return err
	}
	project, err := readMapping(filepath.Join(c.Project, "config.yaml"))
	if err != nil {
		return err
	}
	removeKey(base, "pack")
	c.mergeMapping(base, project, "")
	merged, err := yaml.Marshal(base)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.Dest, "config.yaml"), merged, 0o644)
}

// readMapping returns the top-level mapping of a YAML file.
func readMapping(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must contain settings", path)
	}
	return document.Content[0], nil
}

// mergeMapping adds each project setting to base, or records a conflict when the pack already decided it.
func (c *composer) mergeMapping(base, project *yaml.Node, prefix string) {
	for i := 0; i+1 < len(project.Content); i += 2 {
		key, value := project.Content[i], resolveAlias(project.Content[i+1])
		path := prefix + key.Value
		current := findValue(base, key.Value)
		switch {
		case slices.Contains(reservedSettings, path):
			c.conflict("config.yaml: %s can only be set by the pack", path)
		case current < 0:
			base.Content = append(base.Content, key, value)
		case slices.Contains(identitySettings, path) || isEmpty(base.Content[current]):
			base.Content[current] = value
		default:
			c.mergeValue(base.Content[current], value, path)
		}
	}
}

// mergeValue compares a setting that both sides define.
func (c *composer) mergeValue(current, value *yaml.Node, path string) {
	current = resolveAlias(current)
	if current.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
		c.mergeMapping(current, value, path+".")
		return
	}
	// Repeating the pack's own value, or leaving a setting empty, changes nothing.
	if !isEmpty(value) && !sameValue(current, value) {
		c.conflict("config.yaml: %s is set by the pack", path)
	}
}

// resolveAlias follows a YAML alias to its value.
func resolveAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// findValue returns the index of key's value in a mapping, or -1.
func findValue(mapping *yaml.Node, key string) int {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return i + 1
		}
	}
	return -1
}

// removeKey deletes a key that must not reach the combined agent.
func removeKey(mapping *yaml.Node, key string) {
	if i := findValue(mapping, key); i > 0 {
		mapping.Content = slices.Delete(mapping.Content, i-1, i+1)
	}
}

// isEmpty reports a setting that the pack leaves for the team, such as MODEL: "".
func isEmpty(node *yaml.Node) bool {
	node = resolveAlias(node)
	if node.Kind == yaml.ScalarNode {
		return node.Tag == "!!null" || node.Value == ""
	}
	return len(node.Content) == 0
}

// sameValue compares two settings without their comments and quoting.
func sameValue(a, b *yaml.Node) bool {
	a, b = resolveAlias(a), resolveAlias(b)
	if a.Kind != b.Kind || a.Value != b.Value || a.Tag != b.Tag || len(a.Content) != len(b.Content) {
		return false
	}
	for i := range a.Content {
		if !sameValue(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}
