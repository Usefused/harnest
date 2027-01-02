// File binding.go implements named decision bindings, provenance, scope-checked facades,
// and the recording output stream for the typed decisions subsystem.
package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ProviderInfo optionally names and versions a DecisionProvider for provenance reporting.
type ProviderInfo interface {
	ProviderName() string
	ProviderVersion() string
}

// OnErrorHandler produces a fail-safe result when a provider evaluation fails.
// Returning a non-nil error escalates the failure instead of applying a fallback.
type OnErrorHandler func(ctx context.Context, err error) (contract.DecisionResult, error)

// DecisionPolicy applies an optional post-evaluation transform to a validated result.
type DecisionPolicy interface {
	Apply(res contract.DecisionResult) (contract.DecisionResult, error)
}

// DecisionBinding binds a reusable decision definition to its own provider, policy, and
// fail-safe on_error handler instead of relying solely on a raw request template.
type DecisionBinding struct {
	Name            string
	Request         contract.DecisionRequest
	Provider        contract.DecisionProvider // nil falls back to the registry default
	ProviderName    string
	ProviderVersion string
	Policy          DecisionPolicy // optional post-evaluation policy
	OnError         OnErrorHandler // optional fail-safe fallback
}

// DecisionEvaluation carries a validated result together with provider provenance and
// a closed error-category vocabulary ("" for success, or "timeout", "provider_error",
// "invalid_response").
type DecisionEvaluation struct {
	Name            string                  `json:"name"`
	Version         string                  `json:"version"`
	Provider        string                  `json:"provider"`
	ProviderVersion string                  `json:"provider_version"`
	Result          contract.DecisionResult `json:"result,omitempty"`
	Duration        time.Duration           `json:"duration,omitempty"`
	ErrorCategory   string                  `json:"error_category,omitempty"`
	Err             error                   `json:"-"`
}

// DurationSeconds returns the evaluation duration in fractional seconds.
func (e DecisionEvaluation) DurationSeconds() float64 {
	return e.Duration.Seconds()
}

// resolveBindingProvider returns the effective provider and its name/version for a binding.
func (d *Decisions) resolveBindingProvider(binding DecisionBinding) (contract.DecisionProvider, string, string) {
	provider := binding.Provider
	if provider == nil {
		provider = d.provider
	}
	name := binding.ProviderName
	version := binding.ProviderVersion
	if name == "" {
		name = d.providerName
	}
	if version == "" {
		version = d.providerVersion
	}
	if info, ok := provider.(ProviderInfo); ok {
		if n := info.ProviderName(); n != "" {
			name = n
		}
		if v := info.ProviderVersion(); v != "" {
			version = v
		}
	}
	return provider, name, version
}

// EvaluateDetailed evaluates a registered binding and returns full provenance including
// provider_version, duration, and a closed error category.
func (d *Decisions) EvaluateDetailed(ctx context.Context, name string, input any) (DecisionEvaluation, error) {
	eval := DecisionEvaluation{Name: name}
	if d == nil {
		return eval, errors.New("decisions registry is nil")
	}
	binding, timeout, ok := d.lookupBinding(name)
	if !ok {
		return eval, fmt.Errorf("unknown decision %q", name)
	}
	eval.Name = binding.Name
	eval.Version = decisionVersion(binding.Request)

	provider, providerName, providerVersion := d.resolveBindingProvider(binding)
	if provider == nil {
		return eval, errors.New("decisions provider is nil")
	}
	eval.Provider = providerName
	eval.ProviderVersion = providerVersion

	req := binding.Request
	req.Name = binding.Name
	req.Input = input
	caps := provider.Capabilities()
	// Reject unsupported question kinds before acquiring provider work.
	if cerr := validateCapabilities(req, caps); cerr != nil {
		eval.ErrorCategory = errorCategory(cerr)
		eval.Err = cerr
		return eval, cerr
	}

	callCtx, cancel := withOptionalDeadline(ctx, timeout)
	defer cancel()
	callCtx, span := d.startDetailSpan(callCtx, req, providerName, providerVersion)
	defer endDecisionSpan(span)

	res, err := decideAndValidate(callCtx, provider, req, caps, &eval)
	if err != nil {
		return finishEvaluationError(callCtx, binding, span, eval, err)
	}
	if binding.Policy != nil {
		res, err = binding.Policy.Apply(res)
		if err != nil {
			eval.Err = err
			eval.ErrorCategory = "provider_error"
			if span != nil {
				span.RecordError(err)
			}
			return eval, err
		}
	}
	eval.Result = res
	return eval, nil
}

