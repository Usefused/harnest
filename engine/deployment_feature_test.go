// Verifies deployment helpers remain disabled unless HARNEST_ENABLE_DEPLOYMENT=true is set.
package engine

import (
	"context"
	"strings"
	"testing"
)

// TestDeploymentDisabled blocks public pipeline and direct process adapter entrypoints.
func TestDeploymentDisabled(t *testing.T) {
	t.Setenv("HARNEST_ENABLE_DEPLOYMENT", "")
	deployer := &recordingDeployer{}
	for _, err := range []error{
		DeployAll(context.Background(), DeploymentPlan{}, deployer),
		(CommandDeployer{Command: "/missing/deployer"}).Deploy(context.Background(), Bundle{}),
	} {
		// Fail if any deployment entrypoint executes without the explicit env opt-in.
		if err == nil || !strings.Contains(err.Error(), "HARNEST_ENABLE_DEPLOYMENT=true") {
			t.Fatalf("expected feature error before validation or execution, got %v", err)
		}
	}
}
