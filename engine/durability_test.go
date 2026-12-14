// Verify store selection and crash recovery limits before compilation.
package engine

import "testing"

// TestAgentDurabilityValidation covers store-specific and shared policy settings.
func TestAgentDurabilityValidation(t *testing.T) {
	zero, negative := 0, -1
	cases := []struct {
		name  string
		value *AgentDurability
		ok    bool
	}{
		{"absent", nil, true},
		{"zero attempts", &AgentDurability{Store: "memory", Recovery: &RunRecovery{MaxAttempts: &zero}}, true},
		{"negative attempts", &AgentDurability{Store: "sqlite", Recovery: &RunRecovery{MaxAttempts: &negative}}, false},
		{"zero lease", &AgentDurability{Store: "memory", Recovery: &RunRecovery{LeaseSeconds: &zero}}, false},
		{"memory", &AgentDurability{Store: "memory"}, true},
		{"sqlite default path", &AgentDurability{Store: "sqlite"}, true},
		{"sqlite with settings", &AgentDurability{Store: "sqlite", Path: "/data/agent.db", Synchronous: "NORMAL"}, true},
		{"postgres reference", &AgentDurability{Store: "postgres", URL: "${DATABASE_URL}"}, true},
		{"redis prefix", &AgentDurability{Store: "redis", URL: "redis://cache", Prefix: "agent"}, true},
		{"unknown store", &AgentDurability{Store: "mongo"}, false},
		{"postgres without url", &AgentDurability{Store: "postgres"}, false},
		{"memory with path", &AgentDurability{Store: "memory", Path: "/x"}, false},
		{"sqlite with url", &AgentDurability{Store: "sqlite", URL: "postgres://x"}, false},
		{"bad synchronous", &AgentDurability{Store: "sqlite", Synchronous: "OFF"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.value.validate()
			if (err == nil) != tc.ok {
				t.Fatalf("validate() error = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