// lookupBinding returns the named binding and the registry timeout under the read lock.
func (d *Decisions) lookupBinding(name string) (DecisionBinding, time.Duration, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	binding, ok := d.bindings[strings.TrimSpace(name)]
	return binding, d.timeout, ok
}

// startDetailSpan opens the decision evaluation span when telemetry is configured.
func (d *Decisions) startDetailSpan(ctx context.Context, req contract.DecisionRequest, providerName, providerVersion string) (context.Context, contract.TelemetrySpan) {
	if d.telemetry == nil {
		return ctx, nil
	}
	return d.telemetry.StartSpan(ctx, "harnest.decision.evaluate", map[string]any{
		"decision.name":             req.Name,
		"decision.kind":             string(req.Kind),
		"decision.provider":         providerName,
		"decision.provider_version": providerVersion,
	})
}

// endDecisionSpan ends span when a telemetry span was started.
func endDecisionSpan(span contract.TelemetrySpan) {
	if span != nil {
		span.End()
	}
}

// decideAndValidate calls the provider, records duration, classifies errors, and validates the response.
func decideAndValidate(callCtx context.Context, provider contract.DecisionProvider, req contract.DecisionRequest, caps contract.DecisionCapabilities, eval *DecisionEvaluation) (contract.DecisionResult, error) {
	started := time.Now()
	res, err := provider.Decide(callCtx, req)
	eval.Duration = time.Since(started)
	err = classifyDecisionError(callCtx, req.Name, err)
	if err == nil {
		if verr := validateResponse(req, res, caps); verr != nil {
			err = verr
		}
	}
	return res, err
}

// finishEvaluationError records err on eval and applies the binding's OnError fallback when set.
func finishEvaluationError(callCtx context.Context, binding DecisionBinding, span contract.TelemetrySpan, eval DecisionEvaluation, err error) (DecisionEvaluation, error) {
	eval.ErrorCategory = errorCategory(err)
	eval.Err = err
	if span != nil {
		span.RecordError(err)
	}
	if binding.OnError == nil {
		return eval, err
	}
	fallback, ferr := binding.OnError(callCtx, err)
	if ferr != nil {
		eval.Err = ferr
		return eval, ferr
	}
	eval.Result = fallback
	eval.Err = nil
	eval.ErrorCategory = ""
	return eval, nil
}

// EvaluateBatch evaluates many named bindings in one provider call when the provider
// advertises SupportsBatch and implements BatchDecisionProvider, falling back to
// sequential evaluation otherwise.
func (d *Decisions) EvaluateBatch(ctx context.Context, names []string, input any) (DecisionResponse, error) {
	if d == nil {
		return DecisionResponse{}, errors.New("decisions registry is nil")
	}
	if len(names) == 0 {
		return DecisionResponse{}, errors.New("batch requires at least one decision name")
	}
	reqs, providers, order, timeout, err := d.collectBatchRequests(names, input)
	if err != nil {
		return DecisionResponse{}, err
	}
	callCtx, cancel := withOptionalDeadline(ctx, timeout)
	defer cancel()

	if batchProvider, useBatch := d.batchProviderFor(providers); useBatch {
		return batchProvider.DecideBatch(callCtx, reqs)
	}
	return d.evaluateSequentially(callCtx, reqs, providers, order)
}

// collectBatchRequests resolves names to requests, providers, and canonical order under the read lock.
func (d *Decisions) collectBatchRequests(names []string, input any) ([]contract.DecisionRequest, []contract.DecisionProvider, []string, time.Duration, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	timeout := d.timeout
	reqs := make([]contract.DecisionRequest, 0, len(names))
	providers := make([]contract.DecisionProvider, 0, len(names))
	order := make([]string, 0, len(names))
	for _, name := range names {
		binding, ok := d.bindings[strings.TrimSpace(name)]
		if !ok {
			return nil, nil, nil, 0, fmt.Errorf("unknown decision %q", name)
		}
		req := binding.Request
		req.Name = binding.Name
		req.Input = input
		reqs = append(reqs, req)
		providers = append(providers, binding.Provider)
		order = append(order, binding.Name)
	}
	return reqs, providers, order, timeout, nil
}

// batchProviderFor reports whether all requests can use the registry's batched provider path.
func (d *Decisions) batchProviderFor(providers []contract.DecisionProvider) (BatchDecisionProvider, bool) {
	batchProvider, isBatch := d.provider.(BatchDecisionProvider)
	if !isBatch || !d.provider.Capabilities().SupportsBatch {
		return nil, false
	}
	for _, p := range providers {
		if p != nil && p != d.provider {
			return nil, false
		}
	}
	return batchProvider, true
}

