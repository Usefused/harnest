// Attaches the lifecycle features that the project declares to its agent and to the background scheduler.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/work"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// Background jobs have queues of their own, so they never delay the project's own tasks.
const (
	backgroundPrefix  = "harnest.lifecycle."
	backgroundRetries = 2
	keptJobResults    = 100
	idleScope         = "harnest.lifecycle.idle"
	shutdownWait      = 2 * time.Second
)

// backgroundTimeout is how long one job may run, without the time it waits for others.
const backgroundTimeout = 5 * time.Minute

// maxJobSeconds also covers waiting behind the jobs that the queue's other workers hold.
const maxJobSeconds = 30 * 60

// shutdownGrace is how long background jobs may still run once the server stops.
var shutdownGrace = 10 * time.Second

// lifecycleFeatures holds the running features of one runtime.
type lifecycleFeatures struct {
	rt       *Runtime
	steps    *lifecycle.Steps
	sessions *lifecycle.Sessions
	small    *lifecycle.Model
	status   []string
	signIn   bool
	hooks    loop.Lifecycle
	idle     *idleTimers
	ctx      context.Context
	cancel   context.CancelFunc
	jobs     []backgroundJob
	work     context.Context
	abort    context.CancelFunc
	sending  sync.WaitGroup
	mu       sync.Mutex
	closed   bool
	active   map[string]bool
	notes    runNotes
	// evaluator is set while evals_improvement runs.
	evaluator *lifecycle.Evals
	// learnsSkills is set while skills_improvement runs.
	learnsSkills bool
}

// backgroundJob is one feature's work after an answer.
type backgroundJob struct {
	name string
	run  func(ctx context.Context, job lifecycle.Job) error
	// serial jobs run one at a time for the whole agent, not only for each conversation.
	serial bool
}

// queue gives every feature its own workers, so slow skill drafts cannot hold up memory or scores.
func (b backgroundJob) queue() string {
	return backgroundQueue(b.name)
}

// backgroundQueue names the queue of a feature's jobs.
func backgroundQueue(feature string) string {
	return "harnest-background-" + feature
}

// newLifecycleFeatures connects models and steps. Features without a model stay idle, which is not an error.
func (r *Runtime) newLifecycleFeatures(ctx context.Context, opts BuildOptions) (*lifecycleFeatures, error) {
	// Most existing projects declare none, and nothing of this is linked into their executables.
	if !features.Lifecycle || len(r.Document.Runtime.Features) == 0 {
		return nil, nil
	}
	f := &lifecycleFeatures{
		rt: r, steps: lifecycle.NewSteps(r.Document), sessions: lifecycle.NewSessions(r.Store), active: map[string]bool{},
		signIn: r.identifiesUsers(opts),
	}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.work, f.abort = context.WithCancel(context.Background())
	for _, id := range lifecycle.UnitIDs(r.Document) {
		spec := r.Document.Hooks[id]
		exec, err := r.resolveStepExecutor(ctx, id, spec, opts)
		if err != nil {
			return nil, fmt.Errorf("init lifecycle step %q: %w", id, err)
		}
		f.steps.AddUnit(id, exec)
	}
	f.small, _ = r.smallModel(opts)
	f.hooks.Report = f.report
	f.addMemory()
	f.addCompaction()
	f.addEvals()
	f.addSkills()
	// Runs of a test suite must not end up in the project's scores, memory or learned skills.
	if !opts.TestRun {
		f.hooks.Finished = f.finished
	}
	return f, f.registerJobs()
}

// initLifecycle builds the declared features before the agent that uses them.
func (r *Runtime) initLifecycle(ctx context.Context, opts BuildOptions) error {
	built, err := r.newLifecycleFeatures(ctx, opts)
	r.features = built
	return err
}

// agentLifecycle attaches the features to the entry agent. Subagents work on a task, not on the user's conversation.
func (r *Runtime) agentLifecycle(id string) loop.Lifecycle {
	if r.features == nil || r.Document.Entrypoint.Kind != "agent" || r.Document.Entrypoint.ID != id {
		return loop.Lifecycle{}
	}
	return r.features.hooks
}

// resolveStepExecutor returns the unit itself. A step's result is its own value, not a hook response.
func (r *Runtime) resolveStepExecutor(ctx context.Context, id string, spec agentir.HookUnitSpec, opts BuildOptions) (contract.ToolExecutor, error) {
	tool := syntheticToolSpec(spec.Name, spec.Description, spec.Runtime, spec.TimeoutSeconds)
	exec, err := resolveToolExecutor(ctx, id, tool, r.BaseDir, opts)
	if err != nil {
		return nil, err
	}
	// Every step needs a real function behind it.
	if exec == nil {
		return nil, errors.New("no executor")
	}
	r.extraClosers = append(r.extraClosers, exec)
	return exec, nil
}

