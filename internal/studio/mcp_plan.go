// Prepares an MCP connection for review and, after approval, creates its server, token and source file.
package studio

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/goruntime/connectors"
)

const fusedTokenDays = 7

type serviceSelection struct {
	Slug       string   `json:"slug"`
	Version    string   `json:"version"`
	Operations []string `json:"operations"`
	SelectAll  bool     `json:"select_all"`
}

// mcpPlan describes a direct address, an existing Fused server, or a new one.
type mcpPlan struct {
	Project      string             `json:"project"`
	Kind         string             `json:"kind"`
	Resource     string             `json:"resource"`
	Owner        string             `json:"owner"`
	Name         string             `json:"name"`
	Version      string             `json:"version"`
	ServerOffset int                `json:"server_offset"`
	Description  string             `json:"description"`
	Bucket       string             `json:"bucket"`
	OwnerTeam    string             `json:"owner_team"`
	Services     []serviceSelection `json:"services"`
	URL          string             `json:"url"`
	Bearer       string             `json:"bearer"`
}

// mcpReview is a connection that waits for approval. It keeps the token out of the browser.
type mcpReview struct {
	plan     mcpPlan
	config   map[string]any
	endpoint string
	token    string
	variable string
	revision string
	// started is set before the first change in Fused, so an unclear result is never repeated.
	started bool
}

// planMCP validates the connection without creating anything.
func (s *Server) planMCP(r *http.Request, body mcpPlan) (any, error) {
	return s.prepareMCP(r.Context(), body)
}

// prepareMCP returns the source change and the details for review. Build with AI uses it as well.
func (s *Server) prepareMCP(ctx context.Context, plan mcpPlan) (map[string]any, error) {
	root, err := s.resolveProjectDir(plan.Project)
	if err != nil {
		return nil, err
	}
	if !componentNamePattern.MatchString(plan.Resource) {
		return nil, invalid("Use a resource name with lowercase letters, digits, - or _ that starts with a letter.")
	}
	plan.Resource = strings.ReplaceAll(plan.Resource, "-", "_")
	folder, err := ownerFolder(root, plan.Owner)
	if err != nil {
		return nil, err
	}
	review := &mcpReview{plan: plan, token: plan.Bearer}
	if review.endpoint, review.config, err = s.fused.resolvePlan(ctx, plan); err != nil {
		return nil, err
	}
	if plan.Kind != "http" || plan.Bearer != "" {
		review.variable = tokenVariable(folder, plan.Resource)
	}
	change, err := propose(root, review.path(folder), review.source())
	if err != nil {
		return nil, err
	}
	review.revision = change.Revision
	token, err := s.mcpReviews.remember(review)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"mcp_review": token, "summary": "Review the MCP connection before you apply it.",
		"files": []proposedFile{change}, "connection": review.describe(),
	}, nil
}

// ownerFolder returns the folder of the agent that gets the connection.
func ownerFolder(root, owner string) (string, error) {
	agents := findAgents(root, listProjectFiles(root))
	if owner == "" {
		return "", nil
	}
	index := slices.IndexFunc(agents, func(agent ownedAgent) bool { return agent.ID == owner })
	if index < 0 {
		return "", invalid("Choose an agent of this project as the owner.")
	}
	return agents[index].Folder, nil
}