// evaluateSequentially evaluates each request against its provider in order.
func (d *Decisions) evaluateSequentially(callCtx context.Context, reqs []contract.DecisionRequest, providers []contract.DecisionProvider, order []string) (DecisionResponse, error) {
	answers := make(map[string]DecisionAnswer, len(reqs))
	for i, req := range reqs {
		provider := providers[i]
		if provider == nil {
			provider = d.provider
		}
		res, err := provider.Decide(callCtx, req)
		if err != nil {
			return DecisionResponse{}, err
		}
		answers[order[i]] = AnswerFromResult(req.Kind, res)
	}
	return DecisionResponse{Answers: answers}, nil
}

// decisionVersion extracts an authored version from request metadata, defaulting to "1".
func decisionVersion(req contract.DecisionRequest) string {
	if req.Metadata != nil {
		if v, ok := req.Metadata["version"].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return "1"
}

// errorCategory maps an error to a closed telemetry vocabulary without exposing provider strings.
func errorCategory(err error) string {
	if err == nil {
		return ""
	}
	var dve *DecisionValidationError
	if errors.As(err, &dve) {
		return "invalid_response"
	}
	var dte *DecisionTimeoutError
	if errors.As(err, &dte) || errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "provider_error"
}

// DecisionOutputEvent is one public, explicitly recorded decision result.
type DecisionOutputEvent struct {
	Type  string `json:"type"`
	Agent string `json:"agent,omitempty"`
	Value any    `json:"value"`
}

// DecisionOutput buffers opted-in decision results without retaining hidden state or provider payloads.
type DecisionOutput struct {
	mu      sync.Mutex
	enabled bool
	events  []DecisionOutputEvent
}

// NewDecisionOutput creates a DecisionOutput stream, recording only when enabled.
func NewDecisionOutput(enabled bool) *DecisionOutput {
	return &DecisionOutput{enabled: enabled}
}

// Record appends a public projection of eval when recording is enabled.
func (o *DecisionOutput) Record(eval DecisionEvaluation, agent string) {
	if o == nil || !o.enabled {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, DecisionOutputEvent{
		Type:  "decision_result",
		Agent: agent,
		Value: decisionEvaluationValue(eval),
	})
}

// Drain transfers ownership of buffered events so each result is emitted at most once.
func (o *DecisionOutput) Drain() []DecisionOutputEvent {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	events := o.events
	o.events = nil
	return events
}

// decisionEvaluationValue projects a DecisionEvaluation into a public JSON-safe envelope.
func decisionEvaluationValue(eval DecisionEvaluation) map[string]any {
	answers := map[string]any(nil)
	// The result's answer shape is already public; include a compact projection when present.
	if eval.ErrorCategory == "" {
		answers = map[string]any{"result": eval.Result}
	}
	return map[string]any{
		"decision":        eval.Name,
		"version":         eval.Version,
		"provider":        eval.Provider,
		"providerVersion": eval.ProviderVersion,
		"durationSeconds": eval.DurationSeconds(),
		"errorCategory":   eval.ErrorCategory,
		"answers":         answers,
	}
}

// DecisionContext is a scope-checked facade over a Decisions registry, bound to the
// invocation that obtained it.
type DecisionContext struct {
	decisions *Decisions
	output    *DecisionOutput
	agent     string
	active    func() error
}

// NewDecisionContext creates a scope-checked facade over decisions, recording results to output.
func NewDecisionContext(decisions *Decisions, output *DecisionOutput, agent string) *DecisionContext {
	return &DecisionContext{decisions: decisions, output: output, agent: agent}
}

// WithScopeGuard sets a function that verifies the owning scope is still current before
// and after each evaluation.
func (c *DecisionContext) WithScopeGuard(active func() error) *DecisionContext {
	c.active = active
	return c
}

// Evaluate evaluates within the owning scope and records only explicitly public results.
func (c *DecisionContext) Evaluate(ctx context.Context, name string, input any) (DecisionEvaluation, error) {
	if c == nil || c.decisions == nil {
		return DecisionEvaluation{}, errors.New("decision context has no registry")
	}
	if err := c.requireScope(); err != nil {
		return DecisionEvaluation{}, err
	}
	eval, err := c.decisions.EvaluateDetailed(ctx, name, input)
	if err := c.requireScope(); err != nil {
		return DecisionEvaluation{}, err
	}
	if c.output != nil {
		c.output.Record(eval, c.agent)
	}
	return eval, err
}

// requireScope rechecks lifetime and identity before accepting work or returning a result.
func (c *DecisionContext) requireScope() error {
	if c.active == nil {
		return nil
	}
	return c.active()
}