// start reports whether a declared feature can run, and records one line for the startup output when it cannot.
func (f *lifecycleFeatures) start(name string) bool {
	if _, declared := f.rt.Document.Feature(name); !declared {
		return false
	}
	if reason := f.idleReason(name); reason != "" {
		f.status = append(f.status, fmt.Sprintf("%s: idle (%s)", name, reason))
		return false
	}
	f.status = append(f.status, name+": on"+f.note(name))
	return true
}

// idleReason explains why a declared feature cannot run, or returns an empty string.
func (f *lifecycleFeatures) idleReason(name string) string {
	// Agents inside a graph have no conversation of their own to work with.
	if f.rt.Document.Entrypoint.Kind != "agent" {
		return "needs an agent, not a graph, as the entry point"
	}
	saves, loads := f.memoryHooks()
	// Harnest keeps no memory itself, so without the project's functions there is nothing to do.
	if name == agentir.FeatureMemory && !saves && !loads {
		return "connect Save or Load in lifecycle/memory"
	}
	// Loading needs no model, so it goes on without one.
	if name == agentir.FeatureMemory && loads {
		return ""
	}
	return f.missingModel(name)
}

// missingModel names the first background model that a feature needs and that is not connected.
func (f *lifecycleFeatures) missingModel(name string) string {
	for _, role := range f.rt.Document.FeatureRoles(name) {
		// The first missing model explains enough.
		if problem := f.rt.roleProblem(role); problem != "" {
			return problem
		}
	}
	return ""
}

// memoryHooks reports which of its own memory functions the project connected.
func (f *lifecycleFeatures) memoryHooks() (saves, loads bool) {
	spec, _ := f.rt.Document.Feature(agentir.FeatureMemory)
	return spec.Connected(agentir.StepSave), spec.Connected(agentir.StepLoad)
}

// memoryNote says what a running memory feature leaves out.
func (f *lifecycleFeatures) memoryNote() string {
	saves, loads := f.memoryHooks()
	problem, note := f.missingModel(agentir.FeatureMemory), ""
	switch {
	case !loads:
		note = ", Save only"
	case !saves:
		note = ", Load only"
	case problem != "":
		note = ", Load only (" + problem + ")"
	}
	// Callers that cannot be told apart would share one memory.
	if !f.signIn {
		note += ", but nothing is saved or loaded until users sign in (see spec.auth)"
	}
	return note
}

// note explains why a running feature keeps less than its author may expect.
func (f *lifecycleFeatures) note(name string) string {
	switch {
	case name == agentir.FeatureMemory:
		return f.memoryNote()
	// Skills of callers that cannot be told apart would not be separate.
	case name == agentir.FeatureSkillsImprovement && !f.signIn && f.rt.skillReviewFor("") == nil:
		return ", but nothing is learned until users sign in (see spec.auth)"
	case name == agentir.FeatureEvalsImprovement:
		return f.rt.scoreStorageNote()
	case name == agentir.FeatureSkillsImprovement:
		return f.rt.skillStorageNote()
	default:
		return ""
	}
}

// identifiesUsers reports whether some part of the project can give each caller an ID of their own.
func (r *Runtime) identifiesUsers(opts BuildOptions) bool {
	// Embedded applications pass their verified user directly, checked on each run.
	if opts.EmbeddedIdentity {
		return true
	}
	// The host application or an authenticate hook decides, which only shows at run time.
	if counter, ok := r.Hooks.(contract.HookPhaseCounter); opts.Auth != nil || ok && counter.HookCount(contract.PhaseAuthenticate) > 0 {
		return true
	}
	auth := r.Document.Runtime.Auth
	if auth == nil {
		return false
	}
	// A header that is checked against one secret has the same value for everybody.
	return auth.Mode == "jwt_jwks" || auth.Mode == "header" && derefStr(auth.TokenEnv) == ""
}

// addMemory connects the project's memory hooks.
func (f *lifecycleFeatures) addMemory() {
	if !features.Memory || !f.start(agentir.FeatureMemory) {
		return
	}
	memory := lifecycle.NewMemory(f.steps, f.sessions, f.small)
	f.hooks.Memory = memory
	// Reading conversations only makes sense when somebody receives the result.
	if saves, _ := f.memoryHooks(); !saves || f.missingModel(agentir.FeatureMemory) != "" {
		return
	}
	f.idle = newIdleTimers(f.rt.Memory, memory.IdleAfter(), func(job lifecycle.Job) { f.enqueue(agentir.FeatureMemory, job) })
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureMemory, run: memory.Capture})
}

