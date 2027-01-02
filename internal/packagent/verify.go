// Checks a compiled agent against the original it was made from, whatever the names of the files that changed it.
package packagent

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

// resourceSections hold named parts that a team may add to but not redefine.
var resourceSections = []string{
	"agents", "graphs", "tools", "tasks", "crons", "hooks", "sandboxes", "remoteAgents", "extensions", "mcpServers", "skills", "dataModels",
}

// turnSettings run around every turn, so a team can neither change nor add them.
var turnSettings = []string{"hooks", "features", "outputPolicy", "bindings"}

// attachments are the lists on the root agent that grow when a team adds a resource.
var attachments = []string{"tools", "skills", "mcp", "subagents", "sandboxes"}

type compiledAgent = map[string]any

// Verify returns a ConflictError when current, the team's compiled agent, no longer contains original unchanged.
func Verify(pack string, original []byte, current any) error {
	var before, after compiledAgent
	if err := json.Unmarshal(original, &before); err != nil {
		return fmt.Errorf("read the compiled original of pack %s: %w", pack, err)
	}
	encoded, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, &after); err != nil {
		return err
	}
	var parts []string
	for _, section := range resourceSections {
		parts = append(parts, changedResources(before, after, section)...)
	}
	for _, name := range turnSettings {
		if !reflect.DeepEqual(mapping(before["runtime"])[name], mapping(after["runtime"])[name]) {
			parts = append(parts, fmt.Sprintf("lifecycle: this agent adds or changes %s", name))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return &ConflictError{Pack: pack, Parts: parts}
}

// changedResources compares one section of the compiled agent.
func changedResources(before, after compiledAgent, section string) []string {
	var parts []string
	was, is := mapping(before[section]), mapping(after[section])
	oldRoot, newRoot := rootID(before), rootID(after)
	for _, id := range slices.Sorted(maps.Keys(was)) {
		if id == oldRoot && (section == "agents" || section == "graphs") {
			parts = append(parts, changedRoot(mapping(was[id]), mapping(is[newRoot]))...)
		} else if !reflect.DeepEqual(was[id], is[id]) {
			parts = append(parts, fmt.Sprintf("%s: %q is defined by the pack", section, id))
		}
	}
	return parts
}

// changedRoot compares the root agent, which has the team's name and may have more resources attached.
func changedRoot(was, is map[string]any) []string {
	var parts []string
	keys := maps.Clone(was)
	maps.Copy(keys, is)
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		same := reflect.DeepEqual(was[key], is[key])
		if slices.Contains(attachments, key) {
			same = containsAll(is[key], was[key])
		}
		if !same && key != "name" {
			parts = append(parts, fmt.Sprintf("root agent: %s is set by the pack", key))
		}
	}
	return parts
}

// containsAll reports whether every item that the pack attached is still attached.
func containsAll(current, original any) bool {
	have, _ := current.([]any)
	want, _ := original.([]any)
	for _, item := range want {
		if !slices.ContainsFunc(have, func(other any) bool { return reflect.DeepEqual(item, other) }) {
			return false
		}
	}
	return true
}

// rootID returns the agent or graph that receives the user's messages.
func rootID(agent compiledAgent) string {
	id, _ := mapping(agent["entrypoint"])["id"].(string)
	return id
}

// mapping returns value as an object, or an empty one when it is absent.
func mapping(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}
