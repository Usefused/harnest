// Tests filesystem/config detection of optional runtime extras and BYO-OTel conflict prevention.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/runtimewheel"
)

// mustWriteNestedFixture creates missing parent directories before writing a test file.
func mustWriteNestedFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(t, path, contents)
}

// mustInspectAgentPlan loads a test bundle and returns its inspected runtimeDependencyPlan.
func mustInspectAgentPlan(t *testing.T, root string) runtimeDependencyPlan {
	t.Helper()
	bundle, err := loadAgentBundle(root)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := inspectRuntimeDependencyPlan(bundle)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// hasAnyOptionalFeatureFlag reports whether any optional extra flag is set on plan.
func hasAnyOptionalFeatureFlag(plan runtimeDependencyPlan) bool {
	return slices.Contains(
		[]bool{plan.HasMCP, plan.HasCron, plan.HasPostgres, plan.HasRedis, plan.HasA2A, plan.HasTelemetry},
		true,
	)
}

// mustComputeFingerprints returns the environment and runtime-lock fingerprints for a test agent.
func mustComputeFingerprints(t *testing.T, root string, wheel runtimewheel.Artifact) (string, string) {
	t.Helper()
	bundle, err := loadAgentBundle(root)
	if err != nil {
		t.Fatal(err)
	}
	plan := mustInspectAgentPlan(t, root)
	envFP, err := environmentFingerprint(bundle, wheel, plan, runtimeEnvironmentProfile)
	if err != nil {
		t.Fatal(err)
	}
	lockFP, err := runtimeLockInputFingerprint(bundle, wheel, plan, runtimeEnvironmentProfile)
	if err != nil {
		t.Fatal(err)
	}
	return envFP, lockFP
}

// TestMinimalAgentOmitsOptionalRuntimeExtras verifies a fresh scaffold selects only its framework extra.
func TestMinimalAgentOmitsOptionalRuntimeExtras(t *testing.T) {
	for _, framework := range []string{"adk", "langgraph"} {
		t.Run(framework, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), framework+"-minimal")
			if err := createScaffoldForFramework(root, framework+"-minimal", framework); err != nil {
				t.Fatal(err)
			}
			// Scaffolded _-prefixed examples and comment notes must never trigger optional extras.
			mustWriteEnvironmentFixture(t, filepath.Join(root, "cron", "_example.py"), "from harnest.cron import cron\n")
			mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "notes.py"), "# PostgresStore RedisStore TelemetryExporter\n")

			plan := mustInspectAgentPlan(t, root)
			if hasAnyOptionalFeatureFlag(plan) {
				t.Fatalf("minimal %s agent enabled unexpected optional flags: %+v", framework, plan)
			}
			extras := runtimeEnvironmentProfile.wheelExtras(framework, plan)
			if !slices.Equal(extras, []string{framework}) {
				t.Fatalf("minimal %s wheelExtras = %v, want [%s]", framework, extras, framework)
			}
		})
	}
}

