// `harnest skills`: shows or installs the embedded Harnest guidance for coding agents and manages learned skills.

package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/governance"
	"harnest.dev/harnest/internal/packengine"
)

const (
	authoringSkillRoot      = "authoring_skill/harnest-authoring"
	authoringSkillName      = "harnest-authoring"
	authenticationSkillRoot = "authoring_skill/harnest-authentication"
	authenticationSkillName = "harnest-authentication"
	studioSkillName         = "harnest-studio"
	studioUISkillName       = "harnest-studio-ui"
)

type bundledCodingAgentSkill struct {
	name  string
	root  string
	files fs.FS
}

var bundledCodingAgentSkills = []bundledCodingAgentSkill{
	{name: authoringSkillName, root: authoringSkillRoot},
	{name: authenticationSkillName, root: authenticationSkillRoot},
	{name: studioSkillName, root: "authoring_skill/" + studioSkillName},
	{name: studioUISkillName, root: "authoring_skill/" + studioUISkillName},
}

// effectiveCodingAgentSkills merges Harnest's built-ins with embedded and explicit --governance skills.
func (a *application) effectiveCodingAgentSkills(extraPacks ...string) []bundledCodingAgentSkill {
	skills := make([]bundledCodingAgentSkill, 0, len(bundledCodingAgentSkills))
	for _, skill := range bundledCodingAgentSkills {
		skill.files = authoringSkill
		skills = append(skills, skill)
	}
	if a.embeddedPack != nil {
		packFS := os.DirFS(a.embeddedPack.Root)
		for _, entry := range a.embeddedPack.Manifest.Skills {
			skills = mergeCodingAgentSkill(skills, bundledCodingAgentSkill{
				name:  entry.Name,
				root:  entry.Root,
				files: packFS,
			})
		}
	}
	for _, packDir := range extraPacks {
		skills = mergeDiskPackSkills(skills, packDir)
	}
	return skills
}

// mergeDiskPackSkills appends coding-IDE skills declared in pack.yaml or pack.go for an explicit --governance directory.
func mergeDiskPackSkills(skills []bundledCodingAgentSkill, packDir string) []bundledCodingAgentSkill {
	loaded, err := governance.LoadPack(packDir)
	if err != nil {
		return skills
	}
	rels := append([]string(nil), loaded.Manifest.Skills...)
	if packengine.HasPackGo(packDir) {
		if desc, err := packengine.Describe(context.Background(), packDir); err == nil {
			rels = mergeUniqueStrings(rels, desc.Skills)
		}
	}
	packFS := os.DirFS(loaded.Dir)
	for _, rel := range rels {
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		skills = mergeCodingAgentSkill(skills, bundledCodingAgentSkill{
			name:  filepath.Base(clean),
			root:  clean,
			files: packFS,
		})
	}
	return skills
}

// mergeCodingAgentSkill appends new pack skills and replaces same-named built-ins in place.
func mergeCodingAgentSkill(
	skills []bundledCodingAgentSkill, candidate bundledCodingAgentSkill,
) []bundledCodingAgentSkill {
	for index, existing := range skills {
		if existing.name == candidate.name {
			skills[index] = candidate
			return skills
		}
	}
	return append(skills, candidate)
}

// authoringSkill contains focused guidance for coding agents that modify
// Harnest projects. It is installed outside an agent's runtime skills/.
//
//go:embed authoring_skill/harnest-authoring authoring_skill/harnest-authentication authoring_skill/harnest-studio authoring_skill/harnest-studio-ui
var authoringSkill embed.FS

type codingAgentTarget struct {
	name              string
	relativeSkillsDir string
}

var codingAgentTargets = map[string]codingAgentTarget{
	"agents":  {name: "agents", relativeSkillsDir: ".agents/skills"},
	"claude":  {name: "claude", relativeSkillsDir: ".claude/skills"},
	"codex":   {name: "codex", relativeSkillsDir: ".agents/skills"},
	"copilot": {name: "copilot", relativeSkillsDir: ".github/skills"},
	"cursor":  {name: "cursor", relativeSkillsDir: ".cursor/skills"},
}

