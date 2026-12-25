// Checks that a user's learned skills stay with that user, whatever way a run asks for them.
package skills

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
)

// scopedStore opens the skills of agent "a" with a scope.
func scopedStore(db LearningPersistence, scope string) *LearningStore {
	return NewLearningStore(LearningOptions{AgentName: "a", Approval: agentir.ApprovalPerson, Scope: scope, Persistence: db})
}

// publish stores and releases a skill in one catalog.
func publish(t *testing.T, review *SkillReview, name, version, instructions string) {
	t.Helper()
	ctx := context.Background()
	if _, err := review.ProposeDraft(ctx, SkillCandidate{Name: name, Version: version, Tools: []string{"find"}, Instructions: instructions}); err != nil {
		t.Fatal(err)
	}
	if _, err := review.Approve(ctx, version); err != nil {
		t.Fatal(err)
	}
}

// asUser returns the context of a user's run.
func asUser(user string) context.Context {
	return contract.WithRunUser(context.Background(), user)
}

// TestUserSkillsStayPrivate tries every loader method as the owner and as other callers, through one shared loader.
func TestUserSkillsStayPrivate(t *testing.T) {
	store := scopedStore(nil, agentir.ScopeUser)
	publish(t, store.ReviewFor("ana"), "refund", "ana-1", "Ana's way.")
	loader, err := NewLoader(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	store.ActivateOnLoader(loader)
	for user, own := range map[string]bool{"ana": true, "": false, "ben": false, "Ana": false, security.AnonymousUserID: false, "anonymous": false} {
		ctx := asUser(user)
		for _, names := range [][]string{nil, {"*"}, {"refund"}} {
			if got := strings.Contains(fmt.Sprint(loader.AgentSummaries(ctx, names)), "refund"); got != own {
				t.Errorf("%q is offered the skill with filter %v: %v, want %v", user, names, got, own)
			}
		}
		_, byName := loader.Load(ctx, "refund")
		_, document := loader.LoadSkill(ctx, "refund", "")
		_, byVersion := loader.LoadSkill(ctx, "refund", "ana-1")
		for way, err := range map[string]error{"name": byName, "document": document, "version": byVersion} {
			if (err == nil) != own {
				t.Errorf("%q loads the skill by %s: %v, want %v", user, way, err == nil, own)
			}
		}
	}
}

// TestOwnSkillWinsAndScopeCanChange covers a name in both catalogs, and switching to one shared catalog and back.
func TestOwnSkillWinsAndScopeCanChange(t *testing.T) {
	db := NewMemoryLearningPersistence()
	users := scopedStore(db, agentir.ScopeUser)
	publish(t, users.Review(), "refund", "shared-1", "The shared way.")
	publish(t, users.ReviewFor("ana"), "refund", "ana-1", "Ana's way.")
	publish(t, users.ReviewFor("ana"), "exchange", "ana-2", "Ana's way.")
	for _, tc := range []struct{ scope, user, content, listed string }{
		{agentir.ScopeUser, "ana", "Ana's way.", "ana-1 ana-2"},
		{agentir.ScopeUser, "ben", "The shared way.", "shared-1"},
		// What single users taught the agent stays unused once everyone shares one catalog.
		{agentir.ScopeAgent, "ana", "The shared way.", "shared-1"},
		{agentir.ScopeAgent, "ben", "The shared way.", "shared-1"},
		{agentir.ScopeUser, "ana", "Ana's way.", "ana-1 ana-2"},
	} {
		source := scopedStore(db, tc.scope).ActivateOnLoader(nil)
		doc, err := source.LoadSkill(asUser(tc.user), "refund", "")
		page, listErr := source.ListSkills(asUser(tc.user), "", "", 0)
		var listed []string
		for _, item := range page.Items {
			listed = append(listed, item.Version)
		}
		if err != nil || listErr != nil || doc.Content != tc.content || strings.Join(listed, " ") != tc.listed {
			t.Errorf("%s %s: loaded %q, listed %v, %v %v", tc.scope, tc.user, doc.Content, listed, err, listErr)
		}
	}
}

// TestReviewForNeedsAPerson learns nothing from callers who cannot be told apart.
func TestReviewForNeedsAPerson(t *testing.T) {
	for _, user := range []string{"", " ", security.AnonymousUserID, "bearer-user"} {
		if scopedStore(nil, agentir.ScopeUser).ReviewFor(user) != nil {
			t.Errorf("%q got a catalog", user)
		}
		if scopedStore(nil, "").ReviewFor(user) == nil {
			t.Errorf("the shared catalog must learn from %q", user)
		}
	}
}

// TestFindVersion covers choosing between owners that have the same version.
func TestFindVersion(t *testing.T) {
	ctx := context.Background()
	store := scopedStore(nil, agentir.ScopeUser)
	propose(t, store.Review(), "v1")
	propose(t, store.ReviewFor("ana"), "v1")
	propose(t, store.ReviewFor("ben"), "v2")
	for _, tc := range []struct {
		version string
		users   []string
		want    string
	}{
		{"v1", nil, "choose one user"}, {"v1", []string{"ana"}, "ana"}, {"v1", []string{""}, "everyone"},
		{"v2", nil, "ben"}, {"v2", []string{"ana"}, "none"},
	} {
		catalogs, err := store.Catalogs(ctx, tc.users...)
		if err != nil {
			t.Fatal(err)
		}
		found, err := FindVersion(ctx, catalogs, tc.version)
		got := "none"
		switch {
		case err != nil:
			got = err.Error()
		case found != nil && found.Owner().User == "":
			got = "everyone"
		case found != nil:
			got = found.Owner().User
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s of %v: got %s, want %s", tc.version, tc.users, got, tc.want)
		}
	}
}
