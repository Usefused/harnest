package engine

import "testing"

func TestAgentDurabilityValidation(t *testing.T) {
	cases := []struct {
		name  string
		value *AgentDurability
		ok    bool
	}{
		{"absent", nil, true},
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