// newSkillsCommand exposes embedded coding guidance outside runtime agent skills.
func (a *application) newSkillsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "skills",
		Short: "Show or install Harnest guidance for coding agents",
		Long: `Show or install the bundled Harnest coding-agent skills.

These skills cover agent authoring, authentication, Studio configuration, and UI packs.
They are separate from the runtime skills/ directory compiled into an agent.`,
	}
	command.AddCommand(a.newSkillsShowCommand(), a.newSkillsInstallCommand(), newSkillsLearningCommand())
	return command
}

// skillLearningOptions carries shared CLI flags for `harnest skills learning` subcommands.
type skillLearningOptions struct {
	project   string
	agentName string
	users     []string
	url       string
}

// newSkillsLearningCommand registers `harnest skills learning` (list, approve, reject, rollback, retire).
func newSkillsLearningCommand() *cobra.Command {
	opts := &skillLearningOptions{}
	cmd := &cobra.Command{
		Use:   "learning",
		Short: "Inspect and review learned skill candidates",
	}
	flags := cmd.PersistentFlags()
	flags.StringVar(&opts.project, "project", ".", "agent project whose database holds the learned skills")
	flags.StringVar(&opts.agentName, "agent", "", "agent whose learned skills to review; needed only when the database holds several")
	flags.StringArrayVar(&opts.users, "user", nil, "only the skills of this user; an empty name means the skills that everyone shares")
	flags.StringVar(&opts.url, "url", "", "optional base URL of a running Harnest server")
	cmd.AddCommand(
		newSkillLearningListCmd(opts),
		newSkillLearningActionCmd(opts, "approve", "Release a draft to the agent by clearing its withheld flag"),
		newSkillLearningActionCmd(opts, "reject", "Reject a draft learned skill candidate"),
		newSkillLearningActionCmd(opts, "rollback", "Roll back to a superseded learned skill version"),
		newSkillLearningActionCmd(opts, "retire", "Retire an active learned skill version"),
	)
	return cmd
}

// newSkillLearningListCmd creates the `skills learning list` subcommand.
func newSkillLearningListCmd(opts *skillLearningOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List learned skill candidates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Query HTTP endpoint when --url is supplied, otherwise open the project's database.
			if strings.TrimSpace(opts.url) != "" {
				return proxyLearningHTTP(cmd, http.MethodGet, opts.url, "/_harnest/skills/learning"+opts.query())
			}
			catalogs, done, err := openProjectSkillReviews(cmd.Context(), opts)
			if err != nil {
				return err
			}
			defer done()
			items, err := listLearnedSkills(cmd.Context(), catalogs)
			if err != nil {
				return err
			}
			return writeJSONOutput(cmd.OutOrStdout(), items)
		},
	}
}

// newSkillLearningActionCmd builds approve, reject, rollback, or retire subcommands sharing one dispatch helper.
func newSkillLearningActionCmd(opts *skillLearningOptions, action, shortDesc string) *cobra.Command {
	return &cobra.Command{
		Use:   action + " <version>",
		Short: shortDesc,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			version := strings.TrimSpace(args[0])
			// Proxy mutation to the running server when --url is provided.
			if strings.TrimSpace(opts.url) != "" {
				return proxyLearningHTTP(cmd, http.MethodPost, opts.url, "/_harnest/skills/learning/"+version+"/"+action+opts.query())
			}
			catalogs, done, err := openProjectSkillReviews(cmd.Context(), opts)
			if err != nil {
				return err
			}
			defer done()
			cand, err := applySkillLearningAction(cmd.Context(), catalogs, action, version)
			if err != nil {
				return err
			}
			return writeJSONOutput(cmd.OutOrStdout(), cand)
		},
	}
}

// query passes the chosen users on to a running server.
func (o *skillLearningOptions) query() string {
	if len(o.users) == 0 {
		return ""
	}
	return "?" + url.Values{"user": o.users}.Encode()
}

// listLearnedSkills returns the skills of every catalog. Each one names its user, unless everyone shares it.
func listLearnedSkills(ctx context.Context, catalogs []*skills.SkillReview) ([]skills.SkillCandidate, error) {
	items := []skills.SkillCandidate{}
	for _, review := range catalogs {
		found, err := review.List(ctx)
		if err != nil {
			return nil, err
		}
		items = append(items, found...)
	}
	return items, nil
}

