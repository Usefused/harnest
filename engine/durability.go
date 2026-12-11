// Agent durability settings (spec.durability) and their validation.

package engine

import (
	"fmt"
	"sort"
	"strings"
)

// AgentDurability selects where Harnest keeps durable records. Connection
// details may be exact ${NAME} references; the Python runtime resolves them
// when the agent starts, so the CLI never reads their values.
type AgentDurability struct {
	Store       string `yaml:"store" json:"store"`
	Path        string `yaml:"path,omitempty" json:"path,omitempty"`
	URL         string `yaml:"url,omitempty" json:"url,omitempty"`
	Prefix      string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Synchronous string `yaml:"synchronous,omitempty" json:"synchronous,omitempty"`
}

var durabilityStoreFields = map[string][]string{
	"memory":   {},
	"sqlite":   {"path", "synchronous"},
	"postgres": {"url"},
	"redis":    {"url", "prefix"},
}

// validate mirrors the JSON schema so errors name the setting before compilation.
func (d *AgentDurability) validate() error {
	if d == nil {
		return nil
	}
	allowed, known := durabilityStoreFields[d.Store]
	if !known {
		return fmt.Errorf("spec.durability.store must be memory, sqlite, postgres or redis")
	}
	if unexpected := d.unexpectedFields(allowed); len(unexpected) > 0 {
		return fmt.Errorf("spec.durability store %q does not accept: %s", d.Store, strings.Join(unexpected, ", "))
	}
	if (d.Store == "postgres" || d.Store == "redis") && d.URL == "" {
		return fmt.Errorf("spec.durability store %q requires: url", d.Store)
	}
	if d.Synchronous != "" && d.Synchronous != "FULL" && d.Synchronous != "NORMAL" {
		return fmt.Errorf("spec.durability.synchronous must be FULL or NORMAL")
	}
	return nil
}

// unexpectedFields lists settings that belong to a different store.
func (d *AgentDurability) unexpectedFields(allowed []string) []string {
	given := map[string]string{"path": d.Path, "url": d.URL, "prefix": d.Prefix, "synchronous": d.Synchronous}
	permitted := map[string]bool{}
	for _, name := range allowed {
		permitted[name] = true
	}
	var unexpected []string
	for name, value := range given {
		if value != "" && !permitted[name] {
			unexpected = append(unexpected, name)
		}
	}
	sort.Strings(unexpected)
	return unexpected
}
