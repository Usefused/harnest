// Shares embedded project loading and opt-in local development routes across SDKs.
package embeddedapp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/connectors"
	"harnest.dev/harnest/internal/goruntime/devstudio"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

// OpenBundle loads a trusted compiled directory, preserving its IR, packs and mixed-language workers.
func OpenBundle(ctx context.Context, dir string, opts goruntime.BuildOptions) (*goruntime.WiredRuntime, error) {
	root, err := filepath.Abs(dir)
	// Never execute a worker until its bundle has passed the loader's validation.
	if err != nil {
		return nil, err
	}
	doc, err := agentir.LoadFile(filepath.Join(root, "agent-ir.json"))
	if err != nil {
		return nil, err
	}
	if err = doc.ValidateDeep(); err != nil {
		return nil, err
	}
	opts.EmbeddedIdentity = true
	return goappbridge.BuildRuntime(ctx, doc, root, opts)
}

// Workspace opts into local project inspection. Editing requires a separate affirmative flag.
type Workspace struct {
	Directory string `json:"directory"`
	Editable  bool   `json:"editable"`
}

// Configure validates the explicit workspace before mounting either development service.
func (w Workspace) Configure(opts *goruntime.BuildOptions) error {
	// An ordinary embedded agent never implicitly exposes its working directory.
	if w.Directory == "" {
		if w.Editable {
			return fmt.Errorf("editing requires an explicit project directory")
		}
		return nil
	}
	root, err := filepath.Abs(w.Directory)
	if err != nil {
		return err
	}
	// Refuse unrelated directories and files before granting any authoring access.
	if info, err := os.Stat(filepath.Join(root, "config.yaml")); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("workspace requires a project config.yaml")
	}
	w.Directory = root
	opts.DevelopmentRoutes = w.routes
	return nil
}

// routes attaches the same revision-checked authoring and connector handlers used by the CLI.
func (w Workspace) routes(doc *agentir.Document) []httpserver.CustomRoute {
	doc.Runtime.Server.Playground = true
	store := devstudio.NewStore(devstudio.Config{Document: doc, ProjectDir: w.Directory, Editable: w.Editable})
	cfg := connectors.Config{ProjectDir: w.Directory, Editable: w.Editable}
	// Supplying a writer is a separate capability from reading the project.
	if w.Editable {
		cfg.Writer = store
	}
	var routes []httpserver.CustomRoute
	for _, route := range store.Routes() {
		routes = append(routes, localRoute(route.Pattern, route.Handler))
	}
	for _, route := range connectors.Routes(cfg) {
		routes = append(routes, localRoute(route.Pattern, route.Handler))
	}
	return routes
}

// localRoute keeps developer operations on loopback even if the agent itself serves remote users.
func localRoute(pattern string, h http.Handler) httpserver.CustomRoute {
	return httpserver.CustomRoute{Pattern: pattern, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		// Treat missing or unparseable peer addresses as untrusted.
		if err != nil || !net.ParseIP(host).IsLoopback() {
			http.Error(w, "local requests only", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})}
}
