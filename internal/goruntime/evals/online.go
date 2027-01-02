// Package evals implements the online evaluation runtime: env controls, policy registry, wired Selector,
// deferred lease queue, LocalCaptureStore with daily JSONL rotation, and EvaluationExporter retry delivery.
package evals

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Capture size limits matching v0.5.1 production capture bounds.
const (
	MaxCaptureFields   = 32
	MaxCaptureBytes    = 128 << 10
	MaxCaptureKeyChars = 512
	MaxCaptureValBytes = 32 << 10
)

// Online policy execution modes.
const (
	PolicyModeEvaluate = "evaluate"
	PolicyModeDefer    = "defer"
	PolicyModeCapture  = "capture"
	PolicyModeSkip     = "skip"
)

// ErrTransientExport signals a retryable export failure in EvaluationExporter.
var ErrTransientExport = errors.New("transient evaluation export error")

// ErrLeaseNotFound signals an unknown or already-completed deferred evaluation lease.
var ErrLeaseNotFound = errors.New("evaluation lease not found")

// EnvConfig holds online evaluation and capture kill-switches loaded from process environment.
type EnvConfig struct {
	OnlineEnabled     bool
	CaptureEnabled    bool
	CaptureSampleRate float64
}

// LoadEnvConfig reads HARNEST_EVAL_ONLINE, HARNEST_EVAL_CAPTURE, and HARNEST_EVAL_CAPTURE_SAMPLE_RATE.
func LoadEnvConfig() EnvConfig {
	return EnvConfig{
		OnlineEnabled:     !isEnvDisabled(os.Getenv("HARNEST_EVAL_ONLINE")),
		CaptureEnabled:    !isEnvDisabled(os.Getenv("HARNEST_EVAL_CAPTURE")),
		CaptureSampleRate: parseSampleRate(os.Getenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE"), 1.0),
	}
}

// isEnvDisabled treats off, false, 0, and no (case-insensitive) as kill-switches.
func isEnvDisabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "false", "0", "no":
		return true
	default:
		return false
	}
}

