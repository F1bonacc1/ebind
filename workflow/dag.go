package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1bonacc1/ebind/task"
)

// DAGOption configures a DAG at construction time.
type DAGOption func(*DAG)

// WithRetry sets the default retry policy for all steps in this DAG. A step can
// override via WithStepRetry.
func WithRetry(p task.RetryPolicy) DAGOption {
	return func(d *DAG) { pc := p; d.defaultPolicy = &pc }
}

// WithDAGID pins an explicit DAG ID (otherwise a uuid is generated). Once the
// DAG is deleted (DeleteDAG), the ID can be submitted again, at any time: every
// submission runs its own tasks.
func WithDAGID(id string) DAGOption { return func(d *DAG) { d.id, d.pinned = id, true } }

// WithLabels attaches immutable string tags to the workflow, fixed at creation
// and persisted at Submit. Labels group workflows by topic so the history can be
// queried by tag with ListDAGsByLabels or `ebctl dag ls --label`. Duplicate
// labels are collapsed; an empty-string label is rejected at Submit.
func WithLabels(labels ...string) DAGOption {
	return func(d *DAG) { d.labels = append(d.labels, labels...) }
}

// SubmitOption configures a single Submit call — run-time decisions that are
// not part of the DAG's structure.
type SubmitOption func(*submitOptions)

type submitOptions struct {
	activeBreakpoints []string
	armedMatchers     []BPMatcher
	startPaused       bool
	exclusiveKeys     []string
}

// StartPaused submits the DAG in the paused state: meta is written paused and
// every step record is created held, so nothing runs until Resume. Use it to
// arm, inspect or signal a DAG before any step executes. Calling Pause right
// after Submit cannot do that: Submit enqueues the roots before Pause runs, so
// they may already be executing.
//
// Steps are written held at create, never created and then held, so no
// scheduler or sweep ever sees an unheld pending root. Resume (or
// `ebctl dag resume`) releases the holds and the scheduler dispatches the
// roots. A paused DAG can be canceled, and signals delivered while it is
// paused are durable and gate as usual after Resume.
//
// The paused meta and the held steps are created in Submit's one atomic
// commit, so a paused DAG is always complete.
func StartPaused() SubmitOption {
	return func(o *submitOptions) { o.startPaused = true }
}

// WithActiveBreakpoints arms the given breakpoint labels for this execution.
// A step breakpoint (BreakBefore/BreakAfter) whose label set intersects this
// set is active; everything else runs straight through. Labels matching no
// step are allowed — dynamically added steps may introduce them later. The
// armed set is immutable for the DAG's lifetime.
//
// This is a SubmitOption, not a DAGOption, so a statically defined DAG can
// decide at run time which breakpoints to arm:
//
//	dag := buildPipeline()                                  // BP config lives on the steps
//	err := dag.Submit(ctx, wf, workflow.WithActiveBreakpoints("BeforeUpload"))
//
// Each label is stored as the matchers BeforeLabel(label) and
// AfterLabel(label) in DAGMeta.ArmedMatchers, so it behaves exactly like
// WithArmedBreakpoints with those two matchers.
func WithActiveBreakpoints(labels ...string) SubmitOption {
	return func(o *submitOptions) {
		o.activeBreakpoints = append(o.activeBreakpoints, labels...)
	}
}

// WithArmedBreakpoints arms breakpoints for this execution by matcher, so a
// step can be stopped without declaring BreakBefore/BreakAfter in the code
// that builds the DAG:
//
//	err := dag.Submit(ctx, wf, workflow.WithArmedBreakpoints(
//		workflow.BeforeStep("upgrade-node-*"), // every node, before it runs
//		workflow.AfterFn("deploy.Prepare"),    // hold Prepare's dependents
//	))
//
// Matchers also apply to steps added later through FromContext. The armed
// set is fixed at Submit and immutable for the DAG's lifetime; duplicates (by
// Key) are collapsed, and an invalid matcher fails the Submit with
// ErrInvalidMatcher. Releasing a stop (ResumeBreakpoint, ReleaseStep,
// ReleaseMatching) does not disarm the matcher: a later matching step stops
// again.
func WithArmedBreakpoints(ms ...BPMatcher) SubmitOption {
	return func(o *submitOptions) {
		o.armedMatchers = append(o.armedMatchers, ms...)
	}
}

