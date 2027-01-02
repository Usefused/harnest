// Runs the exchange with the builder model until it returns a proposal that the user can review.
package studio

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

const (
	// maxBuilderTurns limits the requests for one proposal, including lookups and a correction.
	maxBuilderTurns = 9
	maxSourceRounds = 2
)

//go:embed assets/builder/instructions.md
var builderInstructions string

// builderReply is one answer of the model. The instructions describe each form.
type builderReply struct {
	Kind          string           `json:"kind"`
	Summary       string           `json:"summary"`
	Files         []sourceDocument `json:"files"`
	ReadFiles     []string         `json:"read_files"`
	ReadGuides    []string         `json:"read_guides"`
	PackResources []string         `json:"pack_resources"`
	FusedDiscover *discoveryQuery  `json:"fused_discover"`
	MCPPlan       *mcpPlan         `json:"mcp_plan"`
}

// builderRun is the state of one request.
type builderRun struct {
	server       *Server
	request      builderRequest
	root         string
	model        llm.ModelConfig
	timeout      time.Duration
	context      *builderContext
	progress     func(string)
	sourceRounds int
	corrected    bool
}

// runBuilder returns a proposal, a message, or an MCP or pack review. It never changes the project.
func (s *Server) runBuilder(ctx context.Context, request builderRequest, progress func(string)) (map[string]any, error) {
	if err := request.check(); err != nil {
		return nil, err
	}
	model, err := s.builder.resolve(request)
	if err != nil {
		return nil, err
	}
	root, err := s.resolveProjectDir(request.Project)
	if err != nil {
		return nil, err
	}
	progress("Reading the selected files")
	context, err := s.newBuilderContext(root, request)
	if err != nil {
		return nil, err
	}
	seconds := clampLimit(request.Timeout, s.builder.timeout, maxBuilderTimeout)
	run := &builderRun{
		server: s, request: request, root: root, model: model, timeout: time.Duration(seconds) * time.Second, context: context, progress: progress,
	}
	for range maxBuilderTurns {
		proposal, err := run.turn(ctx)
		if proposal != nil || err != nil {
			return proposal, err
		}
	}
	return nil, upstream("The builder needed too many steps. Select the relevant files or make the request smaller.")
}

// turn asks the model once. It returns nothing when the model needs another turn.
func (b *builderRun) turn(ctx context.Context) (map[string]any, error) {
	b.progress("Waiting for the builder model")
	content, err := b.ask(ctx)
	if err != nil {
		return nil, err
	}
	reply, err := parseReply(content)
	if err != nil {
		return nil, b.correct(err)
	}
	b.context.Validation = ""
	switch {
	case reply.FusedDiscover != nil:
		return nil, b.discover(ctx, *reply.FusedDiscover)
	case reply.MCPPlan != nil:
		return b.connect(ctx, *reply.MCPPlan)
	case len(reply.PackResources) > 0:
		return b.server.preparePack(b.request.Project, reply.PackResources)
	case len(reply.ReadGuides) > 0:
		b.progress("Reading the Harnest guides")
		if err := b.context.addGuides(b.server.cfg.Guides, reply.ReadGuides); err != nil {
			return nil, b.correct(err)
		}
		return nil, nil
	}
	if missing := b.unseen(reply); len(missing) > 0 {
		return nil, b.readMore(missing)
	}
	return b.finish(ctx, reply)
}

// ask sends the instructions and the context to the model.
func (b *builderRun) ask(ctx context.Context) (string, error) {
	message, err := b.context.encode(b.request.Prompt)
	if err != nil {
		return "", err
	}
	client := b.server.cfg.LLMClient
	if client == nil {
		// The context below carries the time limit that the user chose.
		client = llm.NewHTTPClient(&http.Client{})
	}
	limited, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	result, err := client.Stream(limited, llm.StreamRequest{
		Model: b.model, Instructions: builderInstructions,
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: message}}}},
	}, nil)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return "", upstream("The model did not finish within %d seconds. Raise the limit in the model settings, or make the request smaller.", int(b.timeout.Seconds()))
	case err != nil:
		return "", modelFailure(err)
	default:
		return result.Text, nil
	}
}

// modelFailure explains what to check. The provider's own text can repeat credentials, so it stays out.
func modelFailure(err error) error {
	var status *llm.HTTPStatusError
	if !errors.As(err, &status) {
		return upstream("The model could not be reached. Check its name, the endpoint and your network.")
	}
	reasons := map[int]string{
		http.StatusUnauthorized:    "The provider rejected the API key. Set a valid key and start Studio again.",
		http.StatusForbidden:       "The provider denied access. Check that your account may use this model.",
		http.StatusNotFound:        "The provider does not know this model or endpoint. Check both names.",
		http.StatusTooManyRequests: "The provider is limiting your requests, or your quota is used up. Try again later.",
	}
	if reason := reasons[status.StatusCode]; reason != "" {
		return upstream("%s (HTTP %d)", reason, status.StatusCode)
	}
	return upstream("The model request failed with HTTP %d. Check the model name and its limits.", status.StatusCode)
}

var fencedBlock = regexp.MustCompile("(?s)```(?:json)?[ \t]*\n(.*?)\n[ \t]*```")

