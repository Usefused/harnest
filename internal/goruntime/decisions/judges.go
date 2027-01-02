// File judges.go implements reusable Judge, BoundJudge, DecisionJudge, and UTC daily call budget reservation.
package decisions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ErrDailyBudgetExceeded is returned when a judge exhausts its UTC daily call budget.
var ErrDailyBudgetExceeded = errors.New("judge UTC daily call budget exceeded")

// DailyBudget tracks and reserves judge invocations per UTC calendar day (YYYY-MM-DD).
type DailyBudget struct {
	limit int
	now   func() time.Time
	mu    sync.Mutex
	day   string
	used  int
}

// NewDailyBudget creates a UTC daily call budget allowing up to limit calls per day.
func NewDailyBudget(limit int) *DailyBudget {
	return &DailyBudget{
		limit: limit,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// Reserve atomically consumes one call slot for the current UTC day, resetting automatically on day rollover.
func (b *DailyBudget) Reserve() error {
	if b == nil || b.limit <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	today := b.now().UTC().Format("2006-01-02")
	// Reset usage counter whenever the UTC calendar date advances.
	if b.day != today {
		b.day = today
		b.used = 0
	}
	if b.used >= b.limit {
		return fmt.Errorf("%w (%d/%d on %s)", ErrDailyBudgetExceeded, b.used, b.limit, today)
	}
	b.used++
	return nil
}

// Remaining returns the number of unused call slots remaining for the current UTC day.
func (b *DailyBudget) Remaining() int {
	if b == nil || b.limit <= 0 {
		return -1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	today := b.now().UTC().Format("2006-01-02")
	if b.day != today {
		return b.limit
	}
	return b.limit - b.used
}

// JudgeVerdict captures a normalized evaluation result produced by a Judge.
type JudgeVerdict struct {
	Name      string                  `json:"name"`
	Passed    bool                    `json:"passed"`
	Score     *float64                `json:"score,omitempty"`
	Choice    string                  `json:"choice,omitempty"`
	Rationale string                  `json:"rationale,omitempty"`
	Raw       contract.DecisionResult `json:"raw"`
}

// Judge evaluates arbitrary inputs using a reusable rubric definition and optional UTC daily call budget.
type Judge interface {
	Name() string
	Evaluate(ctx context.Context, input any) (JudgeVerdict, error)
}

// JudgeFunc adapts a function into a Judge with an optional UTC DailyBudget.
type JudgeFunc struct {
	name   string
	fn     func(ctx context.Context, input any) (JudgeVerdict, error)
	budget *DailyBudget
}

// NewFunctionJudge wraps a Go function as a reusable Judge.
func NewFunctionJudge(name string, budget *DailyBudget, fn func(ctx context.Context, input any) (JudgeVerdict, error)) *JudgeFunc {
	return &JudgeFunc{name: name, budget: budget, fn: fn}
}

// Name returns the judge identifier.
func (j *JudgeFunc) Name() string { return j.name }

// Evaluate reserves a daily budget slot (when configured) and invokes the underlying function.
func (j *JudgeFunc) Evaluate(ctx context.Context, input any) (JudgeVerdict, error) {
	if j == nil || j.fn == nil {
		return JudgeVerdict{}, judgeConfigError("", "judge function is nil")
	}
	if err := j.budget.Reserve(); err != nil {
		return JudgeVerdict{}, wrapJudgeError(j.name, err)
	}
	verdict, err := j.fn(ctx, input)
	if verdict.Name == "" {
		verdict.Name = j.name
	}
	return verdict, wrapJudgeError(j.name, classifyDecisionError(ctx, j.name, err))
}

// BoundJudge binds a Judge to fixed input transformation and timeout policy.
type BoundJudge struct {
	judge   Judge
	timeout time.Duration
	prepare func(input any) any
}

// BindJudge wraps judge with a per-call timeout and optional input transform.
func BindJudge(judge Judge, timeout time.Duration, prepare func(input any) any) *BoundJudge {
	return &BoundJudge{judge: judge, timeout: timeout, prepare: prepare}
}

// Name returns the wrapped judge's identifier.
func (b *BoundJudge) Name() string {
	if b == nil || b.judge == nil {
		return ""
	}
	return b.judge.Name()
}

// Evaluate applies input preparation and timeout before delegating to the wrapped Judge.
func (b *BoundJudge) Evaluate(ctx context.Context, input any) (JudgeVerdict, error) {
	if b == nil || b.judge == nil {
		return JudgeVerdict{}, judgeConfigError("", "bound judge is nil")
	}
	callCtx, cancel := withOptionalDeadline(ctx, b.timeout)
	defer cancel()
	payload := input
	if b.prepare != nil {
		payload = b.prepare(input)
	}
	verdict, err := b.judge.Evaluate(callCtx, payload)
	if err != nil {
		name := b.Name()
		return verdict, wrapJudgeError(name, classifyDecisionError(callCtx, name, err))
	}
	return verdict, nil
}

// DecisionJudge implements Judge on top of a contract.DecisionProvider and DailyBudget.
type DecisionJudge struct {
	name      string
	provider  contract.DecisionProvider
	request   contract.DecisionRequest
	threshold *float64
	budget    *DailyBudget
}

// NewDecisionJudge creates a DecisionJudge evaluating req against provider within budget.
func NewDecisionJudge(name string, provider contract.DecisionProvider, req contract.DecisionRequest, threshold *float64, budget *DailyBudget) *DecisionJudge {
	req.Name = name
	return &DecisionJudge{
		name:      name,
		provider:  provider,
		request:   req,
		threshold: threshold,
		budget:    budget,
	}
}

// Name returns the decision judge identifier.
func (d *DecisionJudge) Name() string { return d.name }

// Evaluate reserves a UTC daily call budget slot, invokes the provider, and normalizes the verdict.
func (d *DecisionJudge) Evaluate(ctx context.Context, input any) (JudgeVerdict, error) {
	if d == nil || d.provider == nil {
		return JudgeVerdict{}, judgeConfigError("", "decision judge provider is nil")
	}
	if err := d.budget.Reserve(); err != nil {
		return JudgeVerdict{}, wrapJudgeError(d.name, err)
	}
	req := d.request
	req.Input = input
	res, err := d.provider.Decide(ctx, req)
	if err != nil {
		return JudgeVerdict{}, judgeDecisionCallError(ctx, d.name, err)
	}
	return buildDecisionVerdict(d.name, res, d.threshold), nil
}

// buildDecisionVerdict maps a DecisionResult into a pass/fail JudgeVerdict.
func buildDecisionVerdict(name string, res contract.DecisionResult, threshold *float64) JudgeVerdict {
	v := JudgeVerdict{
		Name:      name,
		Score:     res.Score,
		Choice:    res.Choice,
		Rationale: res.Rationale,
		Raw:       res,
	}
	switch {
	case res.Predicate != nil:
		v.Passed = *res.Predicate
	case res.Score != nil && threshold != nil:
		v.Passed = *res.Score >= *threshold
	case res.Score != nil:
		v.Passed = *res.Score >= 0.5
	case res.Choice != "":
		v.Passed = res.Choice != "fail" && res.Choice != "reject" && res.Choice != "deny"
	}
	return v
}