// parseSampleRate parses a [0, 1] floating-point sample rate, falling back to fallback on empty/invalid values.
func parseSampleRate(raw string, fallback float64) float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return fallback
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ToolObservation records one tool call outcome observed during a completed turn.
type ToolObservation struct {
	ToolName string         `json:"tool_name"`
	CallID   string         `json:"call_id,omitempty"`
	Success  bool           `json:"success"`
	Duration time.Duration  `json:"duration,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	// Execution identity and outcome facts mirroring Python's ToolObservation.
	Outcome          string   `json:"outcome,omitempty"`
	Error            bool     `json:"error,omitempty"`
	Dispatched       bool     `json:"dispatched,omitempty"`
	StartedAt        int64    `json:"started_at,omitempty"`
	FrameworkID      string   `json:"framework_id,omitempty"`
	Client           string   `json:"client,omitempty"`
	CapabilityID     string   `json:"capability_id,omitempty"`
	BindingID        string   `json:"binding_id,omitempty"`
	ServerID         string   `json:"server_id,omitempty"`
	ToolID           string   `json:"tool_id,omitempty"`
	RegistryRevision string   `json:"registry_revision,omitempty"`
	Labels           []string `json:"labels,omitempty"`
}

// OnlineEvent describes a completed invocation offered to registered online evaluation policies.
type OnlineEvent struct {
	EventID      string            `json:"event_id"`
	Agent        string            `json:"agent"`
	ResponseID   string            `json:"response_id"`
	SessionID    string            `json:"session_id,omitempty"`
	UserID       string            `json:"user_id,omitempty"`
	Outcome      string            `json:"outcome"`
	Observations []ToolObservation `json:"observations,omitempty"`
	Metadata     map[string]any    `json:"metadata,omitempty"`
	OccurredAt   time.Time         `json:"occurred_at"`
}

// OnlinePolicy evaluates a completed turn and returns a policy mode (evaluate/defer/capture/skip) and optional scores.
type OnlinePolicy struct {
	Name          string
	PolicyVersion string
	Mode          string
	Selector      Selector
	MetadataKeys  []string
	Evaluate      func(ctx context.Context, ev OnlineEvent) (map[string]any, error)
}

// ToolCallPolicy evaluates individual tool observations produced during an invocation.
type ToolCallPolicy struct {
	Name          string
	PolicyVersion string
	ToolName      string
	Evaluate      func(ctx context.Context, obs ToolObservation) (map[string]any, error)
}

// OnlineCounters exposes atomic admission, skip, persistence, failure, and drop counters for HTTP headers.
type OnlineCounters struct {
	Offered   int64 `json:"offered"`
	Admitted  int64 `json:"admitted"`
	Skipped   int64 `json:"skipped"`
	Failed    int64 `json:"failed"`
	Persisted int64 `json:"persisted"`
	Dropped   int64 `json:"dropped"`
}

// PolicyDecision records the outcome of offering an OnlineEvent to one registered OnlinePolicy.
type PolicyDecision struct {
	PolicyName    string         `json:"policy_name"`
	PolicyVersion string         `json:"policy_version"`
	Mode          string         `json:"mode"`
	Scores        map[string]any `json:"scores,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// PolicyRegistry manages online and tool-call policies, wires Selector admission, honors EnvConfig, and tracks real counters.
type PolicyRegistry struct {
	mu           sync.RWMutex
	env          EnvConfig
	online       map[string]OnlinePolicy
	toolPolicies map[string]ToolCallPolicy
	offered      atomic.Int64
	admitted     atomic.Int64
	skipped      atomic.Int64
	failed       atomic.Int64
	persisted    atomic.Int64
	dropped      atomic.Int64
}

// NewPolicyRegistry initializes a PolicyRegistry configured with env (or LoadEnvConfig() if nil).
func NewPolicyRegistry(env *EnvConfig) *PolicyRegistry {
	cfg := LoadEnvConfig()
	if env != nil {
		cfg = *env
	}
	return &PolicyRegistry{
		env:          cfg,
		online:       make(map[string]OnlinePolicy),
		toolPolicies: make(map[string]ToolCallPolicy),
	}
}

// RegisterOnline adds or replaces a named OnlinePolicy.
func (r *PolicyRegistry) RegisterOnline(p OnlinePolicy) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("online policy name must be non-empty")
	}
	if p.Mode == "" {
		p.Mode = PolicyModeEvaluate
	}
	if p.PolicyVersion == "" {
		p.PolicyVersion = "v1"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.online[p.Name] = p
	return nil
}

// HasOnlinePolicies reports whether at least one turn-level OnlinePolicy is registered.
func (r *PolicyRegistry) HasOnlinePolicies() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.online) > 0
}

// RegisterToolCall adds or replaces a named ToolCallPolicy.
func (r *PolicyRegistry) RegisterToolCall(p ToolCallPolicy) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("tool call policy name must be non-empty")
	}
	if p.PolicyVersion == "" {
		p.PolicyVersion = "v1"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolPolicies[p.Name] = p
	return nil
}

// Counters returns a snapshot of the registry's real runtime counters.
func (r *PolicyRegistry) Counters() OnlineCounters {
	return OnlineCounters{
		Offered:   r.offered.Load(),
		Admitted:  r.admitted.Load(),
		Skipped:   r.skipped.Load(),
		Failed:    r.failed.Load(),
		Persisted: r.persisted.Load(),
		Dropped:   r.dropped.Load(),
	}
}

// RecordPersisted increments the persisted counter when a capture or decision is durably stored.
func (r *PolicyRegistry) RecordPersisted() {
	r.persisted.Add(1)
}

