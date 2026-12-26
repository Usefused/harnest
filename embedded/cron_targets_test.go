// Package embedded tests native task and function scheduling through the real Go Unit bridge.
package embedded

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/work"
)

type reportInput struct {
	Topic string `json:"topic"`
}

// TestCronFunctionTargets runs a named task, a task object and a closure with no cron declarations.
func TestCronFunctionTargets(t *testing.T) {
	ctx := context.Background()
	reg := harnest.NewRegistry()
	calls := make(chan string, 14)
	// Record the actual typed task payload rather than relying on a scheduling acknowledgement.
	task := harnest.NewTask(func(_ *harnest.Ctx, in reportInput) (any, error) {
		calls <- in.Topic
		return "private task result", nil
	})
	// Register only the task, without an alias in cron/.
	if err := reg.BindFolderUnit("main", "task", "report", "Prepare a report.", task); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(3 * time.Minute)
	tool := cronTargetTool(task, calls, fmt.Sprintf("%d * * * *", due.Minute()))
	model := harnest.NewModel(harnest.ModelConfig{ID: "default", Provider: "openai", Model: "unused", AllowEmptyAPIKey: true})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "main", Instruction: "Prepare reports.", Model: model, Tools: []*harnest.ToolDef{tool}})
	rt, err := Start(ctx, agent, Options{Registry: reg, Name: "main"})
	// Start an actual in-process Go app, with no network model requests.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	// Seed the session since this test calls the registered tool directly.
	if err := rt.wired.Store.PutSession(ctx, &contract.SessionRecord{ID: "one", UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	exec := rt.wired.Tools["schedule"]
	// Ensure we're invoking the same tool proxy available to the model.
	if exec == nil {
		t.Fatalf("missing schedule tool: %v", rt.wired.Tools)
	}
	result, err := exec.Execute(ctx, contract.ToolCallRequest{Name: "schedule", SessionID: "one", InvocationID: "interactive", CallID: "call", Principal: contract.Principal{UserID: "alice"}, Input: map[string]any{}})
	// A scheduling failure must not be mistaken for a successful bridge response.
	if err != nil || result.IsErr {
		t.Fatalf("create: %+v %v", result, err)
	}
	assertCronDispatch(t, rt.wired.Work.(*work.Scheduler), due, calls)
}

// assertCronDispatch drives a scheduler tick and checks task IDs, task references and local callback signatures.
func assertCronDispatch(t *testing.T, scheduler *work.Scheduler, due time.Time, calls chan string) {
	t.Helper()
	ctx := context.Background()
	// Advance a single UTC boundary and drain the worker pool deterministically.
	if jobs := scheduler.TriggerDueCrons(ctx, due); len(jobs) != 7 {
		t.Fatalf("scheduled: %v", jobs)
	}
	// Join all job workers before inspecting captured arguments.
	if err := scheduler.Close(); err != nil {
		t.Fatal(err)
	}
	close(calls)
	var got []string
	for item := range calls {
		got = append(got, item)
	}
	sort.Strings(got)
	// Assert the live function used its capture and its fresh context exactly once.
	if strings.Join(got, ",") != "bound,bound,bound,captured:one:inline,declared,named,reference,typed,zero" {
		t.Fatalf("worker calls: %v", got)
	}
}

// runBoundTask verifies manual and scheduled execution of the very same native task handle.
func runBoundTask(ctx *harnest.Ctx, task *harnest.TaskDef, schedule string, calls chan<- string) error {
	handle, err := ctx.TaskCreate(ctx, harnest.TaskRequest{Name: "send", Target: task, Arguments: map[string]any{"topic": "bound"}})
	// Creation must return an opaque handle without calling the deployed handler.
	if err != nil || handle.ID == "" {
		return fmt.Errorf("create handle: %v", err)
	}
	for _, name := range []string{"morning", "evening"} {
		// Two independent one-shot schedules may point at the same task.
		if _, err := ctx.CronCreate(ctx, harnest.CronRequest{Name: name, Target: handle, Schedule: schedule, MaxRuns: 1}); err != nil {
			return err
		}
	}
	// Binding the task or either cron must not trigger a single invocation.
	if len(calls) != 0 {
		return fmt.Errorf("executed while binding")
	}
	output, err := handle.Run(ctx)
	// Explicit execution returns the private result and leaves both run budgets untouched.
	if err != nil || output != "private task result" {
		return fmt.Errorf("handle result %v: %v", output, err)
	}
	_, err = task.Run(ctx, reportInput{Topic: "declared"})
	return err
}

// cronTargetTool uses the public API exactly as a builder would in native Go.
func cronTargetTool(task *harnest.TaskDef, calls chan<- string, schedule string) *harnest.ToolDef {
	return harnest.Tool("schedule", "Schedule reports.", func(ctx *harnest.Ctx, _ struct{}) (any, error) {
		captured := "captured"
		// Retain a local value and use a fresh context when the callback fires.
		inline := func(tick *harnest.Ctx, args map[string]any) error {
			if !strings.HasPrefix(tick.InvocationID(), "cron_task_") {
				return fmt.Errorf("reused interactive invocation")
			}
			calls <- fmt.Sprintf("%s:%s:%s", captured, tick.SessionID(), args["topic"])
			return nil
		}
		// A typed local task can be scheduled directly without joining a registry.
		typed := harnest.NewTask(func(_ *harnest.Ctx, in reportInput) (any, error) {
			calls <- in.Topic
			return nil, nil
		})
		// Also exercise a bare closure that needs no context or arguments.
		zero := func() { calls <- "zero" }
		for name, target := range map[string]any{"named": "report", "reference": task, "inline": inline, "typed": typed, "zero": zero} {
			_, err := ctx.CronCreate(ctx, harnest.CronRequest{Name: name, Target: target, Schedule: schedule, Arguments: map[string]any{"topic": name}, MaxRuns: 1})
			// Stop on a real host rejection so a missing path cannot go unnoticed.
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		return "created", runBoundTask(ctx, task, schedule, calls)
	})
}
