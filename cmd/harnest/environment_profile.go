// Environment profiles (compile, test, serve, ...): the wheel extras and lock file each one uses.

package main

import (
	"fmt"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/frameworks"
)

type environmentProfile string

const (
	runtimeEnvironmentProfile     environmentProfile = "runtime"
	compileEnvironmentProfile     environmentProfile = "compile"
	developmentEnvironmentProfile environmentProfile = "development"
	evalEnvironmentProfile        environmentProfile = "eval"
)

var environmentProfiles = []environmentProfile{
	compileEnvironmentProfile,
	runtimeEnvironmentProfile,
	developmentEnvironmentProfile,
	evalEnvironmentProfile,
}

// parseEnvironmentProfile converts the public flag into a closed profile set.
func parseEnvironmentProfile(value string) (environmentProfile, error) {
	profile := environmentProfile(strings.TrimSpace(value))
	for _, candidate := range environmentProfiles {
		if profile == candidate {
			return profile, nil
		}
	}
	return "", fmt.Errorf("--profile must be runtime, compile, development, or eval")
}

// directoryName maps dependency profiles onto the two reusable project environments.
func (p environmentProfile) directoryName() string {
	if p == developmentEnvironmentProfile || p == evalEnvironmentProfile {
		return "eval"
	}
	return "agent"
}

// stateFile shares a publication pointer so switching profiles invalidates the old cache.
func (p environmentProfile) stateFile() string {
	if p.directoryName() == "agent" {
		return environmentStateFile
	}
	return "environment-eval.json"
}

// requirementsLockFile keeps production resolution independent from development tools.
func (p environmentProfile) requirementsLockFile() string {
	if p == runtimeEnvironmentProfile {
		return runtimeRequirementsLockFile
	}
	return fmt.Sprintf("harnest-%s.lock", p)
}

// wheelExtras selects only capabilities required by this command and source tree.
func (p environmentProfile) wheelExtras(
	framework string, plan runtimeDependencyPlan,
) []string {
	extras := frameworkWheelExtras(framework, plan.HasMCP)
	// Include only the optional runtime extras actually referenced by this agent.
	extras = appendOptionalRuntimeExtras(extras, plan)
	if p == developmentEnvironmentProfile || (p == evalEnvironmentProfile && plan.CustomEvalOnly) {
		extras = append(extras, "test")
	}
	if p == evalEnvironmentProfile && !plan.CustomEvalOnly {
		extras = append(extras, "eval")
	}
	return extras
}

// appendOptionalRuntimeExtras appends optional Harnest extras in deterministic order.
func appendOptionalRuntimeExtras(extras []string, plan runtimeDependencyPlan) []string {
	if plan.HasA2A {
		extras = append(extras, "a2a")
	}
	if plan.HasCron {
		extras = append(extras, "cron")
	}
	if plan.HasPostgres {
		extras = append(extras, "postgres")
	}
	if plan.HasRedis {
		extras = append(extras, "redis")
	}
	if plan.HasTelemetry {
		extras = append(extras, "telemetry")
	}
	return extras
}

// frameworkWheelExtras selects an official adapter or the shared runtime for third-party plugins.
// Native authoring only needs the SDK. The plugin package owns its provider and MCP support.
func frameworkWheelExtras(framework string, mcp bool) []string {
	selected, ok := frameworks.Lookup(framework)
	if !ok || selected.InstallExtra == "" {
	// Third-party adapters may still depend on the former base runtime.
	if framework != "" && !frameworks.IsLoop(framework) {
		return []string{"runtime"}
	}
		return []string{}
	}
	extras := []string{selected.InstallExtra}
	if mcp {
		extras = append(extras, selected.InstallExtra+"-mcp")
	}
	return extras
}

// harnestRequirement renders the Harnest requirement line, omitting the
// brackets when a plugin-only environment selects no extras.
func harnestRequirement(extras []string, location string) string {
	name := "harnest"
	if len(extras) > 0 {
		name += "[" + strings.Join(extras, ",") + "]"
	}
	if location == "" {
		return name
	}
	return name + " @ " + location
}

// frameworkPackageRequirements returns the plugin adapter requirement an agent
// environment installs alongside Harnest; default frameworks need none.
func frameworkPackageRequirements(framework engine.AgentFramework) []string {
	if framework.Package == "" {
		return []string{}
	}
	return []string{framework.Package}
}