// tokenVariable names the token after its owner and resource, for example BILLING_CRM_MCP_TOKEN.
func tokenVariable(folder, resource string) string {
	parts := []string{}
	for _, part := range strings.Split(folder, "/") {
		if part != "" && part != "subagents" {
			parts = append(parts, part)
		}
	}
	name := strings.Join(append(parts, resource, "mcp", "token"), "_")
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// path returns the source file of the connection.
func (m *mcpReview) path(folder string) string {
	return path.Join(folder, "mcp", m.plan.Resource+".yaml")
}

// source writes the same declaration as `harnest add mcp`. It names the token's variable, never the token.
func (m *mcpReview) source() string {
	address := m.endpoint
	if address == "" {
		address = "https://created-when-applied.invalid"
	}
	text := fmt.Sprintf("transport: streamable_http\nurl: %s\n", address)
	if m.variable != "" {
		text += fmt.Sprintf("headersEnv:\n  Authorization: \"Bearer ${%s}\"\n", m.variable)
	}
	return text + "allowTools: []\ndenyTools: []\n"
}

// describe returns the facts that the user approves.
func (m *mcpReview) describe() map[string]any {
	variables := []string{}
	if m.variable != "" {
		variables = append(variables, m.variable)
	}
	details := map[string]any{
		"kind": m.plan.Kind, "name": firstText(m.plan.Name, m.plan.Resource), "url": m.endpoint, "owner": firstText(m.plan.Owner, "root agent"),
		"owner_team": m.plan.OwnerTeam, "configuration": m.config, "credential_variables": variables,
	}
	if m.plan.Kind != "http" {
		details["token_lifetime_days"] = fusedTokenDays
	}
	return details
}

// resolvePlan returns the address of the server, or the configuration of a new one.
func (f *fusedConnection) resolvePlan(ctx context.Context, plan mcpPlan) (string, map[string]any, error) {
	if plan.Kind == "http" {
		return plan.URL, nil, checkEndpoint(plan.URL)
	}
	client, session := f.current()
	if !client.Connected(session) {
		return "", nil, conflict("Connect to Fused first.")
	}
	switch plan.Kind {
	case "existing":
		page, _, err := client.Servers(ctx, session, fusedPageSize, min(max(plan.ServerOffset, 0), maxFusedOffset))
		if err != nil {
			return "", nil, fusedFailure("list its servers")
		}
		endpoint, err := client.Endpoint(page, plan.Name, plan.Version)
		if err != nil {
			return "", nil, conflict("This server version is not active any more. Choose another one.")
		}
		return endpoint, nil, nil
	case "create":
		config, err := serverConfiguration(plan)
		if err != nil {
			return "", nil, err
		}
		return "", config, f.checkServices(ctx, plan.Services)
	default:
		return "", nil, invalid("Choose a direct, existing or new MCP server.")
	}
}

// serverConfiguration contains only what the user selected.
func serverConfiguration(plan mcpPlan) (map[string]any, error) {
	if strings.TrimSpace(plan.Name) == "" || len(plan.Services) == 0 {
		return nil, invalid("Name the server and add at least one service.")
	}
	services := map[string]any{}
	for _, service := range plan.Services {
		selection := map[string]any{"version": service.Version}
		switch {
		case services[service.Slug] != nil:
			return nil, invalid("Add each service once.")
		case service.SelectAll:
			selection["select_all"] = true
		case len(service.Operations) == 0:
			return nil, invalid("Select operations of %s, or allow all of them.", service.Slug)
		default:
			selection["operations"] = service.Operations
		}
		services[service.Slug] = selection
	}
	return map[string]any{
		"apiVersion": "fused/v1", "kind": "mcp", "name": plan.Name, "version": firstText(plan.Version, "1.0.0"),
		"description": firstText(plan.Description, plan.Name), "bucket": firstText(plan.Bucket, "default"), "services": services,
	}, nil
}

// checkServices refuses services and operations that Fused does not list, for example ones a model made up.
func (f *fusedConnection) checkServices(ctx context.Context, selected []serviceSelection) error {
	client, session := f.current()
	available, err := client.Services(ctx, session)
	if err != nil {
		return fusedFailure("list its services")
	}
	for _, choice := range selected {
		index := slices.IndexFunc(available, func(service connectors.Service) bool {
			return service.Slug == choice.Slug && service.Version == choice.Version
		})
		if index < 0 {
			return invalid("Your workspace has no service %s %s.", choice.Slug, choice.Version)
		}
		if choice.SelectAll {
			continue
		}
		operations, err := client.Operations(ctx, session, available[index].ID, choice.Version)
		if err != nil {
			return fusedFailure("list its operations")
		}
		for _, id := range choice.Operations {
			if !slices.ContainsFunc(operations, func(operation connectors.Operation) bool { return operation.ID == id }) {
				return invalid("%s has no operation %s.", choice.Slug, id)
			}
		}
	}
	return nil
}

// applyMCP carries out a reviewed connection once.
func (s *Server) applyMCP(r *http.Request, body reviewRequest) (any, error) {
	review, err := s.mcpReviews.find(body.Review)
	if err != nil {
		return nil, err
	}
	root, err := s.resolveProjectDir(review.plan.Project)
	if err != nil {
		return nil, err
	}
	folder, err := ownerFolder(root, review.plan.Owner)
	if err != nil {
		return nil, err
	}
	rel := review.path(folder)
	// A changed file must stop the connection before anything is created in Fused.
	if _, err := checkRevisions(root, []sourceDocument{{Path: rel, Revision: review.revision}}); err != nil {
		return nil, err
	}
	if err := s.fused.provision(r.Context(), review); err != nil {
		return nil, err
	}
	if review.variable != "" {
		if err := saveBinding(root, review.variable, review.token); err != nil {
			return nil, err
		}
	}
	if _, err := applyChanges(root, []sourceDocument{{Path: rel, Text: review.source(), Revision: review.revision}}); err != nil {
		return nil, err
	}
	s.mcpReviews.forget(body.Review)
	return map[string]any{"applied": true, "project": review.plan.Project, "files": []string{rel}, "restart_required": true}, nil
}

// provision creates the server and its token. A retry after a local problem reuses both.
func (f *fusedConnection) provision(ctx context.Context, review *mcpReview) error {
	if review.plan.Kind == "http" || review.token != "" {
		return nil
	}
	if review.started {
		return conflict("It is unclear whether Fused created this server. Check your servers in Fused, then prepare a new connection.")
	}
	review.started = true
	client, session := f.current()
	var err error
	if review.config != nil {
		if review.endpoint, err = client.Deploy(ctx, session, review.config, review.plan.OwnerTeam); err != nil {
			return fusedFailure("create the server")
		}
	}
	suffix, err := randomHex(6)
	if err != nil {
		return err
	}
	if review.token, err = client.IssueToken(ctx, session, review.plan.Name, "studio-"+suffix); err != nil {
		return fusedFailure("issue a token for the server")
	}
	return nil
}
