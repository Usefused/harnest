package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

var markdownReferencePattern = regexp.MustCompile(`\]\(([^)#]+\.md)(?:#[^)]*)?\)`)

func TestSkillsShowPrintsEmbeddedAuthoringSkill(t *testing.T) {
	stdout, _, err := executeForTest(t, defaultSystem(), "skills", "show")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "name: harnest-authoring") {
		t.Fatalf("unexpected authoring skill output:\n%s", stdout)
	}
}

// TestSkillsShowPrintsNamedSkills covers the public selection path for every shipped guide.
func TestSkillsShowPrintsNamedSkills(t *testing.T) {
	for _, name := range []string{authenticationSkillName, studioSkillName, studioUISkillName} {
		t.Run(name, func(t *testing.T) {
			stdout, _, err := executeForTest(t, defaultSystem(), "skills", "show", name)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout, "name: "+name) {
				t.Fatalf("unexpected skill output:\n%s", stdout)
			}
		})
	}
}

// TestSkillsShowUnknownListsStudioSkills keeps discovery errors useful as the bundle grows.
func TestSkillsShowUnknownListsStudioSkills(t *testing.T) {
	_, _, err := executeForTest(t, defaultSystem(), "skills", "show", "missing")
	if err == nil {
		t.Fatal("unknown skill was accepted")
	}
	for _, name := range []string{authoringSkillName, authenticationSkillName, studioSkillName, studioUISkillName} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("unknown-skill error omits %s: %v", name, err)
		}
	}
}

func TestEmbeddedAuthoringSkillMarkdownLinksResolve(t *testing.T) {
	t.Helper()
	for _, skill := range bundledCodingAgentSkills {
		assertEmbeddedSkillMarkdownLinksResolve(t, skill)
	}
}

func assertEmbeddedSkillMarkdownLinksResolve(
	t *testing.T, skill bundledCodingAgentSkill,
) {
	t.Helper()
	err := fs.WalkDir(authoringSkill, skill.root, func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || path.Ext(file) != ".md" {
			return walkErr
		}
		contents, err := authoringSkill.ReadFile(file)
		if err != nil {
			return err
		}
		for _, match := range markdownReferencePattern.FindAllStringSubmatch(string(contents), -1) {
			target := path.Join(path.Dir(file), match[1])
			if _, err := fs.Stat(authoringSkill, target); err != nil {
				t.Errorf("%s links to missing skill reference %s", file, target)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("inspect embedded authoring skill: %v", err)
	}
}

func TestSkillsInstallUsesExplicitCodingAgentTarget(t *testing.T) {
	project := t.TempDir()
	stdout, _, err := executeForTest(
		t,
		defaultSystem(),
		"skills", "install", "--project", project, "--target", "claude",
	)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(project, ".claude", "skills", authoringSkillName)
	assertEmbeddedSkillInstalled(t, destination)
	if !strings.Contains(stdout, filepath.Dir(destination)) ||
		!strings.Contains(stdout, "for claude") {
		t.Fatalf("install output does not identify target and destination:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(project, "skills", authoringSkillName)); !os.IsNotExist(err) {
		t.Fatalf("authoring skill was installed into runtime skills/: %v", err)
	}
}

func TestSkillsInstallDetectsInvokingCodingAgent(t *testing.T) {
	project := t.TempDir()
	sys := defaultSystem()
	sys.getenv = func(key string) string {
		if key == "CODEX_SHELL" {
			return "1"
		}
		return ""
	}
	_, _, err := executeForTest(t, sys, "skills", "install", "--project", project)
	if err != nil {
		t.Fatal(err)
	}
	assertEmbeddedSkillInstalled(
		t,
		filepath.Join(project, ".agents", "skills", authoringSkillName),
	)
}

func TestSkillsInstallPrefersActiveAgentOverInstalledCodex(t *testing.T) {
	project := t.TempDir()
	sys := defaultSystem()
	sys.getenv = func(key string) string {
		switch key {
		case "CLAUDE_CODE":
			return "1"
		case "CODEX_SHELL", "CODEX_HOME":
			return "/home/test/.codex"
		default:
			return ""
		}
	}
	_, _, err := executeForTest(t, sys, "skills", "install", "--project", project)
	if err != nil {
		t.Fatal(err)
	}
	assertEmbeddedSkillInstalled(
		t,
		filepath.Join(project, ".claude", "skills", authoringSkillName),
	)
}

func TestSkillsInstallDetectsClaudeAndCursorEnvironments(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		environment string
		directory   string
	}{
		{name: "claude", environment: "CLAUDECODE", directory: ".claude"},
		{name: "cursor", environment: "CURSOR_AGENT", directory: ".cursor"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			project := t.TempDir()
			sys := defaultSystem()
			sys.getenv = func(key string) string {
				if key == testCase.environment {
					return "1"
				}
				return ""
			}
			_, _, err := executeForTest(t, sys, "skills", "install", "--project", project)
			if err != nil {
				t.Fatal(err)
			}
			assertEmbeddedSkillInstalled(
				t,
				filepath.Join(project, testCase.directory, "skills", authoringSkillName),
			)
		})
	}
}

func TestSkillsInstallFallsBackToAgentSkillsConvention(t *testing.T) {
	project := t.TempDir()
	sys := defaultSystem()
	sys.getenv = func(string) string { return "" }
	_, _, err := executeForTest(t, sys, "skills", "install", "--project", project)
	if err != nil {
		t.Fatal(err)
	}
	assertEmbeddedSkillInstalled(
		t,
		filepath.Join(project, ".agents", "skills", authoringSkillName),
	)
}

func TestSkillsInstallRefusesOverwriteWithoutForce(t *testing.T) {
	project := t.TempDir()
	arguments := []string{"skills", "install", "--project", project, "--target", "cursor"}
	if _, _, err := executeForTest(t, defaultSystem(), arguments...); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(project, ".cursor", "skills", authoringSkillName)
	marker := filepath.Join(destination, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), arguments...); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("got error %v, want existing-install refusal", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("refused install changed existing contents: %v", err)
	}
	arguments = append(arguments, "--force")
	if _, _, err := executeForTest(t, defaultSystem(), arguments...); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("forced install retained stale content: %v", err)
	}
	assertEmbeddedSkillInstalled(t, destination)
}