// openProjectSkillReviews opens the learned skills in the database that the project configures.
func openProjectSkillReviews(ctx context.Context, opts *skillLearningOptions) ([]*skills.SkillReview, func(), error) {
	bundle, err := engine.LoadBundle(opts.project)
	if err != nil {
		return nil, nil, fmt.Errorf("open the project (use --project or --url): %w", err)
	}
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	var storage agentir.StorageRuntimeSpec
	mergeStorageSettingsIntoIR(&storage, bundle.Config.Spec.Storage)
	// Skills that live in a running server's memory cannot be reached from here.
	if spec, _ := skills.StoreFor(storage); spec == nil || spec.Kind == "memory" {
		return nil, nil, errors.New("config.yaml names no database for learned skills; set spec.storage.skills, or use --url for a running server")
	}
	persistence, err := skills.OpenLearningPersistence(ctx, storage, bundle.ProjectDir)
	if err != nil {
		return nil, nil, err
	}
	agent, err := reviewedAgent(ctx, persistence, opts.agentName)
	store := skills.NewLearningStore(skills.LearningOptions{AgentName: agent, Persistence: persistence})
	var catalogs []*skills.SkillReview
	if err == nil {
		catalogs, err = store.Catalogs(ctx, opts.users...)
	}
	if err != nil {
		_ = store.Release()
		return nil, nil, err
	}
	return catalogs, func() { _ = store.Release() }, nil
}

// reviewedAgent picks the agent whose skills to review, which is only unclear when a database holds several.
func reviewedAgent(ctx context.Context, persistence skills.LearningPersistence, chosen string) (string, error) {
	if chosen != "" {
		return chosen, nil
	}
	owners, err := persistence.Owners(ctx)
	if err != nil || len(owners) == 0 {
		return "", err
	}
	// One agent has an owner for each of its users.
	var agents []string
	for _, owner := range owners {
		if !slices.Contains(agents, owner.Agent) {
			agents = append(agents, owner.Agent)
		}
	}
	if len(agents) > 1 {
		return "", fmt.Errorf("the database holds the skills of %s; choose one with --agent", strings.Join(agents, ", "))
	}
	return agents[0], nil
}

// applySkillLearningAction executes one lifecycle transition on the catalog that holds version.
func applySkillLearningAction(ctx context.Context, catalogs []*skills.SkillReview, action, version string) (skills.SkillCandidate, error) {
	rev, err := skills.FindVersion(ctx, catalogs, version)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	if rev == nil {
		return skills.SkillCandidate{}, fmt.Errorf("unknown skill version %q", version)
	}
	switch action {
	case "approve":
		return rev.Approve(ctx, version)
	case "reject":
		return rev.Reject(ctx, version)
	case "rollback":
		return rev.Rollback(ctx, version)
	case "retire":
		return rev.Retire(ctx, version)
	default:
		return skills.SkillCandidate{}, fmt.Errorf("unsupported learning action %q", action)
	}
}

