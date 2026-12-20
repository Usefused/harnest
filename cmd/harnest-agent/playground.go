//go:build !harnest_pack && (!harnest_slim || harnest_Playground)

// Harnest-agent mounts Studio and connector APIs in Playground-enabled builds.
package main

import (
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/connectors"
	"harnest.dev/harnest/internal/goruntime/devstudio"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

// init registers the standalone read-only developer APIs.
func init() { buildLauncherPlaygroundRoutes = launcherPlaygroundRoutes }

// launcherPlaygroundRoutes mounts read-only Studio, MCP, Authoring, and Connectors routes when Playground is active.
func launcherPlaygroundRoutes(doc *agentir.Document, artifact string) []httpserver.CustomRoute {
	// Skip developer routes when Playground serving is disabled on the standalone executable.
	if doc == nil || !doc.Runtime.Server.Playground {
		return nil
	}
	studioRoutes := devstudio.Routes(devstudio.Config{
		ProjectDir: artifact,
		Editable:   false,
		Document:   doc,
	})
	connectorRoutes := connectors.Routes(connectors.Config{
		ProjectDir: artifact,
		Editable:   false,
	})
	out := make([]httpserver.CustomRoute, 0, len(studioRoutes)+len(connectorRoutes))
	for _, r := range studioRoutes {
		out = append(out, httpserver.CustomRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	for _, r := range connectorRoutes {
		out = append(out, httpserver.CustomRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	return out
}