func TestSkillsInstallRejectsUnknownTarget(t *testing.T) {
	_, _, err := executeForTest(
		t,
		defaultSystem(),
		"skills", "install", "--project", t.TempDir(), "--target", "unknown",
	)
	if err == nil || !strings.Contains(err.Error(), "unknown coding agent target") {
		t.Fatalf("got error %v, want target validation", err)
	}
}

func assertEmbeddedSkillInstalled(t *testing.T, destination string) {
	t.Helper()
	parent := filepath.Dir(destination)
	for _, skill := range bundledCodingAgentSkills {
		assertOneEmbeddedSkillInstalled(t, skill, filepath.Join(parent, skill.name))
	}
}

func assertOneEmbeddedSkillInstalled(
	t *testing.T, skill bundledCodingAgentSkill, destination string,
) {
	t.Helper()
	err := fs.WalkDir(authoringSkill, skill.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relative := strings.TrimPrefix(path, skill.root+"/")
		want, err := authoringSkill.ReadFile(path)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(relative)))
		if err != nil {
			return err
		}
		if string(got) != string(want) {
			t.Fatalf("installed %s does not match the embedded file", relative)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("inspect installed authoring skill: %v", err)
	}
}

// TestSkillsLearningCLIReviewLifecycle verifies `harnest skills learning` list, approve, reject, rollback, and retire.
func TestSkillsLearningCLIReviewLifecycle(t *testing.T) {
	project := initProjectForTest(t, "demo")
	persist, err := skills.NewSQLiteLearningPersistence(context.Background(), filepath.Join(project, store.DefaultSkillsSQLitePath))
	if err != nil {
		t.Fatalf("open the project's database: %v", err)
	}
	defer persist.Close()
	seedLearningCandidatesForCLI(t, skills.NewLearningStore(skills.LearningOptions{AgentName: "demo", Persistence: persist}).Review())

	// The database holds one agent, so its name is not needed.
	baseArgs := []string{"--project", project}
	stdout, _, err := executeForTest(t, defaultSystem(), append([]string{"skills", "learning", "list"}, baseArgs...)...)
	if err != nil || !strings.Contains(stdout, "v1") || !strings.Contains(stdout, "v2") || strings.Count(stdout, `"withheld": true`) != 3 {
		t.Fatalf("unexpected list output: err=%v out=%s", err, stdout)
	}
	assertCLILearningTransition(t, baseArgs, "approve", "v1", skills.CandidateActive)
	assertCLILearningTransition(t, baseArgs, "approve", "v2", skills.CandidateActive)
	assertCLILearningTransition(t, baseArgs, "rollback", "v1", skills.CandidateActive)
	assertCLILearningTransition(t, baseArgs, "retire", "v1", skills.CandidateRetired)
	assertCLILearningTransition(t, baseArgs, "reject", "v3", skills.CandidateRejected)

	// Skills in a server's memory are out of reach, and saying "nothing to review" would be wrong.
	config := filepath.Join(project, "config.yaml")
	writeE2EFile(t, config, strings.Replace(string(mustReadTestFile(t, config)), "    skills:\n      kind: sqlite\n", "", 1), 0o644)
	if _, _, err := executeForTest(t, defaultSystem(), "skills", "learning", "list", "--project", project); err == nil || !strings.Contains(err.Error(), "spec.storage.skills") {
		t.Fatalf("expected advice about the missing database, got %v", err)
	}
}