// armedMatcherSet builds DAGMeta.ArmedMatchers from the submit options: label
// arming first (as before+after label matchers), then explicit matchers,
// deduplicated by Key in that order.
func (o submitOptions) armedMatcherSet() ([]BPMatcher, error) {
	all := make([]BPMatcher, 0, 2*len(o.activeBreakpoints)+len(o.armedMatchers))
	for _, label := range o.activeBreakpoints {
		if label == "" {
			return nil, fmt.Errorf("workflow: WithActiveBreakpoints label must be non-empty")
		}
		all = append(all, BeforeLabel(label), AfterLabel(label))
	}
	for _, m := range o.armedMatchers {
		if err := m.Validate(); err != nil {
			return nil, fmt.Errorf("workflow: WithArmedBreakpoints: %w", err)
		}
		all = append(all, m)
	}
	return dedupeMatchers(all), nil
}

func dedupeMatchers(ms []BPMatcher) []BPMatcher {
	if len(ms) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ms))
	out := make([]BPMatcher, 0, len(ms))
	for _, m := range ms {
		if k := m.Key(); !seen[k] {
			seen[k] = true
			out = append(out, m)
		}
	}
	return out
}

// DAG is the user-facing workflow builder. Not safe for concurrent Step() calls.
// Submit() is one-shot.
type DAG struct {
	id            string
	pinned        bool // id was set by WithDAGID, so an earlier DAG may have had it
	steps         []*Step
	stepMap       map[string]*Step
	defaultPolicy *task.RetryPolicy
	labels        []string   // immutable topic tags (WithLabels)
	mu            sync.Mutex // guards dynamic AddStep post-Submit
	submitted     bool       // committed by a Submit
	inFlight      bool       // a Submit is running
	submitID      string     // DAGMeta.SubmitID, kept across Submit retries
	buildErr      error      // first error recorded while building (Scope); returned by Submit
	input         []byte     // WithInput, as JSON; nil for none
}

