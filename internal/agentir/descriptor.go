// Converts SDK unit options into the same policies for embedded and folder agents.
package agentir

import "strings"

// UnitDescriptor holds one unit entry returned by a compiled unit program's describe response.
type UnitDescriptor struct {
	Name         string         `json:"name"`
	Kind         string         `json:"kind"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
	Resumable    bool           `json:"resumable,omitempty"`
	Options      map[string]any `json:"options,omitempty"`
}

// OptionString returns a trimmed string value from descriptor Options when present.
func (d UnitDescriptor) OptionString(key string) string {
	// Return empty when options are omitted or the key is not a string.
	if d.Options == nil {
		return ""
	}
	v, _ := d.Options[key].(string)
	return strings.TrimSpace(v)
}

// OptionBool returns a boolean value from descriptor Options when present.
func (d UnitDescriptor) OptionBool(key string) bool {
	if d.Options == nil {
		return false
	}
	v, _ := d.Options[key].(bool)
	return v
}

// OptionInt returns an integer value from descriptor Options when present.
func (d UnitDescriptor) OptionInt(key string) int {
	if d.Options == nil {
		return 0
	}
	switch v := d.Options[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// Positive preserves the distinction between absent and positive limits.
func (d UnitDescriptor) Positive(name string) *int {
	n := d.OptionInt(name)
	// Missing or disabled limits inherit the runtime default.
	if n <= 0 {
		return nil
	}
	return &n
}

// optionalString omits blank policy values in generated documents.
func (d UnitDescriptor) optionalString(name string) *string {
	v := d.OptionString(name)
	// Only nonempty overrides can replace the default.
	if v == "" {
		return nil
	}
	return &v
}

// ToolOptions translates tool metadata at both protocol entry points.
func (d UnitDescriptor) ToolOptions(defaultTimeout int) *ToolOptionsSpec {
	privateResponse := d.optionalString("private_input_response")
	// Any private-input marker or canned response makes the tool a client-collected private input tool.
	privateInput := d.OptionBool("private_input") || privateResponse != nil
	opts := ToolOptionsSpec{
		Durable: d.OptionBool("durable"), ClientTool: d.OptionBool("client_tool") || privateInput,
		PrivateInput: privateInput, PrivateInputResponse: privateResponse,
		Permission: d.optionalString("permission"), OnDeny: d.optionalString("on_deny"),
		TimeoutSeconds: d.timeout(defaultTimeout), ApprovalTimeoutSeconds: d.Positive("approval_timeout_seconds"),
		ClientToolTimeoutSeconds: d.Positive("client_tool_timeout_seconds"),
	}
	// An approval prompt implies a required gate.
	if approval := d.OptionString("approval"); approval != "" {
		opts.Approval = StringApproval(approval)
	}
	// Preserve minimal documents for unconfigured tools.
	if opts == (ToolOptionsSpec{}) {
		return nil
	}
	return &opts
}

// retries distinguishes a deliberate no-retry policy from an omitted worker default.
func (d UnitDescriptor) retries() *int {
	// Only absent values inherit the default.
	if _, ok := d.Options["max_retries"]; !ok {
		return nil
	}
	n := d.OptionInt("max_retries")
	return &n
}

// timeout preserves explicitly declared limits for every unit kind.
func (d UnitDescriptor) timeout(fallback int) *int {
	// Leave validation to the IR when an author supplied a value.
	if _, ok := d.Options["timeout_seconds"]; ok {
		seconds := d.OptionInt("timeout_seconds")
		return &seconds
	}
	// An unconfigured worker has no default limit.
	if fallback > 0 {
		return &fallback
	}
	return nil
}

// description avoids empty description fields on older descriptors.
func (d UnitDescriptor) description() *string {
	// A missing description can inherit the built-in default.
	if strings.TrimSpace(d.Description) == "" {
		return nil
	}
	return &d.Description
}

// TaskSpec lowers a queue worker independently of its execution transport.
func (d UnitDescriptor) TaskSpec(runtime ToolRuntimeSpec, timeout int) TaskSpec {
	return TaskSpec{Name: d.Name, Description: d.description(), Runtime: runtime, InputSchema: d.InputSchema,
		Queue: d.OptionString("queue"), Durable: d.OptionBool("durable"), MaxRetries: d.retries(), TimeoutSeconds: d.timeout(timeout)}
}

// CronSpec lowers fixed schedules, dynamically scheduled jobs and future agent turns.
func (d UnitDescriptor) CronSpec(runtime ToolRuntimeSpec, timeout int) CronSpec {
	spec := CronSpec{Name: d.Name, Description: d.description(), Queue: d.OptionString("queue"),
		Durable: d.OptionBool("durable"), MaxRetries: d.retries(), TimeoutSeconds: d.timeout(timeout),
		Schedule: d.OptionString("schedule"), Dynamic: d.OptionBool("dynamic"), AgentManaged: d.OptionBool("agent_managed"),
		AgentTurn: d.OptionBool("agent_turn"), Task: d.optionalString("task")}
	// Only an inline handler needs a unit runtime.
	if spec.Task == nil && !spec.AgentTurn {
		spec.Runtime = &runtime
	}
	return spec
}

// PrepareForUnits replaces placeholder executors while keeping schedules without a worker.
func (d *Document) PrepareForUnits() {
	d.Tools = nil
	d.Tasks = nil
	d.Hooks = nil
	for id, spec := range d.Crons {
		// A scheduled task alias or agent turn has no unit descriptor of its own.
		if spec.Runtime != nil || (spec.Task == nil && !spec.AgentTurn) {
			delete(d.Crons, id)
		}
	}
}
