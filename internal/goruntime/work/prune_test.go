// Verifies that pruning touches only finished internal jobs.
package work

import (
	"context"
	"fmt"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestPruneResultsKeepsOtherTasks checks the number kept and that a project's own results stay.
func TestPruneResultsKeepsOtherTasks(t *testing.T) {
	sched := NewScheduler(Config{Handler: func(context.Context, contract.DeferTaskEffect) (any, error) { return nil, nil }})
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		for _, task := range []string{"internal.job", "report"} {
			if _, err := sched.Enqueue(context.Background(), contract.DeferTaskEffect{Task: task, Input: map[string]any{"n": fmt.Sprint(i)}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := sched.Close(); err != nil {
		t.Fatal(err)
	}
	sched.PruneResults("internal.", 2)
	counts := map[string]int{}
	for _, result := range sched.ListTasks(context.Background()) {
		counts[result.Task]++
	}
	if counts["internal.job"] != 2 || counts["report"] != 6 {
		t.Fatalf("kept %v", counts)
	}
}
