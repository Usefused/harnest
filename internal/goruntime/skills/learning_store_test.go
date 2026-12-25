// Checks every database that can hold learned skills against the same expectations.
package skills

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestSQLiteHoldsLearnedSkills runs the shared expectations on SQLite.
func TestSQLiteHoldsLearnedSkills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skills.db")
	checkLearningDatabase(t, func() LearningPersistence {
		db, err := NewSQLiteLearningPersistence(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}, sqlFlag(t))
}

// setFlag changes a skill's withheld flag the way a person would, without Harnest.
type setFlag func(db LearningPersistence, owner LearningOwner, id string, withheld bool)

// sqlFlag writes the column directly.
func sqlFlag(t *testing.T) setFlag {
	return func(db LearningPersistence, owner LearningOwner, id string, withheld bool) {
		t.Helper()
		ctx := context.Background()
		err := db.(*SQLLearningPersistence).db.transaction(ctx, func(tx skillTx) error {
			count, err := tx.exec(ctx, "UPDATE harnest_learned_skills SET withheld = ? WHERE agent = ? AND user_id = ? AND id = ?", withheld, owner.Agent, owner.User, id)
			if err == nil && count != 1 {
				return fmt.Errorf("%d rows for %s", count, id)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// offered lists the skills that an agent can see.
func offered(t *testing.T, review *SkillReview) []string {
	t.Helper()
	page, err := review.ActiveSource().ListSkills(context.Background(), "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, item := range page.Items {
		names = append(names, item.Name+"@"+item.Version)
	}
	return names
}

// checkLearningDatabase opens the same database twice, as a server and a command would.
func checkLearningDatabase(t *testing.T, open func() LearningPersistence, set setFlag) {
	ctx := context.Background()
	db := open()
	// New names let the test run again on a server that keeps its data.
	run := fmt.Sprint(time.Now().UnixNano())
	shop, busy := "shop-"+run, "busy-"+run
	everyone := LearningOwner{Agent: shop}
	server := NewLearningStore(LearningOptions{AgentName: shop, Approval: agentir.ApprovalPerson, Persistence: db}).Review()
	other := NewLearningStore(LearningOptions{AgentName: "other-" + run, Persistence: open()}).Review()
	propose(t, server, "v1")
	propose(t, server, "v2")
	expect := func(when string, want ...string) {
		t.Helper()
		if got := offered(t, server); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: the agent sees %v, want %v", when, got, want)
		}
	}
	expect("after drafting")
	set(db, everyone, "v1", false)
	expect("after clearing the flag", "refund@v1")
	// Later work must keep what the person decided.
	if _, err := server.AddRun(ctx, "refunds", [][]string{{"find"}}, WorkflowRun{RunID: "r1", SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	expect("after another write", "refund@v1")
	set(db, everyone, "v1", true)
	expect("after setting the flag again")
	if _, err := NewLearningStore(LearningOptions{AgentName: shop, Persistence: open()}).Review().Approve(ctx, "v2"); err != nil {
		t.Fatal(err)
	}
	expect("after approving from another process", "refund@v2")
	set(db, everyone, "v1", false)
	expect("after releasing the other version", "refund@v1")
	if items, err := other.List(ctx); err != nil || len(items) != 0 {
		t.Fatalf("another agent sees %v %v", items, err)
	}
	if owners, err := db.Owners(ctx); err != nil || !slices.Contains(owners, everyone) {
		t.Fatalf("owners: %v %v", owners, err)
	}
	checkUserCatalogs(t, open, set, run)
	checkConcurrentRuns(t, open, busy)
}

// checkUserCatalogs keeps the same version for owners whose names could be confused, and releases it to one of them.
func checkUserCatalogs(t *testing.T, open func() LearningPersistence, set setFlag, run string) {
	t.Helper()
	ctx, db := context.Background(), open()
	owners := []LearningOwner{
		{Agent: "x-" + run}, {Agent: "x-" + run, User: "ana"}, {Agent: "x-" + run, User: "Ana"}, {Agent: "x-" + run, User: "ana%3A*"},
		{Agent: "x-" + run, User: "b:ana"}, {Agent: "x-" + run + ":b", User: "ana"}, {Agent: "x-" + run + ":ana"},
	}
	review := func(owner LearningOwner) *SkillReview {
		store := NewLearningStore(LearningOptions{AgentName: owner.Agent, Scope: agentir.ScopeUser, Persistence: open()})
		if owner.User == "" {
			return store.Review()
		}
		return store.ReviewFor(owner.User)
	}
	for _, owner := range owners {
		propose(t, review(owner), "v1")
	}
	for released, owner := range owners {
		set(db, owner, "v1", false)
		seeing := slices.DeleteFunc(slices.Clone(owners), func(other LearningOwner) bool { return len(offered(t, review(other))) == 0 })
		if !slices.Equal(seeing, owners[:released+1]) {
			t.Fatalf("after releasing %+v, these see a skill: %+v", owner, seeing)
		}
	}
	stored, err := db.Owners(ctx)
	if missing := slices.DeleteFunc(slices.Clone(owners), func(owner LearningOwner) bool { return slices.Contains(stored, owner) }); err != nil || len(missing) != 0 {
		t.Fatalf("not listed: %+v %v", missing, err)
	}
	catalogs, err := NewLearningStore(LearningOptions{AgentName: "x-" + run, Persistence: db}).Catalogs(ctx)
	if err != nil || len(catalogs) != 5 {
		t.Fatalf("a reviewer must see every user of the agent and no other agent: %d %v", len(catalogs), err)
	}
}

// checkConcurrentRuns lets two processes count runs at once. Neither may lose the other's.
func checkConcurrentRuns(t *testing.T, open func() LearningPersistence, agent string) {
	t.Helper()
	ctx := context.Background()
	var work sync.WaitGroup
	for process := range 2 {
		review := NewLearningStore(LearningOptions{AgentName: agent, Persistence: open()}).Review()
		work.Add(1)
		go func() {
			defer work.Done()
			for run := range 5 {
				if _, err := review.AddRun(ctx, "refunds", [][]string{{"find"}}, WorkflowRun{RunID: fmt.Sprintf("%d-%d", process, run)}); err != nil {
					t.Errorf("process %d: %v", process, err)
				}
			}
		}()
	}
	work.Wait()
	groups, err := NewLearningStore(LearningOptions{AgentName: agent, Persistence: open()}).Review().Groups(ctx)
	if err != nil || len(groups) != 1 || groups[0].Count != 10 {
		t.Fatalf("counted runs: %+v %v", groups, err)
	}
}

// TestMemoryFollowsTheSameRules keeps projects without a database consistent with the others.
func TestMemoryFollowsTheSameRules(t *testing.T) {
	memory := NewMemoryLearningPersistence()
	checkLearningDatabase(t, func() LearningPersistence { return memory }, func(_ LearningPersistence, owner LearningOwner, id string, withheld bool) {
		memory.mu.Lock()
		defer memory.mu.Unlock()
		memory.records[owner].Withheld[id] = withheld
	})
}

// TestReleasedSkillsFollowTheProjectsRules keeps a cleared flag from skipping a required evaluation or a lost tool.
func TestReleasedSkillsFollowTheProjectsRules(t *testing.T) {
	memory := NewMemoryLearningPersistence()
	for name, opts := range map[string]LearningOptions{
		"needs an evaluation": {AgentName: "a", Approval: agentir.ApprovalEvaluated},
		"names a lost tool":   {AgentName: "b", Approval: agentir.ApprovalPerson, Permitted: func(string) bool { return false }},
	} {
		opts.Persistence = memory
		review := NewLearningStore(opts).Review()
		propose(t, review, "v1")
		memory.records[LearningOwner{Agent: opts.AgentName}].Withheld["v1"] = false
		if got := offered(t, review); len(got) != 0 {
			t.Errorf("%s: the agent sees %v", name, got)
		}
	}
}

// TestOpenLearningPersistence covers which database a project's settings choose.
func TestOpenLearningPersistence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	t.Chdir(dir)
	sessions := &agentir.StorageBackendSpec{Kind: "sqlite"}
	for path, storage := range map[string]agentir.StorageRuntimeSpec{
		"project/.harnest/skills.db": {Skills: sessions},
		// Without a setting of their own, skills share the database of the sessions.
		".harnest/sessions.db": {Sessions: sessions},
	} {
		db, err := OpenLearningPersistence(ctx, storage, filepath.Join(dir, "project"))
		if err != nil {
			t.Fatal(err)
		}
		_ = db.(*SQLLearningPersistence).Close()
		if found, _ := filepath.Glob(filepath.Join(dir, path)); len(found) != 1 {
			t.Errorf("nothing was stored in %s", path)
		}
	}
	if db, err := OpenLearningPersistence(ctx, agentir.StorageRuntimeSpec{}, dir); err != nil || db.(*MemoryLearningPersistence) == nil {
		t.Errorf("no storage: %v", err)
	}
	if _, err := OpenLearningPersistence(ctx, agentir.StorageRuntimeSpec{Sessions: &agentir.StorageBackendSpec{Kind: "s3"}}, dir); err == nil {
		t.Error("an unknown database must stop the start instead of losing skills")
	}
}
