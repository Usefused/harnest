// File parity_gaps_test.go verifies the Python-parity eval additions:
// EvaluationDecision, SQL-backed deferred leases, and the omit-all redaction mode.
package evals

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGapEvaluationDecisionValidation verifies EvaluationDecision constructors and invariants.
func TestGapEvaluationDecisionValidation(t *testing.T) {
	skip := DecisionSkip("excluded")
	if skip.Mode != PolicyModeSkip || skip.Reason != "excluded" {
		t.Fatalf("DecisionSkip = %+v", skip)
	}
	if err := skip.Validate(); err != nil {
		t.Fatalf("skip should validate: %v", err)
	}

	rule := DecisionEvaluate([]string{"accuracy"}, "always")
	if rule.Mode != PolicyModeRule || len(rule.Metrics) != 1 {
		t.Fatalf("DecisionEvaluate = %+v", rule)
	}
	if err := rule.Validate(); err != nil {
		t.Fatalf("rule should validate: %v", err)
	}

	checkDeferredDecision(t)

	sample, err := NewEvaluationDecision(PolicyModeSample, []string{"m"}, "sampled", 0.25, nil, false)
	if err != nil || sample.Rate != 0.25 {
		t.Fatalf("sample decision = (%+v, %v)", sample, err)
	}

	checkInvalidDecisions(t)
}

// checkInvalidDecisions checks combinations that make no sense.
func checkInvalidDecisions(t *testing.T) {
	t.Helper()
	// Invalid combinations are rejected.
	bad := []EvaluationDecision{
		{Mode: "bogus", Metrics: []string{"m"}, Reason: "r"},
		{Mode: PolicyModeRule, Metrics: []string{"m"}},                                    // empty reason
		{Mode: PolicyModeRule, Metrics: []string{"m"}, Reason: "r", Rate: 0.5},            // rate on non-sample
		{Mode: PolicyModeSkip, Metrics: []string{"m"}, Reason: "r"},                       // skip with metrics
		{Mode: PolicyModeRule, Reason: "r"},                                               // rule without metrics
		{Mode: PolicyModeRule, Metrics: []string{"m", "m"}, Reason: "r"},                  // duplicate metrics
		{Mode: PolicyModeRule, Metrics: []string{"m"}, Reason: "r", RetainEvidence: true}, // assignment on rule
		{Mode: PolicyModeDefer, Metrics: []string{"a", "b"}, Reason: "r", Versions: []string{"1", " "}},
		{Mode: PolicyModeDefer, Metrics: []string{"a", "b"}, Reason: "r", Versions: []string{"1"}},
		{Mode: PolicyModeSample, Metrics: []string{"m"}, Reason: "r", Rate: 2},
	}
	for i, d := range bad {
		if err := d.Validate(); err == nil {
			t.Fatalf("case %d: expected validation error for %+v", i, d)
		}
	}
}

// checkDeferredDecision checks versions and evidence of a deferred decision.
func checkDeferredDecision(t *testing.T) {
	t.Helper()
	defered := DecisionDefer([]string{"accuracy", "cost"}, map[string]string{"accuracy": "2"}, "later", true)
	if defered.Mode != PolicyModeDefer || !defered.RetainEvidence {
		t.Fatalf("DecisionDefer = %+v", defered)
	}
	if len(defered.Versions) != 2 || defered.Versions[0] != "2" || defered.Versions[1] != "1" {
		t.Fatalf("versions = %+v, want [2 1]", defered.Versions)
	}
	if err := defered.Validate(); err != nil {
		t.Fatalf("defer should validate: %v", err)
	}
}

// TestGapSQLDeferredQueueLeaseLifecycle verifies claim/renew/retry/complete with lease fencing.
func TestGapSQLDeferredQueueLeaseLifecycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "deferred.db")
	q, err := NewSQLDeferredQueue(path)
	if err != nil {
		t.Fatalf("NewSQLDeferredQueue: %v", err)
	}
	defer q.Close()

	base := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	q.now = func() time.Time { return base }

	assign, err := q.Enqueue(ctx, "policy-a", "v2", OnlineEvent{EventID: "ev-1", Agent: "a", ResponseID: "r1", Outcome: "done", OccurredAt: base})
	if err != nil || assign.ID != "ev-1" {
		t.Fatalf("Enqueue = (%+v, %v)", assign, err)
	}

	checkFirstClaim(t, ctx, q)

	// Second claim while the lease is active returns nothing.
	if again, err := q.Claim(ctx, "worker-2", time.Minute, 10); err != nil || len(again) != 0 {
		t.Fatalf("concurrent Claim = (%+v, %v), want none", again, err)
	}

	checkLeaseHolder(t, ctx, q)

	checkRetryAndComplete(t, ctx, q)
}

// checkFirstClaim claims the only assignment.
func checkFirstClaim(t *testing.T, ctx context.Context, q *SQLDeferredQueue) {
	t.Helper()
	leases, err := q.Claim(ctx, "worker-1", time.Minute, 10)
	if err != nil || len(leases) != 1 {
		t.Fatalf("Claim = (%+v, %v)", leases, err)
	}
	if leases[0].Assignment.Attempts != 1 || leases[0].WorkerID != "worker-1" || leases[0].Assignment.PolicyVersion != "v2" {
		t.Fatalf("lease = %+v", leases[0])
	}
}