// proxyLearningHTTP forwards a learning review command to a running Harnest server endpoint.
func proxyLearningHTTP(cmd *cobra.Command, method, baseURL, endpoint string) error {
	target := strings.TrimRight(strings.TrimSpace(baseURL), "/") + endpoint
	req, err := http.NewRequestWithContext(cmd.Context(), method, target, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("learning api %s %s failed (%d): %s", method, target, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", strings.TrimSpace(string(body)))
	return err
}

// writeJSONOutput encodes v as indented JSON onto out.
func writeJSONOutput(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// newSkillsShowCommand prints one explicitly selected embedded or pack skill entrypoint.
func (a *application) newSkillsShowCommand() *cobra.Command {
	var packs []string
	cmd := &cobra.Command{
		Use:   "show [skill]",
		Short: "Print a bundled Harnest coding-agent skill",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			name := authoringSkillName
			if len(args) == 1 {
				name = args[0]
			}
			skill, err := bundledSkill(a.effectiveCodingAgentSkills(packs...), name)
			if err != nil {
				return err
			}
			contents, err := fs.ReadFile(skill.files, skill.root+"/SKILL.md")
			if err != nil {
				return fmt.Errorf("read embedded %s skill: %w", skill.name, err)
			}
			_, err = command.OutOrStdout().Write(contents)
			return err
		},
	}
	cmd.Flags().StringSliceVar(&packs, "governance", nil, "governance folder that contributes coding-agent skills (repeatable)")
	return cmd
}

// newSkillsInstallCommand installs the complete cooperating skill set together.
func (a *application) newSkillsInstallCommand() *cobra.Command {
	var targetName string
	var projectDirectory string
	var force bool
	var packs []string
	command := &cobra.Command{
		Use:   "install",
		Short: "Install Harnest skills for a coding agent",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			project, err := filepath.Abs(projectDirectory)
			if err != nil {
				return fmt.Errorf("resolve project directory: %w", err)
			}
			info, err := os.Stat(project)
			if err != nil {
				return fmt.Errorf("inspect project directory: %w", err)
			}
			if !info.IsDir() {
				return fmt.Errorf("project path %s is not a directory", project)
			}

			target, err := a.resolveCodingAgentTarget(targetName, project)
			if err != nil {
				return err
			}
			destinations := skillDestinations(a.effectiveCodingAgentSkills(packs...), project, target)
			for _, destination := range destinations {
				if err := validateSkillDestination(destination.path, force); err != nil {
					return err
				}
			}
			for _, destination := range destinations {
				if err := installBundledSkill(destination.skill, destination.path, force); err != nil {
					return err
				}
			}
			fmt.Fprintf(
				command.OutOrStdout(),
				"Installed Harnest coding-agent skills for %s at %s\n",
				target.name,
				filepath.Dir(destinations[0].path),
			)
			return nil
		},
	}
	command.Flags().StringVar(
		&targetName,
		"target",
		"auto",
		"coding agent target: auto, agents, claude, codex, copilot, or cursor",
	)
	command.Flags().StringVar(
		&projectDirectory,
		"project",
		".",
		"project root where the coding-agent skills should be installed",
	)
	command.Flags().BoolVar(
		&force,
		"force",
		false,
		"replace existing installed Harnest coding-agent skills",
	)
	command.Flags().StringSliceVar(&packs, "governance", nil, "governance folder that contributes coding-agent skills (repeatable)")
	return command
}

type skillDestination struct {
	skill bundledCodingAgentSkill
	path  string
}

// skillDestinations maps every bundled skill into one coding-agent convention.
func skillDestinations(
	skills []bundledCodingAgentSkill, project string, target codingAgentTarget,
) []skillDestination {
	directory := filepath.Join(project, filepath.FromSlash(target.relativeSkillsDir))
	destinations := make([]skillDestination, 0, len(skills))
	for _, skill := range skills {
		destinations = append(destinations, skillDestination{
			skill: skill,
			path:  filepath.Join(directory, skill.name),
		})
	}
	return destinations
}

// bundledSkill resolves only declared skill names from the active skill catalog.
func bundledSkill(skills []bundledCodingAgentSkill, name string) (bundledCodingAgentSkill, error) {
	names := make([]string, 0, len(skills))
	// Selection is explicit so `show` cannot read arbitrary embedded files.
	for _, skill := range skills {
		names = append(names, skill.name)
		if name == skill.name {
			return skill, nil
		}
	}
	return bundledCodingAgentSkill{}, fmt.Errorf(
		"unknown Harnest skill %q; choose %s",
		name,
		strings.Join(names, ", "),
	)
}

func (a *application) resolveCodingAgentTarget(requested, project string) (codingAgentTarget, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested != "" && requested != "auto" {
		target, exists := codingAgentTargets[requested]
		if !exists {
			return codingAgentTarget{}, fmt.Errorf(
				"unknown coding agent target %q; choose agents, claude, codex, copilot, or cursor",
				requested,
			)
		}
		return target, nil
	}
	if target, found := a.detectActiveCodingAgent(); found {
		return target, nil
	}
	if target, found := detectProjectCodingAgent(project); found {
		return target, nil
	}
	// Agent Skills is an open project-local convention and the safest fallback
	// when no invoking coding agent identifies itself.
	return codingAgentTargets["agents"], nil
}

func (a *application) detectActiveCodingAgent() (codingAgentTarget, bool) {
	for _, detection := range []struct {
		environment []string
		target      string
	}{
		{environment: []string{"CLAUDECODE", "CLAUDE_CODE", "CLAUDE_CODE_ENTRYPOINT"}, target: "claude"},
		{environment: []string{"CURSOR_AGENT", "CURSOR_SANDBOX"}, target: "cursor"},
		{environment: []string{"GITHUB_COPILOT_CHAT"}, target: "copilot"},
		{environment: []string{"CODEX_SHELL"}, target: "codex"},
	} {
		for _, key := range detection.environment {
			if strings.TrimSpace(a.system.getenv(key)) != "" {
				return codingAgentTargets[detection.target], true
			}
		}
	}
	if strings.Contains(strings.ToLower(a.system.getenv("TERM_PROGRAM")), "cursor") {
		return codingAgentTargets["cursor"], true
	}
	// CODEX_HOME can remain set outside a running Codex session, so treat it as
	// a weaker hint than active-agent markers above.
	if strings.TrimSpace(a.system.getenv("CODEX_HOME")) != "" {
		return codingAgentTargets["codex"], true
	}
	return codingAgentTarget{}, false
}

func detectProjectCodingAgent(project string) (codingAgentTarget, bool) {
	for _, candidate := range []string{".agents", ".claude", ".cursor"} {
		info, err := os.Stat(filepath.Join(project, candidate))
		if err == nil && info.IsDir() {
			switch candidate {
			case ".claude":
				return codingAgentTargets["claude"], true
			case ".cursor":
				return codingAgentTargets["cursor"], true
			default:
				return codingAgentTargets["agents"], true
			}
		}
	}
	return codingAgentTarget{}, false
}

// installBundledSkill replaces one skill through a same-directory staging path.
func installBundledSkill(
	skill bundledCodingAgentSkill, destination string, force bool,
) error {
	// Validate again at the mutation boundary in case a destination changed
	// after the command performed its all-skills preflight.
	if err := validateSkillDestination(destination, force); err != nil {
		return err
	}

	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create coding-agent skills directory: %w", err)
	}
	stagingRoot, err := os.MkdirTemp(parent, ".harnest-skill-install-")
	if err != nil {
		return fmt.Errorf("create coding-agent skill staging directory: %w", err)
	}
	defer os.RemoveAll(stagingRoot)
	staged := filepath.Join(stagingRoot, skill.name)
	if err := copyEmbeddedSkill(skill, staged); err != nil {
		return err
	}

	backup := filepath.Join(stagingRoot, "previous")
	hadPrevious := false
	if _, err := os.Lstat(destination); err == nil {
		hadPrevious = true
		if err := os.Rename(destination, backup); err != nil {
			return fmt.Errorf(
				"stage existing %s skill for replacement: %w", skill.name, err,
			)
		}
	}
	if err := os.Rename(staged, destination); err != nil {
		if hadPrevious {
			_ = os.Rename(backup, destination)
		}
		return fmt.Errorf("install %s skill: %w", skill.name, err)
	}
	return nil
}

func validateSkillDestination(destination string, force bool) error {
	info, err := os.Lstat(destination)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect coding-agent skill destination: %w", err)
	}
	if !force {
		return fmt.Errorf(
			"coding-agent skill already exists at %s; pass --force to replace it",
			destination,
		)
	}
	if !info.IsDir() {
		return fmt.Errorf("coding-agent skill destination %s is not a directory", destination)
	}
	return nil
}

// copyEmbeddedSkill materializes one declared embedded tree into staging.
func copyEmbeddedSkill(skill bundledCodingAgentSkill, destination string) error {
	sourceFS := skill.files
	if sourceFS == nil {
		sourceFS = authoringSkill
	}
	return fs.WalkDir(sourceFS, skill.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(skill.root, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(relative))
		if entry.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("create embedded skill directory %s: %w", target, err)
			}
			return nil
		}
		contents, err := fs.ReadFile(sourceFS, path)
		if err != nil {
			return fmt.Errorf("read embedded skill file %s: %w", path, err)
		}
		if err := os.WriteFile(target, contents, 0o644); err != nil {
			return fmt.Errorf("write embedded skill file %s: %w", target, err)
		}
		return nil
	})
}