// TestOptionalExtraDetectionSelectsMatchingWheelExtras exercises cron, postgres, redis, a2a, and telemetry signals.
func TestOptionalExtraDetectionSelectsMatchingWheelExtras(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(t *testing.T, root string)
		wantExtra string
	}{
		{
			name: "cron directory file",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "cron", "daily_report.py"), "def daily_report():\n    return True\n")
			},
			wantExtra: "cron",
		},
		{
			name: "cron subagent folder",
			setup: func(t *testing.T, root string) {
				mustWriteNestedFixture(t, filepath.Join(root, "subagents", "worker", "cron", "sync.py"), "def sync():\n    return True\n")
			},
			wantExtra: "cron",
		},
		{
			name: "cron python import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "tools", "schedule.py"), "from harnest.cron import create\n")
			},
			wantExtra: "cron",
		},
		{
			name: "postgres store import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "storage.py"), "from harnest.store import PostgresStore\n")
			},
			wantExtra: "postgres",
		},
		{
			name: "harnest_postgres module import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "storage.py"), "import harnest_postgres\n")
			},
			wantExtra: "postgres",
		},
		{
			name: "redis store import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "storage.py"), "from harnest.store import RedisStore\n")
			},
			wantExtra: "redis",
		},
		{
			name: "harnest_redis module import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "storage.py"), "from harnest_redis import RedisMemoryStore\n")
			},
			wantExtra: "redis",
		},
		{
			name: "config server a2a enabled",
			setup: func(t *testing.T, root string) {
				configPath := filepath.Join(root, "config.yaml")
				contents := string(mustReadTestFile(t, configPath)) + "\nserver:\n  a2a: true\n"
				mustWriteEnvironmentFixture(t, configPath, contents)
			},
			wantExtra: "a2a",
		},
		{
			name: "config server a2a env template",
			setup: func(t *testing.T, root string) {
				configPath := filepath.Join(root, "config.yaml")
				contents := string(mustReadTestFile(t, configPath)) + "\nserver:\n  a2a: \"${ENABLE_A2A}\"\n"
				mustWriteEnvironmentFixture(t, configPath, contents)
			},
			wantExtra: "a2a",
		},
		{
			name: "legacy server.yaml a2a enabled",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "server.yaml"), "apiVersion: harnest.dev/v1alpha1\nkind: Server\na2a: true\n")
			},
			wantExtra: "a2a",
		},
		{
			name: "outbound harnest.a2a import",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "tools", "delegate.py"), "from harnest.a2a import RemoteAgent\n")
			},
			wantExtra: "a2a",
		},
		{
			name: "lifecycle telemetry exporter hook",
			setup: func(t *testing.T, root string) {
				mustWriteEnvironmentFixture(t, filepath.Join(root, "lifecycle", "telemetry.py"), "from harnest import lifecycle\n@lifecycle.telemetry_exporter\ndef export():\n    return None\n")
			},
			wantExtra: "telemetry",
		},
		{
			name: "config.yaml OTLP endpoint",
			setup: func(t *testing.T, root string) {
				configPath := filepath.Join(root, "config.yaml")
				original := string(mustReadTestFile(t, configPath))
				updated := strings.Replace(
					original,
					"  environment:\n",
					"  environment:\n    OTEL_EXPORTER_OTLP_ENDPOINT: http://collector:4318\n",
					1,
				)
				if updated == original {
					updated = strings.Replace(
						original,
						"  environment: {}",
						"  environment:\n    OTEL_EXPORTER_OTLP_ENDPOINT: http://collector:4318",
						1,
					)
				}
				mustWriteEnvironmentFixture(t, configPath, updated)
			},
			wantExtra: "telemetry",
		},
		{
			name: "extension telemetry.exporter capability",
			setup: func(t *testing.T, root string) {
				extDir := filepath.Join(root, "extensions", "otlp-sink")
				mustWriteNestedFixture(t, filepath.Join(extDir, "extension.yaml"), "name: otlp-sink\nversion: 0.1.0\ncapabilities:\n  - telemetry.exporter\n")
			},
			wantExtra: "telemetry",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "feature-agent")
			if err := createScaffold(root, "feature-agent"); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, root)
			bundle, err := loadAgentBundle(root)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := inspectRuntimeDependencyPlan(bundle)
			if err != nil {
				t.Fatal(err)
			}
			extras := runtimeEnvironmentProfile.wheelExtras("adk", plan)
			if !slices.Contains(extras, tc.wantExtra) {
				t.Fatalf("wheelExtras = %v, want %q included (plan=%+v)", extras, tc.wantExtra, plan)
			}
		})
	}
}

// TestBYOOTelInPyprojectSuppressesHarnestTelemetryExtra ensures user-declared OTel avoids version conflicts.
func TestBYOOTelInPyprojectSuppressesHarnestTelemetryExtra(t *testing.T) {
	root := filepath.Join(t.TempDir(), "byo-otel-agent")
	if err := createScaffold(root, "byo-otel-agent"); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(
		t,
		filepath.Join(root, "lifecycle", "telemetry.py"),
		"from harnest import lifecycle\n@lifecycle.telemetry_exporter\ndef export():\n    return None\n",
	)
	mustWriteEnvironmentFixture(
		t,
		filepath.Join(root, "pyproject.toml"),
		"[project]\nname = \"byo-otel-agent\"\nversion = \"0.1.0\"\ndependencies = [\"opentelemetry-api>=1.25,<2\", \"opentelemetry-sdk>=1.25,<2\"]\n",
	)

	bundle, err := loadAgentBundle(root)
	if err != nil {
		t.Fatal(err)
	}
	// Policy check must allow teams to bring their own opentelemetry-* packages.
	if err := validateAgentDependencyPolicy(bundle); err != nil {
		t.Fatalf("dependency policy rejected BYO-OTel: %v", err)
	}
	plan, err := inspectRuntimeDependencyPlan(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if plan.HasTelemetry {
		t.Fatalf("HasTelemetry must be false when pyproject.toml declares opentelemetry-*: %+v", plan)
	}
	extras := runtimeEnvironmentProfile.wheelExtras("adk", plan)
	if slices.Contains(extras, "telemetry") {
		t.Fatalf("BYO-OTel wheelExtras unexpectedly included telemetry: %v", extras)
	}
}

// TestOptionalExtraChangeInvalidatesEnvironmentAndLockFingerprints protects cached venvs and frozen locks.
func TestOptionalExtraChangeInvalidatesEnvironmentAndLockFingerprints(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fingerprint-agent")
	if err := createScaffold(root, "fingerprint-agent"); err != nil {
		t.Fatal(err)
	}
	wheel := runtimewheel.Artifact{Name: "harnest-0.5.0-py3-none-any.whl", Contents: []byte("wheel")}
	beforeEnv, beforeLock := mustComputeFingerprints(t, root, wheel)

	mustWriteNestedFixture(t, filepath.Join(root, "cron", "nightly.py"), "def nightly():\n    return True\n")
	afterEnv, afterLock := mustComputeFingerprints(t, root, wheel)
	if beforeEnv == afterEnv {
		t.Fatal("adding a cron file did not invalidate environmentFingerprint")
	}
	if beforeLock == afterLock {
		t.Fatal("adding a cron file did not invalidate runtimeLockInputFingerprint")
	}
}