// addCompaction turns on saved summaries.
func (f *lifecycleFeatures) addCompaction() {
	if !features.Compaction || !f.start(agentir.FeatureCompaction) {
		return
	}
	compaction := lifecycle.NewCompaction(f.steps, f.sessions, f.small, f.rt.contextLimit)
	f.hooks.Summary = compaction
	// Such an agent never sees earlier turns, so nobody would read a summary that is prepared for the next one.
	if loop.HidesHistory(f.rt.Document.Agents[f.rt.Document.Entrypoint.ID].History) {
		return
	}
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureCompaction, run: func(ctx context.Context, job lifecycle.Job) error {
		return compaction.Prepare(ctx, job, loop.SplitHistory, loop.HistorySize)
	}})
}

// contextLimit returns the entry agent's context size in characters.
func (r *Runtime) contextLimit() int {
	spec := r.Document.Agents[r.Document.Entrypoint.ID]
	return loop.ContextLimit(loop.Config{Agent: spec, TokenPolicy: convertTokenPolicy(spec.TokenPolicy)})
}

// registerJobs adds each feature's job to the scheduler that also runs the project's tasks.
func (f *lifecycleFeatures) registerJobs() error {
	sched, ok := f.rt.Work.(*work.Scheduler)
	if !ok || len(f.jobs) == 0 {
		return nil
	}
	timeout, retries := maxJobSeconds, backgroundRetries
	for _, job := range f.jobs {
		name := backgroundPrefix + job.name
		f.rt.Tasks[name] = &backgroundExecutor{features: f, job: job}
		if err := sched.RegisterTask(agentir.TaskSpec{Name: name, Queue: job.queue(), MaxRetries: &retries, TimeoutSeconds: &timeout}); err != nil {
			return err
		}
	}
	// Conversations that were resting when the process stopped still get their turn.
	if f.idle != nil {
		f.idle.restore(context.Background())
	}
	return nil
}

// finished queues every feature's job. It returns at once, so the answer never waits.
func (f *lifecycleFeatures) finished(job lifecycle.Job, _ contract.Principal) {
	f.notes.attach(&job)
	for _, background := range f.jobs {
		// A schedule repeats the same work by design, so the repetition does not show that users need a skill.
		if job.Scheduled && background.name == agentir.FeatureSkillsImprovement {
			continue
		}
		f.enqueue(background.name, job)
	}
	// The timer waits for the user to go quiet. A frequent schedule would keep restarting it.
	if f.idle != nil && !job.Scheduled {
		f.idle.touch(job.SessionID, job)
	}
}

// enqueue hands a job to the scheduler from its own goroutine, because a full queue makes the sender wait.
func (f *lifecycleFeatures) enqueue(feature string, job lifecycle.Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Work that arrives during shutdown is picked up from the saved position later.
	if f.closed {
		return
	}
	f.sending.Add(1)
	go func() {
		defer f.sending.Done()
		_, err := f.rt.Work.Enqueue(f.ctx, contract.DeferTaskEffect{
			Task: backgroundPrefix + feature, Queue: backgroundQueue(feature), Input: job.Input(), RunID: job.RunID,
		})
		f.report(feature, err)
		// Finished jobs would otherwise fill the scheduler's result list over time.
		if sched, ok := f.rt.Work.(*work.Scheduler); ok {
			sched.PruneResults(backgroundPrefix, keptJobResults)
		}
	}()
}

// close stops the timers and new jobs. The scheduler then finishes the jobs that it already has.
func (f *lifecycleFeatures) close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	already := f.closed
	f.closed = true
	f.mu.Unlock()
	// Runtimes may be closed twice.
	if already {
		return
	}
	if f.idle != nil {
		f.idle.stop()
	}
	sent := make(chan struct{})
	go func() {
		f.sending.Wait()
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(shutdownWait):
	}
	// A queue that is still full after the wait must not block the shutdown.
	f.cancel()
	<-sent
	// Jobs get a moment to finish. A model that hangs must not keep the process alive.
	time.AfterFunc(shutdownGrace, f.abort)
}

// report writes a failure to the server's own log. Telemetry never receives it, because an error may quote a project's data.
func (f *lifecycleFeatures) report(feature string, err error) {
	if err == nil {
		return
	}
	f.rt.logger.Warn("lifecycle feature failed", "feature", feature, "error", err.Error())
}

// FeatureStatus lists each declared lifecycle feature and why it is idle, for the startup output.
func (r *Runtime) FeatureStatus() []string {
	if r == nil || r.features == nil {
		return nil
	}
	return append([]string(nil), r.features.status...)
}

// WriteFeatureStatus prints one line per declared lifecycle feature when a server starts.
func (r *Runtime) WriteFeatureStatus(w io.Writer) {
	for _, line := range r.FeatureStatus() {
		fmt.Fprintln(w, line)
	}
}

// claim lets one job at a time work on a conversation, so two finished turns do not summarize the same messages.
func (f *lifecycleFeatures) claim(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active[key] {
		return false
	}
	f.active[key] = true
	return true
}

