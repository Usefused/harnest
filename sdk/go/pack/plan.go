// Package pack defines declarative file and YAML operations collected in a ChangePlan.
package pack

// PlanItem is implemented by Operation and *ChangePlan so Plan can flatten nested plans.
type PlanItem interface {
	isPlanItem()
}

// Operation describes one declarative file or YAML mutation interpreted by Harnest's pack engine.
type Operation struct {
	Kind        string      `json:"kind"`
	Path        string      `json:"path"`
	Policy      WritePolicy `json:"policy,omitempty"`
	Content     string      `json:"content,omitempty"`
	Template    string      `json:"template,omitempty"`
	SourcePath  string      `json:"sourcePath,omitempty"`
	Key         []string    `json:"key,omitempty"`
	Destination []string    `json:"destination,omitempty"`
	Value       any         `json:"value,omitempty"`
}

func (Operation) isPlanItem() {}

// ChangePlan carries an ordered sequence of operations returned by Initialize or Migration hooks.
type ChangePlan struct {
	Operations []Operation `json:"operations"`
}

func (*ChangePlan) isPlanItem() {}

// Plan constructs a ChangePlan by flattening Operation values and nested *ChangePlan values in order.
func Plan(items ...PlanItem) *ChangePlan {
	ops := make([]Operation, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case Operation:
			ops = append(ops, v)
		case *ChangePlan:
			// Ignore nil nested plans so conditional builders compose cleanly.
			if v != nil {
				ops = append(ops, v.Operations...)
			}
		}
	}
	return &ChangePlan{Operations: ops}
}

// FilesBuilder constructs declarative file operations without performing disk writes.
type FilesBuilder struct{}

// WriteText writes inline text content to path using policy (defaults to IfMissing).
func (*FilesBuilder) WriteText(path, content string, policy ...WritePolicy) Operation {
	return Operation{Kind: "write_text", Path: path, Policy: firstPolicy(policy), Content: content}
}

// FromTemplate renders a template file inside the pack's templates directory to path.
func (*FilesBuilder) FromTemplate(path, template string, policy ...WritePolicy) Operation {
	return Operation{Kind: "from_template", Path: path, Policy: firstPolicy(policy), Template: template}
}

// FromFile copies a static file from the pack directory to path.
func (*FilesBuilder) FromFile(path, source string, policy ...WritePolicy) Operation {
	return Operation{Kind: "from_file", Path: path, Policy: firstPolicy(policy), SourcePath: source}
}

// Delete removes path when the pack owns the file and its digest still matches.
func (*FilesBuilder) Delete(path string) Operation {
	return Operation{Kind: "delete", Path: path, Policy: Managed}
}

// YAMLBuilder constructs declarative YAML key operations without performing disk writes.
type YAMLBuilder struct{}

// Set sets nested mapping key inside path to value using policy (defaults to IfMissing).
func (*YAMLBuilder) Set(path string, key []string, value any, policy ...WritePolicy) Operation {
	return Operation{
		Kind:   "yaml_set",
		Path:   path,
		Policy: firstPolicy(policy),
		Key:    append([]string(nil), key...),
		Value:  value,
	}
}

// RenameKey moves a YAML key from source to destination while preserving its value and ownership.
func (*YAMLBuilder) RenameKey(path string, source, destination []string, policy ...WritePolicy) Operation {
	return Operation{
		Kind:        "yaml_rename_key",
		Path:        path,
		Policy:      firstPolicy(policy),
		Key:         append([]string(nil), source...),
		Destination: append([]string(nil), destination...),
	}
}

// firstPolicy returns the explicit WritePolicy when supplied, defaulting to IfMissing for safety.
func firstPolicy(policies []WritePolicy) WritePolicy {
	if len(policies) > 0 && policies[0] != "" {
		return policies[0]
	}
	return IfMissing
}