// Process offers ev to all registered policies, wiring Selector sampling, env kill-switches, and built-in scores.
func (r *PolicyRegistry) Process(ctx context.Context, ev OnlineEvent) ([]PolicyDecision, error) {
	r.offered.Add(1)
	if !r.env.OnlineEnabled {
		r.skipped.Add(1)
		return nil, nil
	}
	r.mu.RLock()
	policies := make([]OnlinePolicy, 0, len(r.online))
	for _, p := range r.online {
		policies = append(policies, p)
	}
	r.mu.RUnlock()

	var decisions []PolicyDecision
	var firstErr error
	for _, p := range policies {
		dec, admitted, err := r.evaluateOnePolicy(ctx, p, ev)
		if err != nil {
			r.failed.Add(1)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !admitted {
			r.skipped.Add(1)
			continue
		}
		r.admitted.Add(1)
		decisions = append(decisions, dec)
	}
	return decisions, firstErr
}

// evaluateOnePolicy applies kill-switch, Selector, metadata allowlisting, built-in metrics, and custom evaluator.
func (r *PolicyRegistry) evaluateOnePolicy(ctx context.Context, p OnlinePolicy, ev OnlineEvent) (PolicyDecision, bool, error) {
	if !r.shouldAdmitPolicy(p, ev) {
		return PolicyDecision{}, false, nil
	}
	scores := builtinOnlineScores(ev)
	if p.Mode == PolicyModeEvaluate && p.Evaluate != nil {
		extra, err := p.Evaluate(ctx, ev)
		if err != nil {
			return PolicyDecision{}, false, err
		}
		for k, v := range extra {
			scores[k] = v
		}
	}
	return PolicyDecision{
		PolicyName:    p.Name,
		PolicyVersion: p.PolicyVersion,
		Mode:          p.Mode,
		Scores:        RedactMap(scores),
		Metadata:      RedactMap(filterMetadataKeys(ev.Metadata, p.MetadataKeys)),
	}, true, nil
}

// shouldAdmitPolicy enforces skip/capture env kill-switches and Selector sampling.
func (r *PolicyRegistry) shouldAdmitPolicy(p OnlinePolicy, ev OnlineEvent) bool {
	if p.Mode == PolicyModeSkip {
		return false
	}
	if p.Mode == PolicyModeCapture && !r.env.CaptureEnabled {
		return false
	}
	sel := p.Selector
	if p.Mode == PolicyModeCapture && sel.SampleRate > r.env.CaptureSampleRate {
		sel.SampleRate = r.env.CaptureSampleRate
	}
	return sel.ShouldCapture(ev.ResponseID+":"+p.Name, ev.Outcome)
}

// EvaluateToolObservations runs matching ToolCallPolicies over a slice of observations.
func (r *PolicyRegistry) EvaluateToolObservations(ctx context.Context, observations []ToolObservation) (map[string]any, error) {
	r.mu.RLock()
	policies := make([]ToolCallPolicy, 0, len(r.toolPolicies))
	for _, p := range r.toolPolicies {
		policies = append(policies, p)
	}
	r.mu.RUnlock()

	results := make(map[string]any)
	for _, obs := range observations {
		for _, p := range policies {
			if p.ToolName != "" && p.ToolName != obs.ToolName {
				continue
			}
			if p.Evaluate == nil {
				continue
			}
			out, err := p.Evaluate(ctx, obs)
			if err != nil {
				return nil, err
			}
			for k, v := range out {
				results[p.Name+"."+k] = v
			}
		}
	}
	return RedactMap(results), nil
}

// builtinOnlineScores computes built-in completed and tool_success metrics matching v0.5.1.
func builtinOnlineScores(ev OnlineEvent) map[string]any {
	completed := 0.0
	if strings.EqualFold(strings.TrimSpace(ev.Outcome), "done") || strings.EqualFold(strings.TrimSpace(ev.Outcome), "completed") {
		completed = 1.0
	}
	scores := map[string]any{"completed": completed}
	if len(ev.Observations) > 0 {
		okCount := 0
		for _, obs := range ev.Observations {
			if obs.Success {
				okCount++
			}
		}
		scores["tool_success"] = float64(okCount) / float64(len(ev.Observations))
	}
	return scores
}

// filterMetadataKeys keeps only allowlisted metadata keys when allowlist is non-empty.
func filterMetadataKeys(meta map[string]any, allowlist []string) map[string]any {
	if len(allowlist) == 0 || len(meta) == 0 {
		return map[string]any{}
	}
	allowed := make(map[string]bool, len(allowlist))
	for _, k := range allowlist {
		allowed[k] = true
	}
	out := make(map[string]any)
	for k, v := range meta {
		if allowed[k] {
			out[k] = v
		}
	}
	return out
}

// EvaluationAssignment describes one deferred online evaluation queued for external workers.
type EvaluationAssignment struct {
	ID            string         `json:"id"`
	PolicyName    string         `json:"policy_name"`
	PolicyVersion string         `json:"policy_version"`
	Event         OnlineEvent    `json:"event"`
	Attempts      int            `json:"attempts"`
	Status        string         `json:"status"`
	CreatedAt     time.Time      `json:"created_at"`
	LastError     string         `json:"last_error,omitempty"`
	Scores        map[string]any `json:"scores,omitempty"`
}

// EvaluationLease represents an active exclusive worker claim on an EvaluationAssignment.
type EvaluationLease struct {
	Assignment EvaluationAssignment `json:"assignment"`
	WorkerID   string               `json:"worker_id"`
	ExpiresAt  time.Time            `json:"expires_at"`
}

// DeferredQueue manages durable-style deferred evaluation assignments with Claim, Renew, Retry, and Complete.
type DeferredQueue struct {
	mu    sync.Mutex
	now   func() time.Time
	items map[string]*deferredEntry
	order []string
}

// deferredEntry tracks one queued assignment and its optional active lease.
type deferredEntry struct {
	assignment EvaluationAssignment
	workerID   string
	leaseUntil time.Time
}

// NewDeferredQueue initializes an empty deferred evaluation lease queue.
func NewDeferredQueue() *DeferredQueue {
	return &DeferredQueue{
		now:   func() time.Time { return time.Now().UTC() },
		items: make(map[string]*deferredEntry),
	}
}

// Enqueue inserts a new pending deferred evaluation assignment.
func (q *DeferredQueue) Enqueue(policyName, policyVersion string, ev OnlineEvent) EvaluationAssignment {
	now := q.now()
	id := ev.EventID
	if strings.TrimSpace(id) == "" {
		id = newEvalID()
	}
	assign := EvaluationAssignment{
		ID:            id,
		PolicyName:    policyName,
		PolicyVersion: policyVersion,
		Event:         ev,
		Status:        "pending",
		CreatedAt:     now,
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items[id] = &deferredEntry{assignment: assign}
	q.order = append(q.order, id)
	return assign
}

// Claim leases up to limit pending or expired-lease assignments to workerID for ttl.
func (q *DeferredQueue) Claim(workerID string, ttl time.Duration, limit int) []EvaluationLease {
	if limit <= 0 {
		limit = 10
	}
	now := q.now()
	exp := now.Add(ttl)
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []EvaluationLease
	for _, id := range q.order {
		e, ok := q.items[id]
		if !ok || e.assignment.Status == "completed" {
			continue
		}
		if e.assignment.Status == "leased" && e.leaseUntil.After(now) {
			continue
		}
		e.workerID = workerID
		e.leaseUntil = exp
		e.assignment.Status = "leased"
		e.assignment.Attempts++
		out = append(out, EvaluationLease{Assignment: e.assignment, WorkerID: workerID, ExpiresAt: exp})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// Renew extends an active lease held by workerID for ttl.
func (q *DeferredQueue) Renew(id, workerID string, ttl time.Duration) (EvaluationLease, error) {
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.items[id]
	if !ok || e.assignment.Status != "leased" || e.workerID != workerID || !e.leaseUntil.After(now) {
		return EvaluationLease{}, ErrLeaseNotFound
	}
	e.leaseUntil = now.Add(ttl)
	return EvaluationLease{Assignment: e.assignment, WorkerID: workerID, ExpiresAt: e.leaseUntil}, nil
}

// Retry releases an active lease back to pending state with lastErr recorded.
func (q *DeferredQueue) Retry(id, workerID, lastErr string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.items[id]
	if !ok || e.workerID != workerID {
		return ErrLeaseNotFound
	}
	e.workerID = ""
	e.leaseUntil = time.Time{}
	e.assignment.Status = "pending"
	e.assignment.LastError = lastErr
	return nil
}

// Complete marks a leased assignment finished and records final redacted scores.
func (q *DeferredQueue) Complete(id, workerID string, scores map[string]any) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.items[id]
	if !ok || e.workerID != workerID {
		return ErrLeaseNotFound
	}
	e.workerID = ""
	e.leaseUntil = time.Time{}
	e.assignment.Status = "completed"
	e.assignment.Scores = RedactMap(scores)
	return nil
}

// CaptureRecord represents a structured, redacted v1 production capture line.
type CaptureRecord struct {
	Version    string         `json:"version"`
	ID         string         `json:"id"`
	Agent      string         `json:"agent"`
	ResponseID string         `json:"response_id"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Outcome    string         `json:"outcome"`
	Fields     map[string]any `json:"fields"`
	CreatedAt  time.Time      `json:"created_at"`
}

// LocalCaptureStore persists redacted CaptureRecords into daily rotated JSONL files enforcing v0.5.1 size bounds.
type LocalCaptureStore struct {
	mu  sync.Mutex
	dir string
}

// NewLocalCaptureStore creates a daily-rotating JSONL capture store rooted at dir.
func NewLocalCaptureStore(dir string) (*LocalCaptureStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("capture store directory must be non-empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &LocalCaptureStore{dir: dir}, nil
}

// Append redacts, validates v0.5.1 bounds (32 fields, 128KiB total, 512-char keys, 32KiB values), and writes one JSONL line.
func (s *LocalCaptureStore) Append(rec CaptureRecord) (CaptureRecord, error) {
	if rec.Version == "" {
		rec.Version = "v1"
	}
	if rec.ID == "" {
		rec.ID = newEvalID()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	rec.Fields = RedactMap(rec.Fields)
	if err := validateCaptureBounds(rec.Fields); err != nil {
		return CaptureRecord{}, err
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return CaptureRecord{}, err
	}
	if len(line) > MaxCaptureBytes {
		return CaptureRecord{}, fmt.Errorf("capture record exceeds %d byte cap", MaxCaptureBytes)
	}
	path := filepath.Join(s.dir, fmt.Sprintf("captures-%s.jsonl", rec.CreatedAt.UTC().Format("2006-01-02")))
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return CaptureRecord{}, err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return rec, err
}

// ReadDay loads all CaptureRecords written for date (formatted YYYY-MM-DD).
func (s *LocalCaptureStore) ReadDay(date string) ([]CaptureRecord, error) {
	path := filepath.Join(s.dir, fmt.Sprintf("captures-%s.jsonl", date))
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return []CaptureRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []CaptureRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), MaxCaptureBytes+1024)
	for scanner.Scan() {
		var rec CaptureRecord
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, scanner.Err()
}

// validateCaptureBounds enforces the 32-field, 512-char key, and 32KiB value caps on capture payloads.
func validateCaptureBounds(fields map[string]any) error {
	if len(fields) > MaxCaptureFields {
		return fmt.Errorf("capture exceeds %d field limit", MaxCaptureFields)
	}
	for k, v := range fields {
		if len(k) > MaxCaptureKeyChars {
			return fmt.Errorf("capture field key exceeds %d char limit", MaxCaptureKeyChars)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if len(raw) > MaxCaptureValBytes {
			return fmt.Errorf("capture field %q exceeds %d byte limit", k, MaxCaptureValBytes)
		}
	}
	return nil
}

// ExportEvent carries an idempotent evaluation export payload identified by EventID.
type ExportEvent struct {
	EventID    string         `json:"event_id"`
	Kind       string         `json:"kind"`
	Payload    map[string]any `json:"payload"`
	OccurredAt time.Time      `json:"occurred_at"`
}

// EvaluationExporter delivers ExportEvents to an external observability or grading sink.
type EvaluationExporter interface {
	Export(ctx context.Context, ev ExportEvent) error
}

// DeliverExport invokes exporter.Export with bounded retries on ErrTransientExport.
func DeliverExport(ctx context.Context, exporter EvaluationExporter, ev ExportEvent, maxRetries int, backoff time.Duration) error {
	if exporter == nil {
		return fmt.Errorf("evaluation exporter must be non-nil")
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	if backoff <= 0 {
		backoff = time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		err := exporter.Export(ctx, ev)
		if err == nil {
			return nil
		}
		lastErr = err
		if !errors.Is(err, ErrTransientExport) || attempt == maxRetries {
			return lastErr
		}
		timer := time.NewTimer(backoff << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}
