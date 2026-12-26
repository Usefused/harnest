// Follows learned skills of one user and of everyone through the real harnest binary, its database and HTTP.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// keepOnlySkills deletes the generated files of the other features, so that nothing else calls a background model.
func (p e2eProject) keepOnlySkills(t *testing.T) {
	t.Helper()
	for _, name := range lifecycleDefaults {
		if name == "models" || name == agentir.FeatureSkillsImprovement {
			continue
		}
		if err := os.Remove(filepath.Join(p.dir, "lifecycle", name+lifecycleExtension(p.language))); err != nil {
			t.Fatal(err)
		}
	}
}

// setScope edits the generated file the way a user would.
func (p e2eProject) setScope(t *testing.T, from, to string) {
	t.Helper()
	if p.language == "go" {
		names := map[string]string{agentir.ScopeAgent: "harnest.ScopeAgent,", agentir.ScopeUser: "harnest.ScopeUser,"}
		p.replaceInLifecycle(t, "skills_improvement", "Scope: "+names[from], "Scope: "+names[to])
		return
	}
	line := map[string]string{"python": `scope=%q,`, "ts": `scope: %q,`}[p.language]
	p.replaceInLifecycle(t, "skills_improvement", fmt.Sprintf(line, from), fmt.Sprintf(line, to))
}

// runSkillScopeE2E teaches the agent one user's skill, shares skills with everyone instead, and goes back.
func runSkillScopeE2E(t *testing.T, harnest, language string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, language, nil)
	project.keepOnlySkills(t)
	project.replaceInLifecycle(t, "skills_improvement", "(5)", "(2)")
	project.setScope(t, agentir.ScopeAgent, agentir.ScopeUser)

	// Bob's single run must not complete ada's pair.
	server := project.serve(t, models.environment(true))
	adas := learnE2E(t, models, project, server, []string{"bob", "ada", "ada"}, "ada")
	server.stop(t)
	if out := project.run(t, "skills", "learning", "approve", adas); !strings.Contains(out, `"active"`) || !strings.Contains(out, `"user_id": "ada"`) {
		t.Fatalf("approve: %s", out)
	}
	server = project.serve(t, models.environment(true))
	assertSkillVisible(t, models, server, adas, map[string]bool{"ada": true, "bob": false, "eve": false})
	assertSkillOffered(t, models, server, map[string]bool{"ada": true, "bob": false, "eve": false})
	// Bob finishes his own pair. Clearing his flag in the database takes effect on his next turn, and only for him.
	bobs := learnE2E(t, models, project, server, []string{"bob"}, "bob")
	assertSkillVisible(t, models, server, bobs, map[string]bool{"ada": false, "bob": false})
	project.release(t, "bob")
	assertSkillVisible(t, models, server, bobs, map[string]bool{"bob": true, "eve": false})
	server.stop(t)

	// With shared skills, what single users taught the agent stays unused, also for them.
	project.setScope(t, agentir.ScopeUser, agentir.ScopeAgent)
	server = project.serve(t, models.environment(true))
	assertSkillVisible(t, models, server, adas, map[string]bool{"ada": false, "bob": false})
	assertSkillOffered(t, models, server, map[string]bool{"ada": false, "bob": false})
	shared := learnE2E(t, models, project, server, []string{"ada", "bob"}, "")
	project.release(t, "")
	assertSkillVisible(t, models, server, shared, map[string]bool{"ada": true, "bob": true, "eve": true})
	assertSkillOffered(t, models, server, map[string]bool{"ada": true, "bob": true, "eve": true})
	server.stop(t)

	// Going back brings each user's own skill back.
	project.setScope(t, agentir.ScopeAgent, agentir.ScopeUser)
	server = project.serve(t, models.environment(true))
	server.ask(t, "bob", "guess", e2eLoad+"refund-an-order "+adas)
	if request := models.lastRequest("main"); strings.Contains(request, "1. lookup_order") {
		t.Errorf("bob loaded ada's version:\n%s", request)
	}
	assertSkillVisible(t, models, server, adas, map[string]bool{"ada": true})
	server.stop(t)
	models.assertOwnKeys(t)
}

// learnE2E lets each user ask for one refund, waits for the only new draft, and checks whose it is.
func learnE2E(t *testing.T, models *e2eModels, project e2eProject, server *e2eServer, users []string, owner string) string {
	t.Helper()
	for i, user := range users {
		server.ask(t, user, fmt.Sprintf("learn-%s-%s-%d", owner, user, i), e2eTask)
	}
	var drafts []skills.SkillCandidate
	waitForE2E(t, "a draft", func() bool {
		drafts = slices.DeleteFunc(project.learned(t), func(item skills.SkillCandidate) bool { return !item.Withheld })
		return len(drafts) > 0
	}, server.output.String)
	if len(drafts) != 1 || drafts[0].UserID != owner {
		t.Fatalf("expected one draft for %q: %+v", owner, drafts)
	}
	return drafts[0].Version
}

// learned lists the project's skills through the CLI.
func (p e2eProject) learned(t *testing.T) []skills.SkillCandidate {
	t.Helper()
	var items []skills.SkillCandidate
	if out := p.run(t, "skills", "learning", "list"); json.Unmarshal([]byte(out), &items) != nil {
		t.Fatalf("unexpected list:\n%s", out)
	}
	return items
}

// release clears the flag of an owner's skill in the project's database, without Harnest.
func (p e2eProject) release(t *testing.T, owner string) {
	t.Helper()
	db, err := store.OpenSQLiteDB(filepath.Join(p.dir, store.DefaultSkillsSQLitePath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE harnest_learned_skills SET withheld = FALSE WHERE user_id = ?", owner); err != nil {
		t.Fatal(err)
	}
}

// assertSkillVisible checks, in the requests that the agent's model received, who is offered a skill, and who can load
// this version of it.
func assertSkillVisible(t *testing.T, models *e2eModels, server *e2eServer, version string, want map[string]bool) {
	t.Helper()
	for user, visible := range want {
		before := len(models.requests("main"))
		server.ask(t, user, "version-"+user+version, e2eLoad+"refund-an-order "+version)
		if loaded := countContaining(models.requests("main")[before:], "1. lookup_order"); (loaded == 1) != visible {
			t.Errorf("%s loaded version %s: %d requests hold it, want visible %v", user, version, loaded, visible)
		}
	}
}

// assertSkillOffered checks who is told about the skill, in any version, before asking for it.
func assertSkillOffered(t *testing.T, models *e2eModels, server *e2eServer, want map[string]bool) {
	t.Helper()
	for user, offered := range want {
		server.ask(t, user, "offered-"+user, "hello")
		if got := strings.Contains(models.lastRequest("main"), "refund-an-order: Use for refunds."); got != offered {
			t.Errorf("%s is offered the skill: %v, want %v", user, got, offered)
		}
	}
}