// New constructs an empty DAG. Build it with Step() then Submit().
func New(opts ...DAGOption) *DAG {
	d := &DAG{
		id:      uuid.NewString(),
		stepMap: map[string]*Step{},
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// ID returns the DAG identifier (generated uuid unless WithDAGID was passed).
func (d *DAG) ID() string { return d.id }

// Step adds a node to the DAG. id must be unique within the DAG. fn must satisfy
// the same signature contract as task.Register (ctx first, (T, error) or just error
// return). args match fn's signature; upstream step outputs are referenced via
// Step.Ref() or Step.RefOrDefault(v).
func (d *DAG) Step(id string, fn any, args ...any) *Step {
	return d.addStep(id, fn, args, nil)
}

// StepOpts is the options-flavored variant — same as Step but accepts StepOptions.
func (d *DAG) StepOpts(id string, fn any, opts []StepOption, args ...any) *Step {
	return d.addStep(id, fn, args, opts)
}

func (d *DAG) addStep(id string, fn any, args []any, opts []StepOption) *Step {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.stepMap[id]; dup {
		panic(fmt.Sprintf("workflow: duplicate step id %q", id))
	}
	s := &Step{id: id, fn: fn, args: args}
	for _, opt := range opts {
		opt(s)
	}
	if s.policy == nil && d.defaultPolicy != nil {
		pc := *d.defaultPolicy
		s.policy = &pc
	}
	d.steps = append(d.steps, s)
	d.stepMap[id] = s
	return s
}

// stepArgDeps extracts upstream step IDs referenced in a step's args via Refs.
func stepArgDeps(args []any) []string {
	seen := map[string]bool{}
	var deps []string
	for _, a := range args {
		if r, ok := a.(Ref); ok {
			if !seen[r.StepID] {
				seen[r.StepID] = true
				deps = append(deps, r.StepID)
			}
		}
	}
	return deps
}

// stepSignalArgs extracts signal names referenced in a step's args via SigRefs.
// These are NOT step dependencies — they feed WaitSignals, not Deps.
func stepSignalArgs(args []any) []string {
	seen := map[string]bool{}
	var names []string
	for _, a := range args {
		if r, ok := a.(SigRef); ok {
			if !seen[r.Name] {
				seen[r.Name] = true
				names = append(names, r.Name)
			}
		}
	}
	return names
}

// waitSignalNames returns the step's full wait-signal set: explicit
// WaitForSignal() names + implicit SignalRef() arg names. Deduped.
func (s *Step) waitSignalNames() []string {
	return dedupeStrings(append(append([]string{}, s.waitSignals...), stepSignalArgs(s.args)...))
}

// requiredDeps returns the step's full required dependency list: Ref-derived
// deps from args + explicit After() deps. Deduped.
func (s *Step) requiredDeps() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range stepArgDeps(s.args) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range s.afterDeps {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// optionalDeps returns the step's explicit AfterAny() deps, minus any that are
// already required (required takes precedence).
func (s *Step) optionalDeps() []string {
	required := map[string]bool{}
	for _, id := range s.requiredDeps() {
		required[id] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range s.afterAnyDeps {
		if required[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// allDeps returns every dep (required + optional), used for cycle detection.
func (s *Step) allDeps() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range s.requiredDeps() {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range s.optionalDeps() {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// marshalArgs serializes args to a JSON array, preserving Ref envelopes for
// unresolved references.
func marshalArgs(args []any) (json.RawMessage, error) {
	if args == nil {
		args = []any{}
	}
	raw := make([]json.RawMessage, len(args))
	for i, a := range args {
		var b []byte
		var err error
		switch v := a.(type) {
		case Ref:
			b, err = json.Marshal(v)
		case SigRef:
			b, err = json.Marshal(v)
		default:
			b, err = marshalAny(v)
		}
		if err != nil {
			return nil, fmt.Errorf("marshal arg %d: %w", i, err)
		}
		raw[i] = b
	}
	return json.Marshal(raw)
}

// marshalAny wraps json.Marshal; exists to keep a single path for any custom
// handling (e.g. future type-aware encoding).
func marshalAny(v any) ([]byte, error) { return json.Marshal(v) }

// validateStepBreakpoints rejects BreakBefore()/BreakAfter() used with zero
// labels or with an empty-string label. Shared by DAG.Submit and the dynamic
// ContextDAG.StepOpts path.
func validateStepBreakpoints(s *Step) error {
	if s.hasBreakBefore && len(s.breakBefore) == 0 {
		return fmt.Errorf("workflow: step %q: BreakBefore requires at least one label", s.id)
	}
	if s.hasBreakAfter && len(s.breakAfter) == 0 {
		return fmt.Errorf("workflow: step %q: BreakAfter requires at least one label", s.id)
	}
	if slices.Contains(s.breakBefore, "") {
		return fmt.Errorf("workflow: step %q: BreakBefore label must be non-empty", s.id)
	}
	if slices.Contains(s.breakAfter, "") {
		return fmt.Errorf("workflow: step %q: BreakAfter label must be non-empty", s.id)
	}
	return nil
}

// validateStepSignals rejects WaitForSignal() used with zero names, and
// empty-string names from either WaitForSignal() or SignalRef() args. Shared
// by DAG.Submit and the dynamic ContextDAG.StepOpts path.
func validateStepSignals(s *Step) error {
	if s.hasWaitSignals && len(s.waitSignals) == 0 {
		return fmt.Errorf("workflow: step %q: WaitForSignal requires at least one name", s.id)
	}
	if slices.Contains(s.waitSignals, "") {
		return fmt.Errorf("workflow: step %q: WaitForSignal name must be non-empty", s.id)
	}
	if slices.Contains(stepSignalArgs(s.args), "") {
		return fmt.Errorf("workflow: step %q: SignalRef name must be non-empty", s.id)
	}
	for _, name := range s.waitSignalNames() {
		if isReservedSignal(name) {
			return fmt.Errorf("workflow: step %q: signal name %q is reserved (prefix %q)", s.id, name, reservedSignalPrefix)
		}
	}
	return nil
}

// dedupeStrings returns ss with duplicates removed, order preserved.
func dedupeStrings(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ss))
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// detectCycles runs a DFS-based cycle detector over the step graph.
// Walks the full dep closure (Ref-derived + After + AfterAny).
func (d *DAG) detectCycles() error {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var visit func(id string) error
	visit = func(id string) error {
		color[id] = gray
		for _, dep := range d.stepMap[id].allDeps() {
			switch color[dep] {
			case gray:
				return fmt.Errorf("%w: %s ↔ %s", ErrCycle, id, dep)
			case white:
				if _, ok := d.stepMap[dep]; !ok {
					return fmt.Errorf("step %q references unknown step %q", id, dep)
				}
				if err := visit(dep); err != nil {
					return err
				}
			}
		}
		color[id] = black
		return nil
	}
	for _, s := range d.steps {
		if color[s.id] == white {
			if err := visit(s.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// Submit validates the DAG, creates its meta and every step record in one
// atomic commit (StateStore.CreateDAG), and enqueues the root steps (those
// with no deps). Submitting a DAG ID that already exists returns
// ErrStaleRevision.
//
// Submit is all or nothing: nil means the whole DAG is committed, and an
// error means none of it is, with one exception. ErrSubmitUncertain means the
// commit was sent but its reply was lost; call Submit again on the same *DAG,
// which either commits or recognizes its earlier commit and returns nil.
// After any error the same *DAG can be submitted again, so a request-scoped
// ctx is safe: once the commit is sent Submit no longer depends on ctx, and
// the roots are dispatched on a detached context. A root that cannot be
// dispatched is left pending for the scheduler and the sweep; Submit still
// returns nil, because the DAG exists.
//
// A DAG with more steps than Workflow.MaxSubmitBatch allows (999 by
// default) fails with ErrDAGTooLarge before anything is written.
//
// Run-time decisions are passed as SubmitOptions — e.g.
// WithActiveBreakpoints arms step breakpoints for this execution,
// StartPaused submits it paused so nothing runs until Resume, and
// ExclusiveKey refuses the Submit (ErrExclusiveKeyHeld) while another DAG
// that is not terminal holds the key. Exclusive keys are claimed in the
// same atomic commit as the DAG.
//
// Validation runs before anything is persisted: an error recorded while
// building (an invalid Scope name, ErrInvalidScopeName), every step ID
// (ErrInvalidStepID, which lists the allowed form), cycles and unknown
// deps, and per-step option checks.
//
// Submit hooks registered with Workflow.UseSubmitHook run after validation
// and before anything is persisted; their options are applied after opts. If
// a hook or the merged options fail, nothing is persisted and the DAG can be
// submitted again.
func (d *DAG) Submit(ctx context.Context, wf *Workflow, opts ...SubmitOption) error {
	// 1. Structural validation under the lock.
	d.mu.Lock()
	if d.submitted || d.inFlight {
		d.mu.Unlock()
		return fmt.Errorf("workflow: DAG %s already submitted", d.id)
	}
	if d.buildErr != nil {
		d.mu.Unlock()
		return d.buildErr
	}
	if len(d.steps) == 0 {
		d.mu.Unlock()
		return fmt.Errorf("workflow: DAG has no steps")
	}
	if limit := wf.maxInputBytes(); len(d.input) > limit {
		d.mu.Unlock()
		return fmt.Errorf("%w: %d bytes exceed the limit of %d (Workflow.MaxInputBytes)",
			ErrInputTooLarge, len(d.input), limit)
	}
	input := d.input
	fixed := 1 // the meta
	if input != nil {
		fixed++ // the input
	}
	if limit := wf.maxSubmitBatch(); len(d.steps)+fixed > limit {
		d.mu.Unlock()
		return fmt.Errorf("%w: %d steps plus the meta and input exceed the limit of %d records (Workflow.MaxSubmitBatch)",
			ErrDAGTooLarge, len(d.steps), limit)
	}
	for _, s := range d.steps {
		if err := validateStepID(s.id); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if err := d.detectCycles(); err != nil {
		d.mu.Unlock()
		return err
	}
	if err := d.validateExitSteps(); err != nil {
		d.mu.Unlock()
		return err
	}
	for _, s := range d.steps {
		if s.placement != nil && s.placement.Mode == PlacementHere {
			d.mu.Unlock()
			return fmt.Errorf("workflow: step %q uses ColocateHere outside a running handler", s.id)
		}
		if err := validateStepBreakpoints(s); err != nil {
			d.mu.Unlock()
			return err
		}
		if err := validateStepSignals(s); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if slices.Contains(d.labels, "") {
		d.mu.Unlock()
		return fmt.Errorf("workflow: WithLabels label must be non-empty")
	}
	labels := dedupeStrings(d.labels)
	d.mu.Unlock()

	// 2. Submit hooks, outside the lock (they may do I/O). Their options go
	// after the caller's. A hook error leaves the DAG unsubmitted (and
	// resubmittable) with nothing persisted.
	now := time.Now().UTC()
	provisional := DAGMeta{ID: d.id, CreatedAt: now, DefaultPolicy: d.defaultPolicy, Labels: labels, InputSize: len(input)}
	all := slices.Clone(opts)
	for _, h := range wf.submitHookList() {
		more, err := h(ctx, cloneMetaForHook(provisional))
		if err != nil {
			return fmt.Errorf("workflow: submit hook: %w", err)
		}
		all = append(all, more...)
	}

	// 3. Validate the merged options.
	var so submitOptions
	for _, opt := range all {
		if opt != nil {
			opt(&so)
		}
	}
	armed, err := so.armedMatcherSet()
	if err != nil {
		return err
	}
	keys, err := so.exclusiveKeySet()
	if err != nil {
		return err
	}
	if limit := wf.maxSubmitBatch(); len(d.steps)+fixed+len(keys) > limit {
		return fmt.Errorf("%w: %d steps, the meta and input and %d exclusive keys exceed the limit of %d records (Workflow.MaxSubmitBatch)",
			ErrDAGTooLarge, len(d.steps), len(keys), limit)
	}

	// 4. Claim the *DAG for this call. Re-check: a concurrent Submit of the
	// same *DAG may have claimed it while the hooks ran. A call that fails
	// before its commit releases the claim, so the DAG can be submitted again.
	d.mu.Lock()
	if d.submitted || d.inFlight {
		d.mu.Unlock()
		return fmt.Errorf("workflow: DAG %s already submitted", d.id)
	}
	d.inFlight = true
	if d.submitID == "" {
		d.submitID = uuid.NewString()
	}
	submitID := d.submitID
	d.mu.Unlock()
	committed := false
	defer func() {
		d.mu.Lock()
		d.inFlight = false
		d.submitted = committed
		d.mu.Unlock()
	}()

	// 5. Build every record. Pure: nothing is written yet.
	meta := DAGMeta{
		ID:            d.id,
		Status:        DAGStatusRunning,
		CreatedAt:     now,
		DefaultPolicy: d.defaultPolicy,
		ArmedMatchers: armed,
		Labels:        labels,
		SubmitID:      submitID,
		ExclusiveKeys: keys,
		InputSize:     len(input),
	}
	if so.startPaused {
		meta.Status = DAGStatusPaused
		meta.PausedAt = now
	}
	for _, s := range d.steps {
		if s.exit {
			meta.ExitHandlers = append(meta.ExitHandlers, s.id)
		}
	}
	// Per call, not submitID: a Submit whose outcome was uncertain may have
	// run before the DAG was deleted and this *DAG submitted again.
	var run string
	if d.pinned {
		run = uuid.NewString()
	}
	recs := make(map[string]StepRecord, len(d.steps))
	ordered := make([]StepRecord, 0, len(d.steps))
	for _, s := range d.steps {
		desc, err := task.Describe(s.fn)
		if err != nil {
			return fmt.Errorf("workflow: step %q: %w", s.id, err)
		}
		argsJSON, err := marshalArgs(s.args)
		if err != nil {
			return fmt.Errorf("workflow: step %q: %w", s.id, err)
		}
		var placement *PlacementSpec
		if s.placement != nil {
			copy := *s.placement
			placement = &copy
		}
		rec := StepRecord{
			DAGID:        d.id,
			StepID:       s.id,
			FnName:       desc.Name,
			ArgsJSON:     argsJSON,
			Deps:         s.requiredDeps(),
			OptionalDeps: s.optionalDeps(),
			Status:       StatusPending,
			Optional:     s.optional,
			BreakBefore:  s.breakBefore,
			BreakAfter:   s.breakAfter,
			WaitSignals:  s.waitSignalNames(),
			Policy:       s.policy,
			Placement:    placement,
			AddedAt:      now,
		}
		if run != "" {
			rec.TaskID = stepTaskID(d.id, s.id, run)
		}
		if s.exit {
			rec.ExitHandler = true
			rec.WaitSignals = []string{exitFenceSignal}
		}
		if so.startPaused && !s.exit {
			// Exit handlers are never held: they can't run before the
			// outcome is decided, and a finalizing DAG can't be paused.
			// Held at create: there is never an unheld pending root for a
			// sweep to dispatch. Resume's releaseHeldSteps clears it.
			rec.Held = true
			rec.HeldAt = now
		}
		recs[s.id] = rec
		ordered = append(ordered, rec)
	}

	// 6. Commit: the meta, every step record and every exclusive key claim
	// in one atomic create, so no scheduler, sweep or reader ever sees part
	// of the DAG, and a DAG never exists without its keys or the reverse.
	var revs map[string]uint64
	for attempt := 1; ; attempt++ {
		claims, err := claimExclusiveKeys(ctx, wf.Store, d.id, keys, now)
		if err != nil {
			return err
		}
		revs, err = wf.Store.CreateDAG(ctx, DAGCreate{Meta: meta, Steps: ordered, Input: input, Claims: claims})
		if errors.Is(err, ErrStaleRevision) {
			// The DAG ID is taken, or a key changed since it was read. If
			// the DAG is this *DAG's own earlier commit (its reply was
			// lost: ErrSubmitUncertain), it succeeded.
			latest, _, gerr := wf.Store.GetMetaLatest(ctx, d.id)
			if gerr == nil && latest.SubmitID == submitID {
				committed = true
				if latest.Status == DAGStatusRunning {
					// Step revisions are unknown here: the scheduler
					// dispatches the roots (the sweep, if this event is
					// lost).
					pctx, cancel := postCommitContext(ctx)
					defer cancel()
					_ = publishResumeEvent(pctx, wf, d.id)
				}
				return nil
			}
			if errors.Is(gerr, ErrDAGNotFound) && len(claims) > 0 && attempt < maxClaimAttempts {
				// The ID is free, so a key moved under us: read the keys
				// again. A racer that now holds one ends this with
				// ErrExclusiveKeyHeld.
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("workflow: create DAG %s: %w", d.id, err)
		}
		break
	}
	committed = true

	if so.startPaused {
		// Nothing to enqueue: every step is held. Resume publishes
		// EventResumed, and the scheduler dispatches the roots and writes
		// the advisory breakpoint marks then.
		return nil
	}

	// 7. Dispatch the roots. The DAG is committed, so Submit returns nil
	// whatever happens here: this work runs on a context detached from the
	// caller's, and a root it fails to dispatch stays pending for the
	// scheduler (woken by EventResumed) or the periodic sweep.
	pctx, cancel := postCommitContext(ctx)
	defer cancel()
	if !d.dispatchRoots(pctx, wf, recs, revs) {
		_ = publishResumeEvent(pctx, wf, d.id)
	}
	return nil
}

// postCommitTimeout bounds Submit's work after the commit (root dispatch).
const postCommitTimeout = 30 * time.Second

// postCommitContext detaches from the caller's context: once the DAG is
// committed, a canceled request must not cut root dispatch in half.
func postCommitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), postCommitTimeout)
}

// dispatchRoots enqueues the roots of a just-committed DAG: steps with no
// required AND no optional deps. Dependent steps are enqueued by the
// scheduler on completion events. It reports false if any root could not be
// dispatched and was left pending for the scheduler.
//
// Before enqueueing, each root transitions to Running + StartedAt so that
// every step in the system has a consistent lifecycle. Dependent steps
// receive the same transition via Scheduler.enqueueReady/persistStatus.
//
// We CAS straight from the create revision CreateDAG returned — no
// read-back. A GetStep here is a NATS KV direct get, which a lagging replica
// can answer with a stale "step not found" in the window right after the
// create commits at quorum (notably just after a killed node restarts and
// rejoins the direct-get pool). Marking the root Running from the known
// create revision sidesteps that read entirely.
//
// Only on a real CAS conflict — a scheduler sweep can list this DAG between
// the commit and the CAS here and claim a ready root first, the documented
// one-wins-other-retries model — do we re-read to reassess, by which point
// the key provably exists.
//
// Roots that wait on signals need a signals snapshot: with WithDAGID a
// signal can have been delivered before this Submit (buffered), in which
// case the root must be enqueued now rather than strand until the sweep. A
// signal landing after this snapshot is covered by Signal's always-published
// EventSignal — the step records are already committed, so the scheduler's
// re-eval sees the gated root.
//
// Meta is re-read from the stream leader now that the steps exist: a
// runtime ArmBreakpoints that committed after the create is either in this
// read, or its fence pass listed these steps and fenced the roots (the CAS
// below then fails and re-reads). See ArmBreakpoints.
func (d *DAG) dispatchRoots(ctx context.Context, wf *Workflow, recs map[string]StepRecord, revs map[string]uint64) bool {
	meta, _, err := wf.Store.GetMetaLatest(ctx, d.id)
	if err != nil {
		return false
	}
	if meta.Status != DAGStatusRunning {
		// Paused or canceled right after the commit: its owner (Resume,
		// the sweep) dispatches the roots.
		return true
	}
	var sigSnap map[string]SignalRecord
	for _, s := range d.steps {
		if len(s.allDeps()) == 0 && !s.exit && len(s.waitSignalNames()) > 0 {
			sigs, err := wf.Store.ListSignals(ctx, d.id)
			if err != nil {
				return false
			}
			sigSnap = signalMap(sigs)
			break
		}
	}
	ok := true
	for _, s := range d.steps {
		if len(s.allDeps()) != 0 || s.exit {
			continue // exit handlers run after the rest; the scheduler dispatches them
		}
		if !d.dispatchRoot(ctx, wf, meta, s.id, recs, revs[s.id], sigSnap) {
			ok = false
		}
	}
	return ok
}

// dispatchRoot marks one root running and enqueues it, or leaves it pending
// when a gate holds it. It reports false if the root was left pending
// because a write or the enqueue failed.
func (d *DAG) dispatchRoot(ctx context.Context, wf *Workflow, meta DAGMeta, id string, recs map[string]StepRecord, rev uint64, sigSnap map[string]SignalRecord) bool {
	cur := recs[id]
	for attempt := 0; ; attempt++ {
		if cur.Status != StatusPending || cur.Held {
			// A concurrent writer (scheduler sweep, Cancel, Pause) already
			// owns this root's lifecycle; it has enqueued the step or made
			// it ineligible. Either way Submit must not enqueue it again.
			recs[id] = cur
			return true
		}
		if (&DAGState{Meta: meta}).beforeBPBlocks(cur) {
			// Root blocked at an armed before-breakpoint: leave it pending.
			// Write the advisory blocked mark here since no scheduler event
			// fires for a never-enqueued root (best-effort — the mark is
			// never load-bearing, only the computed gate is). The CAS winner
			// also announces the informational bp_hit for live watchers.
			cur.BPBefore = BPStateBlocked
			cur.BPBlockedAt = time.Now().UTC()
			_, err := wf.Store.PutStep(ctx, d.id, id, cur, rev)
			if err == nil {
				_ = publishEvent(ctx, wf.Bus, Event{Kind: EventBPHit, DAGID: d.id,
					StepID: id, BPPosition: BPPositionBefore, BPLabels: cur.BreakBefore})
			}
			recs[id] = cur
			return true
		}
		if (&DAGState{Meta: meta, Signals: sigSnap}).signalBlocks(cur) {
			// Root gated on an undelivered signal: leave it Pending. No
			// advisory mark and no event — waiting state is fully
			// computable from WaitSignals × signal records, and the
			// wake-up comes from Signal's always-published EventSignal
			// (or the leader sweep).
			recs[id] = cur
			return true
		}
		next := cur
		next.Status = StatusRunning
		next.StartedAt = time.Now().UTC()
		runRev, err := wf.Store.PutStep(ctx, d.id, id, next, rev)
		if err == nil {
			recs[id] = next
			if err := enqueueStep(ctx, wf.Enq, next, recs, nil, nil, sigSnap, ""); err != nil {
				// Running but never enqueued: nothing would ever dispatch
				// it (the scheduler and the sweep only dispatch pending
				// steps). Put it back to pending; if that CAS loses, a
				// concurrent writer (Cancel, Pause) owns the step now.
				if _, rerr := wf.Store.PutStep(ctx, d.id, id, cur, runRev); rerr == nil {
					recs[id] = cur
				}
				return false
			}
			return true
		}
		if !errors.Is(err, ErrStaleRevision) || attempt >= 4 {
			return false
		}
		// Lost the race: another writer advanced this root. Re-read fresh
		// state + revision and reassess on the next iteration.
		cur, rev, err = wf.Store.GetStep(ctx, d.id, id)
		if err != nil {
			return false
		}
	}
}

// enqueueStep resolves Ref args against provided results + statuses (nil for
// root-only calls), SigRef args against delivered signals and ExitOutcomeRef
// args against outcome (DAGMeta.Outcome; "" before it is decided), then
// publishes the task envelope via the Enqueuer. rec is the record as stored
// once the step was marked running: it holds the task ID (task_id.go).
// Returns any ResolveArgs error; a cascade-skip signal is a nil-error return
// with the caller expected to mark the step skipped before calling.
func enqueueStep(
	ctx context.Context,
	enq Enqueuer,
	rec StepRecord,
	steps map[string]StepRecord,
	results map[string]json.RawMessage,
	statuses map[string]StepStatus,
	signals map[string]SignalRecord,
	outcome DAGStatus,
) error {
	var rawArgs []json.RawMessage
	if err := json.Unmarshal(rec.ArgsJSON, &rawArgs); err != nil {
		return fmt.Errorf("unmarshal args: %w", err)
	}
	rawArgs, err := resolveExitOutcome(rawArgs, outcome)
	if err != nil {
		return err
	}
	resolved, skip, err := ResolveArgs(rawArgs, results, statuses, signals)
	if err != nil {
		return err
	}
	if skip {
		return nil // caller handles cascade-skip via MarkSkipped
	}
	payload, err := json.Marshal(resolved)
	if err != nil {
		return err
	}
	target, err := resolvePlacementTarget(rec, steps, nil)
	if err != nil {
		return err
	}
	envelope := task.Task{
		ID:          rec.taskID(),
		Name:        rec.FnName,
		Payload:     payload,
		EnqueuedAt:  time.Now().UTC(),
		DAGID:       rec.DAGID,
		StepID:      rec.StepID,
		RetryPolicy: rec.Policy,
		Target:      target,
	}
	return enq.Enqueue(ctx, envelope)
}

// cloneMetaForHook copies the provisional meta's reference fields so a hook
// cannot change what Submit persists.
func cloneMetaForHook(m DAGMeta) DAGMeta {
	m.Labels = slices.Clone(m.Labels)
	if m.DefaultPolicy != nil {
		p := *m.DefaultPolicy
		p.NonRetryableErrorKinds = slices.Clone(p.NonRetryableErrorKinds)
		m.DefaultPolicy = &p
	}
	return m
}