// parseReply reads the JSON answer, also from one code block. Plain text counts as a message.
func parseReply(content string) (builderReply, error) {
	text := strings.TrimSpace(content)
	if blocks := fencedBlock.FindAllStringSubmatch(text, -1); !strings.HasPrefix(text, "{") && len(blocks) == 1 {
		text = strings.TrimSpace(blocks[0][1])
	}
	var reply builderReply
	switch {
	case text == "":
		return reply, invalid("The model returned an empty answer.")
	case !strings.HasPrefix(text, "{"):
		return builderReply{Kind: "message", Summary: text}, nil
	}
	if err := json.Unmarshal([]byte(text), &reply); err != nil {
		return reply, invalid("The answer is not one valid JSON object: %v", err)
	}
	return reply, nil
}

// correct gives the model one chance to fix its answer. The second problem goes to the user.
func (b *builderRun) correct(problem error) error {
	if b.corrected {
		return upstream("The builder could not prepare a valid change. %v", problem)
	}
	b.corrected = true
	b.context.Validation = problem.Error()
	b.progress("Asking the builder to correct its answer")
	return nil
}

// discover looks something up in Fused if the user allowed it.
func (b *builderRun) discover(ctx context.Context, query discoveryQuery) error {
	if !b.request.AllowFusedDiscovery {
		return invalid("The builder wants to look up your Fused services. Allow Fused discovery below the prompt and try again.")
	}
	b.progress("Looking up " + query.Action + " in Fused")
	result, err := b.server.fused.discover(ctx, query)
	if err != nil {
		return err
	}
	b.context.Fused.Results = append(b.context.Fused.Results, fusedLookup{Query: query, Result: result})
	return nil
}

// connect prepares an MCP connection. The model can choose neither another project nor a token.
func (b *builderRun) connect(ctx context.Context, plan mcpPlan) (map[string]any, error) {
	plan.Project, plan.Bearer = b.request.Project, ""
	b.progress("Preparing the MCP connection")
	return b.server.prepareMCP(ctx, plan)
}

// unseen lists files that the model asked for, or changed without knowing their content.
func (b *builderRun) unseen(reply builderReply) []string {
	missing := []string{}
	wanted := slices.Clone(reply.ReadFiles)
	for _, file := range reply.Files {
		if slices.Contains(b.context.ProjectFiles, file.Path) {
			wanted = append(wanted, file.Path)
		}
	}
	for _, rel := range wanted {
		if !b.context.seen(rel) && !slices.Contains(missing, rel) {
			missing = append(missing, rel)
		}
	}
	return missing
}

// readMore adds project source if the user allowed it.
func (b *builderRun) readMore(missing []string) error {
	names := strings.Join(missing, ", ")
	if !b.request.AllowRelatedSource {
		return invalid("The builder needs %s. Select these files, or allow related source, and try again.", names)
	}
	for _, rel := range missing {
		if !slices.Contains(b.context.ProjectFiles, rel) {
			return b.correct(invalid("%s is not in project_files.", rel))
		}
	}
	if b.sourceRounds >= maxSourceRounds {
		return invalid("The builder keeps asking for more source. Select the relevant files and try again.")
	}
	b.sourceRounds++
	b.progress("Reading " + names)
	return b.context.addSource(b.root, missing)
}

// finish turns the answer into a message or into changes for review.
func (b *builderRun) finish(ctx context.Context, reply builderReply) (map[string]any, error) {
	read := []string{}
	for _, file := range b.context.Files {
		read = append(read, file.Path)
	}
	if len(reply.Files) == 0 {
		if strings.TrimSpace(reply.Summary) == "" {
			return nil, b.correct(invalid("The answer has neither a summary nor files."))
		}
		return map[string]any{"kind": "message", "summary": reply.Summary, "files": []proposedFile{}, "context_paths": read}, nil
	}
	b.progress("Checking the proposed files")
	files, err := b.review(ctx, reply.Files)
	if err != nil {
		return nil, b.correct(err)
	}
	return map[string]any{"summary": firstText(reply.Summary, "Review the proposed changes."), "files": files, "context_paths": read}, nil
}

// review binds the proposal to the revisions the model saw and checks the syntax.
func (b *builderRun) review(ctx context.Context, proposed []sourceDocument) ([]proposedFile, error) {
	if len(proposed) > maxBuilderFiles {
		return nil, invalid("Change at most %d files at once.", maxBuilderFiles)
	}
	files := []proposedFile{}
	for _, file := range proposed {
		if slices.ContainsFunc(files, func(other proposedFile) bool { return other.Path == file.Path }) {
			return nil, invalid("%s appears twice.", file.Path)
		}
		if _, err := projectPath(b.root, file.Path); err != nil {
			return nil, err
		}
		change := proposedFile{Path: file.Path, Text: file.Text}
		if index := slices.IndexFunc(b.context.Files, func(seen sourceDocument) bool { return seen.Path == file.Path }); index >= 0 {
			change.Before, change.Revision = b.context.Files[index].Text, b.context.Files[index].Revision
		}
		if err := checkSyntax(ctx, file); err != nil {
			return nil, err
		}
		files = append(files, change)
	}
	return files, nil
}

// checkSyntax reports the first error of a file. Without a checker for its language the file passes.
func checkSyntax(ctx context.Context, file sourceDocument) error {
	items, err := diagnoseBuffer(ctx, file.Path, file.Text)
	if err != nil {
		return nil
	}
	for _, item := range items {
		if item.Severity == "error" {
			return fmt.Errorf("%s, line %d: %s", file.Path, item.Start.Row, item.Message)
		}
	}
	return nil
}