// checkRetryAndComplete gives the work back, claims it again and completes it.
func checkRetryAndComplete(t *testing.T, ctx context.Context, q *SQLDeferredQueue) {
	t.Helper()
	// Retry returns the assignment to pending; the next claim increments attempts.
	if err := q.Retry(ctx, "ev-1", "worker-1", "transient"); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	leases, err := q.Claim(ctx, "worker-2", time.Minute, 10)
	if err != nil || len(leases) != 1 || leases[0].Assignment.Attempts != 2 {
		t.Fatalf("re-claim after retry = (%+v, %v)", leases, err)
	}

	// Completing records redacted scores and removes the assignment from future claims.
	if err := q.Complete(ctx, "ev-1", "worker-2", map[string]any{"accuracy": 1, "api_key": "sk-secret-12345678"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if again, err := q.Claim(ctx, "worker-3", time.Minute, 10); err != nil || len(again) != 0 {
		t.Fatalf("claim after complete = (%+v, %v), want none", again, err)
	}
}

// checkLeaseHolder checks that only the holder can work with a lease.
func checkLeaseHolder(t *testing.T, ctx context.Context, q *SQLDeferredQueue) {
	t.Helper()
	// Only the lease holder may renew/retry/complete.
	if _, err := q.Renew(ctx, "ev-1", "worker-2", time.Minute); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("foreign Renew err = %v, want ErrLeaseNotFound", err)
	}
	if err := q.Complete(ctx, "ev-1", "worker-2", map[string]any{"a": 1}); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("foreign Complete err = %v, want ErrLeaseNotFound", err)
	}

	// Renew keeps ownership valid.
	if _, err := q.Renew(ctx, "ev-1", "worker-1", time.Minute); err != nil {
		t.Fatalf("Renew: %v", err)
	}
}

// TestGapSQLDeferredQueueLeaseExpiry verifies expired leases are reclaimed by later workers.
func TestGapSQLDeferredQueueLeaseExpiry(t *testing.T) {
	ctx := context.Background()
	q, err := NewSQLDeferredQueue(filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatalf("NewSQLDeferredQueue: %v", err)
	}
	defer q.Close()

	base := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	now := base
	q.now = func() time.Time { return now }

	if _, err := q.Enqueue(ctx, "policy", "v1", OnlineEvent{EventID: "ev-exp", Agent: "a", ResponseID: "r1", OccurredAt: base}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if leases, err := q.Claim(ctx, "worker-1", time.Minute, 10); err != nil || len(leases) != 1 {
		t.Fatalf("Claim: (%+v, %v)", leases, err)
	}
	// Before expiry, nobody else can claim it.
	if leases, _ := q.Claim(ctx, "worker-2", time.Minute, 10); len(leases) != 0 {
		t.Fatalf("expected no claim before expiry, got %+v", leases)
	}
	// Advance past the lease deadline: the original holder is fenced out and another worker can claim.
	now = base.Add(2 * time.Minute)
	if _, err := q.Renew(ctx, "ev-exp", "worker-1", time.Minute); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("stale Renew err = %v, want ErrLeaseNotFound", err)
	}
	leases, err := q.Claim(ctx, "worker-2", time.Minute, 10)
	if err != nil || len(leases) != 1 || leases[0].WorkerID != "worker-2" {
		t.Fatalf("reclaim after expiry = (%+v, %v)", leases, err)
	}
}

// TestGapSQLDeferredQueueValidation verifies construction and input guards.
func TestGapSQLDeferredQueueValidation(t *testing.T) {
	if _, err := NewSQLDeferredQueueWithDB(nil); err == nil {
		t.Fatalf("expected nil db rejection")
	}
	q, err := NewSQLDeferredQueue(filepath.Join(t.TempDir(), "validate.db"))
	if err != nil {
		t.Fatalf("NewSQLDeferredQueue: %v", err)
	}
	defer q.Close()
	ctx := context.Background()
	// Missing ID rows are not found.
	if _, err := q.Renew(ctx, "nope", "w", time.Minute); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("Renew missing err = %v", err)
	}
	if err := q.Retry(ctx, "nope", "w", ""); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("Retry missing err = %v", err)
	}
	if err := q.Complete(ctx, "nope", "w", nil); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("Complete missing err = %v", err)
	}
}

// TestGapRedactionModes verifies scrub-and-retain default and the Python-parity omit-all mode.
func TestGapRedactionModes(t *testing.T) {
	text := "Authorization: Bearer abc.def.ghi password=hunter2"
	scrubbed := RedactText(text)
	if scrubbed == text || !strings.Contains(scrubbed, redactedToken) {
		t.Fatalf("RedactText did not scrub: %q", scrubbed)
	}

	checkOmitAll(t)

	scrub := Redactor{}
	scrubOut := scrub.Map(map[string]any{"api_key": "sk-abcdefgh12345678", "note": "ok"})
	if scrubOut["api_key"] != redactedToken || scrubOut["note"] != "ok" {
		t.Fatalf("scrub map = %#v", scrubOut)
	}
}

// checkOmitAll removes every value and keeps the structure.
func checkOmitAll(t *testing.T) {
	t.Helper()
	omit := Redactor{Mode: RedactionOmitAll}
	if got := omit.Text("anything"); got != "" {
		t.Fatalf("omit-all Text = %q, want empty", got)
	}
	in := map[string]any{
		"prompt": "private text",
		"nested": map[string]any{"secret": "x"},
		"list":   []any{"a", 1.0},
	}
	out := omit.Map(in)
	if out["prompt"] != "" {
		t.Fatalf("omit-all prompt = %#v, want empty string", out["prompt"])
	}
	nested, ok := out["nested"].(map[string]any)
	if !ok || nested["secret"] != "" {
		t.Fatalf("omit-all nested = %#v", out["nested"])
	}
	list, ok := out["list"].([]any)
	if !ok || len(list) != 2 || list[0] != "" || list[1] != nil {
		t.Fatalf("omit-all list = %#v", out["list"])
	}
	// Input remains untouched.
	if in["prompt"] != "private text" {
		t.Fatalf("omit-all mutated input")
	}
}