// release ends a claim.
func (f *lifecycleFeatures) release(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.active, key)
}

// backgroundExecutor runs a feature's job as an ordinary scheduled task.
type backgroundExecutor struct {
	features *lifecycleFeatures
	job      backgroundJob
}

// Execute runs the job. The scheduler retries it when it returns an error.
func (e *backgroundExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.features.work, cancel)()
	job := lifecycle.JobFromInput(call.Input)
	key := e.job.name + "\x00" + job.SessionID
	if e.job.serial {
		key = e.job.name
	}
	// Memory and summaries read everything since their last position, so a second job would only repeat the first.
	for !e.features.claim(key) {
		select {
		case <-ctx.Done():
			return contract.ToolCallResult{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer e.features.release(key)
	// The limit starts here. Otherwise a job could use it up while waiting and fail without having run.
	ctx, stop := context.WithTimeout(ctx, backgroundTimeout)
	defer stop()
	err := e.job.run(ctx, job)
	e.features.report(e.job.name, err)
	return contract.ToolCallResult{}, err
}

// idleTimers starts a job when a conversation has been quiet for a while.
type idleTimers struct {
	mu      sync.Mutex
	kv      contract.MemoryStore
	after   time.Duration
	run     func(job lifecycle.Job)
	timers  map[string]*time.Timer
	stopped bool
}

// newIdleTimers creates timers that survive a restart when the memory store does.
func newIdleTimers(kv contract.MemoryStore, after time.Duration, run func(job lifecycle.Job)) *idleTimers {
	return &idleTimers{kv: kv, after: after, run: run, timers: map[string]*time.Timer{}}
}

// touch restarts the countdown of a conversation.
func (t *idleTimers) touch(sessionID string, job lifecycle.Job) {
	due := time.Now().Add(t.after)
	t.arm(sessionID, job, due)
	// The note only brings the timer back after a restart, so the answer must not wait for it or fail with it.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = t.kv.Put(ctx, idleScope, sessionID, map[string]any{"due": due.UTC().Format(time.RFC3339), "agent": job.Agent})
	}()
}

// arm replaces a conversation's timer.
func (t *idleTimers) arm(sessionID string, job lifecycle.Job, due time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	if old := t.timers[sessionID]; old != nil {
		old.Stop()
	}
	job.Idle = true
	t.timers[sessionID] = time.AfterFunc(max(0, time.Until(due)), func() { t.fire(sessionID, job) })
}

// fire starts the job and forgets the timer.
func (t *idleTimers) fire(sessionID string, job lifecycle.Job) {
	t.mu.Lock()
	delete(t.timers, sessionID)
	stopped := t.stopped
	t.mu.Unlock()
	if stopped {
		return
	}
	t.run(job)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = t.kv.Delete(ctx, idleScope, sessionID)
}

// restore arms the timers that were still running when the process stopped.
func (t *idleTimers) restore(ctx context.Context) {
	saved, err := t.kv.Search(ctx, idleScope, "", 0)
	// Losing a timer only delays memory until the user's next message.
	if err != nil {
		return
	}
	for sessionID, value := range saved {
		var note struct {
			Due   time.Time `json:"due"`
			Agent string    `json:"agent"`
		}
		raw, _ := json.Marshal(value)
		if json.Unmarshal(raw, &note) == nil {
			t.arm(sessionID, lifecycle.Job{SessionID: sessionID, Agent: note.Agent, RunID: "idle-" + sessionID}, note.Due)
		}
	}
}

// stop cancels every timer and keeps the saved notes for the next start.
func (t *idleTimers) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	for _, timer := range t.timers {
		timer.Stop()
	}
}

// RunBuiltinStep serves the step.run host call: a project's function asks for Harnest's version of a step.
func (r *Runtime) RunBuiltinStep(ctx context.Context, active contract.ToolCallRequest, req contract.BuiltinStepCall) (any, error) {
	req.Step = strings.TrimSpace(req.Step)
	if r.features == nil {
		return nil, fmt.Errorf("%w: %s", lifecycle.ErrStepUnavailable, req.Step)
	}
	call := lifecycle.Call{InvocationID: active.InvocationID, SessionID: active.SessionID, Principal: active.Principal}
	return r.features.steps.RunBuiltin(ctx, call, req)
}

// RunBuiltinStep forwards the step.run host call to the runtime.
func (w *wiredCallbacks) RunBuiltinStep(ctx context.Context, active contract.ToolCallRequest, req contract.BuiltinStepCall) (any, error) {
	// A host application may bring its own steps.
	if ext, ok := w.custom.(contract.StepCallbacks); ok {
		return ext.RunBuiltinStep(ctx, active, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	return rt.RunBuiltinStep(ctx, active, req)
}