// TestSkillsLearningCLIChoosesUsers covers a version that two users have, and skills of one user alone.
func TestSkillsLearningCLIChoosesUsers(t *testing.T) {
	project := initProjectForTest(t, "demo")
	persist, err := skills.NewSQLiteLearningPersistence(context.Background(), filepath.Join(project, store.DefaultSkillsSQLitePath))
	if err != nil {
		t.Fatal(err)
	}
	defer persist.Close()
	store := skills.NewLearningStore(skills.LearningOptions{AgentName: "demo", Scope: agentir.ScopeUser, Persistence: persist})
	seedLearningCandidatesForCLI(t, store.Review())
	seedLearningCandidatesForCLI(t, store.ReviewFor("ana"))
	for _, tc := range []struct {
		flags       []string
		all, forAna int
	}{{nil, 6, 3}, {[]string{"--user", "ana"}, 3, 3}, {[]string{"--user", ""}, 3, 0}, {[]string{"--user", "ben"}, 0, 0}} {
		out, _, err := executeForTest(t, defaultSystem(), append([]string{"skills", "learning", "list", "--project", project}, tc.flags...)...)
		if err != nil || strings.Count(out, `"version"`) != tc.all || strings.Count(out, `"user_id": "ana"`) != tc.forAna {
			t.Errorf("%v: %v\n%s", tc.flags, err, out)
		}
	}
	if _, _, err := executeForTest(t, defaultSystem(), "skills", "learning", "approve", "v1", "--project", project); err == nil || !strings.Contains(err.Error(), "choose one user") {
		t.Errorf("approving for an unnamed user must be refused, got %v", err)
	}
	assertCLILearningTransition(t, []string{"--project", project, "--user", "ana"}, "approve", "v1", skills.CandidateActive)
	if item, _, err := store.Review().Get(context.Background(), "v1"); err != nil || item.Status != skills.CandidateDraft {
		t.Errorf("the shared skill was released too: %+v %v", item, err)
	}
}

// seedLearningCandidatesForCLI inserts v1, v2, and v3 draft candidates into rev.
func seedLearningCandidatesForCLI(t *testing.T, rev *skills.SkillReview) {
	t.Helper()
	ctx := context.Background()
	for _, cand := range []skills.SkillCandidate{
		{Name: "triage", Version: "v1", Tools: []string{"search"}, Evidence: []string{"e1"}, Instructions: "Search."},
		{Name: "triage", Version: "v2", Tools: []string{"search"}, Evidence: []string{"e2"}, Instructions: "Search."},
		{Name: "draft3", Version: "v3", Tools: []string{"search"}, Evidence: []string{"e3"}, Instructions: "Search."},
	} {
		if _, err := rev.ProposeDraft(ctx, cand); err != nil {
			t.Fatalf("ProposeDraft %s: %v", cand.Version, err)
		}
	}
}

// assertCLILearningTransition runs one `skills learning <action> <version>` CLI command and verifies its resulting JSON status.
func assertCLILearningTransition(t *testing.T, baseArgs []string, action, version, wantStatus string) {
	t.Helper()
	args := append([]string{"skills", "learning", action, version}, baseArgs...)
	stdout, _, err := executeForTest(t, defaultSystem(), args...)
	if err != nil {
		t.Fatalf("skills learning %s %s failed: %v", action, version, err)
	}
	var got skills.SkillCandidate
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("decode %s output: %v (out=%s)", action, err, stdout)
	}
	if got.Status != wantStatus {
		t.Fatalf("skills learning %s %s status=%q want=%q", action, version, got.Status, wantStatus)
	}
}
