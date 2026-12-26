package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// DAGStatus is the overall workflow status.
type DAGStatus string

const (
	DAGStatusRunning  DAGStatus = "running"
	DAGStatusDone     DAGStatus = "done"
	DAGStatusFailed   DAGStatus = "failed"
	DAGStatusCanceled DAGStatus = "canceled"
	DAGStatusPausing  DAGStatus = "pausing"
	DAGStatusPaused   DAGStatus = "paused"
	// DAGStatusFinalizing: the DAG's outcome is decided (DAGMeta.Outcome) and
	// its exit handlers (ExitHandler steps) are running or about to run. Only
	// a DAG with exit handlers ever has it. Not terminal: the DAG still holds
	// its exclusive keys, and it becomes done, failed or canceled once every
	// exit handler has ended.
	DAGStatusFinalizing DAGStatus = "finalizing"
)

// BPState is the per-position breakpoint lifecycle persisted on StepRecord.
// "" (zero) = breakpoint not yet hit; blocked = advisory "currently stopped
// here" marker written by the scheduler for observability; released = a
// ResumeBreakpoint passed this breakpoint instance. The gate logic only ever
// reads `released` — the blocked mark is never load-bearing.
type BPState string

const (
	BPStateBlocked  BPState = "blocked"
	BPStateReleased BPState = "released"
)

// BPPosition distinguishes before-execution vs after-execution breakpoints.
type BPPosition string

const (
	BPPositionBefore BPPosition = "before"
	BPPositionAfter  BPPosition = "after"
)

// DAGMeta is the meta record stored in the state store (key: <dag_id>.meta).
type DAGMeta struct {
	ID            string            `json:"id"`
	Status        DAGStatus         `json:"status"`
	CreatedAt     time.Time         `json:"created_at"`
	DefaultPolicy *task.RetryPolicy `json:"default_policy,omitempty"`
	PausedAt      time.Time         `json:"paused_at,omitempty"`
	TerminalSteps []string          `json:"terminal_steps,omitempty"`
	// ActiveBreakpoints is the set of armed breakpoint labels of a DAG
	// submitted by a release before v0.9.0. The gate still reads it, so such
	// DAGs keep stopping where they were armed.
	//
	// Deprecated: read-only. Since v0.9.0 Submit stores WithActiveBreakpoints
	// labels as BeforeLabel/AfterLabel matchers in ArmedMatchers and never
	// writes this field.
	ActiveBreakpoints []string `json:"active_breakpoints,omitempty"`
	// ArmedMatchers are the breakpoints armed for this execution: set at
	// Submit (WithArmedBreakpoints, and WithActiveBreakpoints as label
	// matchers) and changed at runtime only by ArmBreakpoints and
	// DisarmBreakpoints, by CAS on meta. Deduplicated by Key.
	ArmedMatchers []BPMatcher `json:"armed_matchers,omitempty"`
	// Labels are immutable string tags attached at New (WithLabels) and persisted
	// at Submit. Used to query workflow history by topic (ListDAGsByLabels /
	// `ebctl dag ls --label`). Fixed for the DAG's lifetime.
	Labels []string `json:"labels,omitempty"`
	// SubmitID identifies the *DAG whose Submit created this meta. A Submit
	// retried after ErrSubmitUncertain finds its own ID here and knows its
	// earlier commit landed. Empty for DAGs submitted before it existed.
	SubmitID string `json:"submit_id,omitempty"`
	// ExclusiveKeys are the exclusive keys this DAG claimed at Submit
	// (ExclusiveKey). Fixed for the DAG's lifetime; DeleteDAG reads them to
	// remove the key records that still point to the DAG.
	ExclusiveKeys []string `json:"exclusive_keys,omitempty"`
	// ExitHandlers are the IDs of the DAG's exit-handler steps (ExitHandler),
	// fixed at Submit. Cancel reads them here, never from a step list.
	ExitHandlers []string `json:"exit_handlers,omitempty"`
	// Outcome is the decided outcome of a DAG with exit handlers: done,
	// failed or canceled. Written once, by the CAS that moves the meta to
	// DAGStatusFinalizing, and never changed after: every dispatch of an
	// exit handler resolves ExitOutcomeRef from it, so duplicate enqueues
	// carry the same payload. The final status is derived from it.
	Outcome DAGStatus `json:"outcome,omitempty"`
	// FinalizingAt is when the outcome was decided.
	FinalizingAt time.Time `json:"finalizing_at,omitempty"`
	// InputSize is the size in bytes of the DAG's input (WithInput), stored
	// under its own key (GetInput); 0 when the DAG has none. Fixed at
	// Submit.
	InputSize int `json:"input_size,omitempty"`
}

// StepRecord is stored per-step (key: <dag_id>.step.<step_id>).
//
// Dependency model:
//   - Deps: required deps. Step waits until each is terminal. If any ends as
//     failed/skipped AND the args don't contain a RefOrDefault on it, this step
//     is cascade-skipped. Combines Ref-derived deps from args + After() options.
//   - OptionalDeps: "wait for completion but don't cascade on failure."
//     Step waits until each is terminal; failure never causes cascade.
//     Populated by AfterAny() options.
type StepRecord struct {
	DAGID  string `json:"dag_id"`
	StepID string `json:"step_id"`
	// TaskID is the ID of the step's task, and its Nats-Msg-Id. Empty for the
	// default, "<dag_id>:<step_id>"; set for the steps of a DAG with a pinned
	// ID. Fixed when the record is created. See task_id.go.
	TaskID       string          `json:"task_id,omitempty"`
	FnName       string          `json:"fn_name"`
	ArgsJSON     json.RawMessage `json:"args_json"` // JSON array; may contain Refs
	Deps         []string        `json:"deps,omitempty"`
	OptionalDeps []string        `json:"optional_deps,omitempty"`
	Status       StepStatus      `json:"status"`
	Attempt      int             `json:"attempt"`
	ErrorKind    string          `json:"error_kind,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
	Optional     bool            `json:"optional,omitempty"`
	Held         bool            `json:"held,omitempty"`         // held by Pause(); prevents enqueue
	HeldAt       time.Time       `json:"held_at,omitempty"`      // when the hold was applied; age-gates orphan repair
	BreakBefore  []string        `json:"break_before,omitempty"` // breakpoint labels gating execution start (immutable)
	BreakAfter   []string        `json:"break_after,omitempty"`  // breakpoint labels gating direct dependents after done (immutable)
	BPBefore     BPState         `json:"bp_before,omitempty"`    // ""→blocked(advisory)→released(monotonic)
	BPAfter      BPState         `json:"bp_after,omitempty"`
	BPBlockedAt  time.Time       `json:"bp_blocked_at,omitempty"` // advisory; when the blocked mark was written
	// BPFence is the dispatch guard for breakpoints armed at runtime
	// (ArmBreakpoints): "b:<matcher key>" when that matcher arms this step's
	// own before position, "a:<upstream step ID>" when the upstream's after
	// position is armed. persistStatus refuses pending→running while a live
	// token remains; the pure gate honors tokens too, so a scheduler reading
	// an older meta agrees with the guard. Independent from Held: pause and
	// resume never touch it, breakpoint paths never touch Held.
	BPFence []string `json:"bp_fence,omitempty"`
	// WaitSignals: names of external signals this step waits for, ALL of which
	// must be delivered (workflow.Signal) before the step can start. Immutable
	// config, fixed at Submit / dynamic StepOpts. Union of WaitForSignal()
	// options and SignalRef() args.
	WaitSignals []string `json:"wait_signals,omitempty"`
	// ExitHandler marks an exit-handler step: it runs once, after every other
	// step is terminal and the DAG's outcome is decided (DAGStatusFinalizing).
	// Its WaitSignals always holds exitFenceSignal, which nothing delivers: a
	// worker older than this field sees a step waiting on a signal and never
	// dispatches it. New code ignores that name.
	ExitHandler bool              `json:"exit_handler,omitempty"`
	Policy      *task.RetryPolicy `json:"policy,omitempty"` // per-step override
	Placement   *PlacementSpec    `json:"placement,omitempty"`
	WorkerID    string            `json:"worker_id,omitempty"`
	AddedAt     time.Time         `json:"added_at"`
	StartedAt   time.Time         `json:"started_at,omitempty"`
	FinishedAt  time.Time         `json:"finished_at,omitempty"`
}

// IsTerminal returns true if this step's status cannot change anymore.
func (s StepRecord) IsTerminal() bool {
	return s.Status == StatusDone || s.Status == StatusFailed || s.Status == StatusSkipped || s.Status == StatusCanceled
}

// SignalRecord is the durable record of one delivered signal (key:
// <dag_id>.signal.<base64url(name)>). Created exactly once by Signal()
// (first-wins, kv.Create), never mutated, deleted only by DeleteDAG. The
// immutability is load-bearing: duplicate step enqueues are collapsed by
// Nats-Msg-Id dedupe, which requires every enqueue attempt to resolve the
// same payload.
type SignalRecord struct {
	DAGID       string          `json:"dag_id"`
	Name        string          `json:"name"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	DeliveredAt time.Time       `json:"delivered_at"`
}

// DAGState is the in-memory view of a DAG — loaded from the store at scheduler
// evaluation time. All transition methods on DAGState are PURE (return data, no IO).
type DAGState struct {
	Meta    DAGMeta
	Steps   map[string]StepRecord   // stepID -> record
	Signals map[string]SignalRecord // signal name -> delivered record; nil ⇒ none delivered
}

// ReadyToRun returns step IDs whose deps are all `done` (or satisfied-via-default)
// and whose status is `pending` and not held. Used after MarkDone/MarkFailed to
// find next work. Held steps are excluded — they are reserved by Pause().
// Steps blocked at an armed before-breakpoint are excluded until released.
// Steps waiting on undelivered signals are excluded until Signal delivers them.
func (s *DAGState) ReadyToRun() []string {
	var out []string
	for id, step := range s.Steps {
		if step.Status != StatusPending || step.Held || s.beforeBPBlocks(step) || s.signalBlocks(step) ||
			s.exitBlocks(step) {
			continue
		}
		if s.depsSatisfied(step) {
			out = append(out, id)
		}
	}
	return out
}

// exitBlocks is the exit-phase gate. An exit handler runs only once the
// outcome is decided (meta finalizing) and every other step is terminal. A
// step that is not an exit handler never starts once the outcome is decided.
func (s *DAGState) exitBlocks(step StepRecord) bool {
	if step.ExitHandler {
		return s.Meta.Status != DAGStatusFinalizing || !s.bodyTerminal()
	}
	return s.Meta.Status == DAGStatusFinalizing
}

// hasExitHandlers reports whether the DAG declares exit handlers.
func (s *DAGState) hasExitHandlers() bool {
	if len(s.Meta.ExitHandlers) > 0 {
		return true
	}
	for _, step := range s.Steps {
		if step.ExitHandler {
			return true
		}
	}
	return false
}

// bodyTerminal reports whether every step that is not an exit handler is
// terminal. False when there is no such step.
func (s *DAGState) bodyTerminal() bool {
	body := false
	for _, step := range s.Steps {
		if step.ExitHandler {
			continue
		}
		body = true
		if !step.IsTerminal() {
			return false
		}
	}
	return body
}

// bodyOutcome is the outcome the steps that are not exit handlers decide:
// failed if any non-optional one failed or was skipped, else done.
func (s *DAGState) bodyOutcome() DAGStatus {
	for _, step := range s.Steps {
		if !step.ExitHandler && !step.Optional && (step.Status == StatusFailed || step.Status == StatusSkipped) {
			return DAGStatusFailed
		}
	}
	return DAGStatusDone
}

// NeedsExitDecision reports whether a running DAG with exit handlers is ready
// to decide its outcome (every other step terminal), and the outcome.
func (s *DAGState) NeedsExitDecision() (DAGStatus, bool) {
	if s.Meta.Status != DAGStatusRunning || !s.hasExitHandlers() || !s.bodyTerminal() {
		return "", false
	}
	return s.bodyOutcome(), true
}

// StragglersToCancel returns the pending steps of a finalizing DAG that are
// not exit handlers: a step Cancel's list missed, or one added dynamically
// while the outcome was being decided. Nothing will ever run them.
func (s *DAGState) StragglersToCancel() []string {
	if s.Meta.Status != DAGStatusFinalizing {
		return nil
	}
	var out []string
	for id, step := range s.Steps {
		if !step.ExitHandler && step.Status == StatusPending {
			out = append(out, id)
		}
	}
	return out
}

// exitFinalStatus is the final status of a finalizing DAG whose steps are all
// terminal: the decided outcome, except that a done outcome becomes failed
// when a non-optional exit handler did not end done.
func (s *DAGState) exitFinalStatus() DAGStatus {
	outcome := s.Meta.Outcome
	if outcome == "" {
		outcome = s.bodyOutcome()
	}
	if outcome != DAGStatusDone {
		return outcome
	}
	for _, step := range s.Steps {
		if step.ExitHandler && !step.Optional && step.Status != StatusDone {
			return DAGStatusFailed
		}
	}
	return DAGStatusDone
}

// breakpointArmed reports whether any of the step's breakpoint labels is in
// the DAG's active set.
func breakpointArmed(labels, active []string) bool {
	for _, l := range labels {
		if stringSliceContains(active, l) {
			return true
		}
	}
	return false
}

// armedMatcherKeys returns the keys of the armed matchers that select step at
// pos, in ArmedMatchers order.
func (s *DAGState) armedMatcherKeys(step StepRecord, pos BPPosition) []string {
	var keys []string
	for _, m := range s.Meta.ArmedMatchers {
		if m.Position == pos && m.Matches(step) {
			keys = append(keys, m.Key())
		}
	}
	return keys
}

// bpArmed reports whether step's breakpoint at pos is armed: by a legacy
// ActiveBreakpoints label (DAGs from before v0.9.0) or by any armed matcher.
// A matcher can arm a step that declares no labels at all.
func (s *DAGState) bpArmed(step StepRecord, pos BPPosition) bool {
	labels := step.BreakBefore
	if pos == BPPositionAfter {
		labels = step.BreakAfter
	}
	if breakpointArmed(labels, s.Meta.ActiveBreakpoints) {
		return true
	}
	for _, m := range s.Meta.ArmedMatchers {
		if m.Position == pos && m.Matches(step) {
			return true
		}
	}
	return false
}

// beforeBPBlocks: this step must not be enqueued — its before-breakpoint is
// armed and not yet released. Deliberately never consults the advisory
// BPStateBlocked mark; the gate is computed from immutable config (labels and
// step identity × the armed set) plus the monotonic released flag, so racing
// schedulers can only err toward "still blocked". A "b:" fence token arms
// the position even when this state's meta predates the runtime arm.
func (s *DAGState) beforeBPBlocks(step StepRecord) bool {
	return step.BPBefore != BPStateReleased &&
		(s.bpArmed(step, BPPositionBefore) || len(beforeFenceKeys(step)) > 0)
}

// Fence token prefixes (StepRecord.BPFence).
const (
	fenceBeforePrefix = "b:"
	fenceAfterPrefix  = "a:"
)

func beforeFenceToken(matcherKey string) string { return fenceBeforePrefix + matcherKey }
func afterFenceToken(upstreamID string) string  { return fenceAfterPrefix + upstreamID }

// beforeFenceKeys returns the matcher keys of step's "b:" tokens.
func beforeFenceKeys(step StepRecord) []string {
	var keys []string
	for _, tok := range step.BPFence {
		if k, ok := strings.CutPrefix(tok, fenceBeforePrefix); ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// afterFenced reports whether dependent carries an "a:<upstreamID>" token.
func afterFenced(dependent StepRecord, upstreamID string) bool {
	return slices.Contains(dependent.BPFence, afterFenceToken(upstreamID))
}

// afterFenceUpstreams returns the set of upstream IDs named by "a:" tokens
// across all steps: the steps whose after position a runtime arm fenced.
func (s *DAGState) afterFenceUpstreams() map[string]bool {
	var out map[string]bool
	for _, step := range s.Steps {
		for _, tok := range step.BPFence {
			if up, ok := strings.CutPrefix(tok, fenceAfterPrefix); ok {
				if out == nil {
					out = map[string]bool{}
				}
				out[up] = true
			}
		}
	}
	return out
}

// afterGates: dep (a done step) keeps dependent from starting, either by its
// own armed after-breakpoint or by an "a:" token on dependent. Both yield to
// the monotonic released flag on dep.
func (s *DAGState) afterGates(dep, dependent StepRecord) bool {
	return s.afterBPHolds(dep) ||
		(dep.Status == StatusDone && dep.BPAfter != BPStateReleased && afterFenced(dependent, dep.StepID))
}

// afterBPHolds: this done step's after-breakpoint is armed and not released,
// so its direct dependents must not start. Gates only StatusDone — failed/
// skipped/canceled parents propagate normally (cascade-skip or RefOrDefault).
func (s *DAGState) afterBPHolds(step StepRecord) bool {
	return step.Status == StatusDone && step.BPAfter != BPStateReleased &&
		s.bpArmed(step, BPPositionAfter)
}

// signalBlocks: this step must not be enqueued — it declares wait-signals and
// at least one has not been delivered. Computed from immutable config
// (WaitSignals, fixed at Submit/StepOpts) plus the durable, monotonic signal
// records; a nil Signals map errs toward "still blocked", the safe direction
// for racing schedulers. Independent from the Held fence and the breakpoint
// gates — the three fences compose and are released separately.
func (s *DAGState) signalBlocks(step StepRecord) bool {
	for _, name := range step.WaitSignals {
		if name == exitFenceSignal {
			continue // old-worker fence only; exitBlocks is the real gate
		}
		if _, ok := s.Signals[name]; !ok {
			return true
		}
	}
	return false
}

// WaitingOnSignals returns IDs of pending steps that have "arrived at the
// signal gate": every dependency is satisfied and only undelivered signals
// keep them from running. Steps still waiting on deps are not reported.
func (s *DAGState) WaitingOnSignals() []string {
	var out []string
	for id, step := range s.Steps {
		if step.Status != StatusPending || !s.signalBlocks(step) {
			continue
		}
		if s.depsSatisfied(step) {
			out = append(out, id)
		}
	}
	return out
}

// BlockedAtBefore returns IDs of pending steps currently stopped AT their
// before-breakpoint: deps satisfied (including upstream after-gates) and the
// gate armed. A step behind an unfinished or after-gated dep is not yet
// "stopped here" — it hasn't arrived at its own breakpoint.
func (s *DAGState) BlockedAtBefore() []string {
	var out []string
	for id, step := range s.Steps {
		if step.Status != StatusPending || !s.beforeBPBlocks(step) || s.exitBlocks(step) {
			// An exit handler arrives at its breakpoint only once the
			// outcome is decided and every other step has ended.
			continue
		}
		if s.depsSatisfied(step) {
			out = append(out, id)
		}
	}
	return out
}

// HoldingAtAfter returns IDs of done steps whose after-breakpoint gate is
// currently active (holding their direct dependents): armed in meta, or
// fenced by an "a:" token on a dependent.
func (s *DAGState) HoldingAtAfter() []string {
	fenced := s.afterFenceUpstreams()
	var out []string
	for id, step := range s.Steps {
		if s.afterBPHolds(step) ||
			(fenced[id] && step.Status == StatusDone && step.BPAfter != BPStateReleased) {
			out = append(out, id)
		}
	}
	return out
}

// HasInFlightSteps returns true if any step in the DAG is currently running.
// Used to determine whether pausing can skip directly to paused.
func (s *DAGState) HasInFlightSteps() bool {
	for _, step := range s.Steps {
		if step.Status == StatusRunning {
			return true
		}
	}
	return false
}

// AllStepsTerminal returns true when every step in the DAG is in a terminal
// status (done/failed/skipped/canceled). Returns false if there are no steps.
func (s *DAGState) AllStepsTerminal() bool {
	if len(s.Steps) == 0 {
		return false
	}
	for _, step := range s.Steps {
		if !step.IsTerminal() {
			return false
		}
	}
	return true
}

// DeriveFinalStatus returns the overall DAG final status based on step results.
// Only meaningful when AllStepsTerminal() is true.
// Returns DAGStatusFailed if any non-optional step is failed or skipped,
// otherwise DAGStatusDone.
func (s *DAGState) DeriveFinalStatus() DAGStatus {
	if s.hasExitHandlers() {
		return s.exitFinalStatus()
	}
	for _, step := range s.Steps {
		if !step.Optional && (step.Status == StatusFailed || step.Status == StatusSkipped) {
			return DAGStatusFailed
		}
	}
	return DAGStatusDone
}

// CanPause returns true if the DAG can accept a pause request.
// Must be running (not already pausing/paused/terminal).
func (s *DAGState) CanPause() bool {
	return s.Meta.Status == DAGStatusRunning
}

// CanResume returns true if the DAG can accept a resume request.
// Must be paused or pausing.
func (s *DAGState) CanResume() bool {
	return s.Meta.Status == DAGStatusPaused || s.Meta.Status == DAGStatusPausing
}

// depsSatisfied: all deps (required + optional) are terminal (done/failed/skipped)
// and none is holding at an armed after-breakpoint. A failed/skipped required dep
// is fine for scheduling here — the scheduler's ResolveArgs + cascadeSkipFrom
// decide whether to cascade or substitute default.
func (s *DAGState) depsSatisfied(step StepRecord) bool {
	for _, dep := range step.Deps {
		d, ok := s.Steps[dep]
		if !ok || !d.IsTerminal() || s.afterGates(d, step) {
			return false
		}
	}
	for _, dep := range step.OptionalDeps {
		d, ok := s.Steps[dep]
		if !ok || !d.IsTerminal() || s.afterGates(d, step) {
			return false
		}
	}
	return true
}

// MarkDone transitions a step to `done` status (caller must also PutResult in the store).
// Returns step IDs that became ReadyToRun as a result.
func (s *DAGState) MarkDone(stepID string) ([]string, error) {
	step, ok := s.Steps[stepID]
	if !ok {
		return nil, ErrStepNotFound
	}
	if step.IsTerminal() {
		// Idempotent for done. A terminal step never moves to another
		// terminal status: a late "done" (a duplicate delivery) for a
		// failed, skipped or canceled step changes nothing.
		return nil, nil
	}
	step.Status = StatusDone
	step.FinishedAt = time.Now().UTC()
	s.Steps[stepID] = step
	return s.ReadyToRun(), nil
}

// MarkFailed transitions to `failed` (idempotent) and cascade-skips all downstream
// steps whose required deps are unsatisfied by the failure. Returns (newlyReady, newlySkipped).
// A step that is already done, skipped or canceled is left unchanged.
func (s *DAGState) MarkFailed(stepID, errorKind, errorMessage string) (newlyReady, newlySkipped []string, err error) {
	step, ok := s.Steps[stepID]
	if !ok {
		return nil, nil, ErrStepNotFound
	}
	if step.IsTerminal() && step.Status != StatusFailed {
		// A terminal step never moves to another terminal status: a late
		// failure (a duplicate delivery) of a done step changes nothing and
		// cascades nothing.
		return nil, nil, nil
	}
	if step.Status != StatusFailed {
		step.Status = StatusFailed
		step.ErrorKind = errorKind
		step.ErrorMessage = errorMessage
		step.FinishedAt = time.Now().UTC()
		s.Steps[stepID] = step
	}
	cascaded := s.cascadeSkipFrom(stepID)
	return s.ReadyToRun(), cascaded, nil
}

// MarkSkipped transitions to `skipped` (idempotent) and cascade-skips downstream.
// A step that is already done, failed or canceled is left unchanged.
func (s *DAGState) MarkSkipped(stepID string) ([]string, error) {
	step, ok := s.Steps[stepID]
	if !ok {
		return nil, ErrStepNotFound
	}
	if step.IsTerminal() && step.Status != StatusSkipped {
		return nil, nil // terminal is final; see MarkFailed
	}
	if step.Status != StatusSkipped {
		step.Status = StatusSkipped
		step.FinishedAt = time.Now().UTC()
		s.Steps[stepID] = step
	}
	cascaded := s.cascadeSkipFrom(stepID)
	return cascaded, nil
}

// cascadeSkipFrom walks down from a failed/skipped step and cascade-skips every
// dependent that was waiting on it in a required way. Transitive.
func (s *DAGState) cascadeSkipFrom(rootID string) []string {
	var skipped []string
	queue := []string{rootID}
	seen := map[string]bool{rootID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for otherID, other := range s.Steps {
			if other.Status != StatusPending && other.Status != StatusRunning {
				continue
			}
			if !stringSliceContains(other.Deps, cur) {
				continue
			}
			if hasRefMode(other.ArgsJSON, cur, RefModeOrDefault) {
				continue // RefOrDefault handles the failure gracefully
			}
			other.Status = StatusSkipped
			other.FinishedAt = time.Now().UTC()
			s.Steps[otherID] = other
			skipped = append(skipped, otherID)
			if !seen[otherID] {
				seen[otherID] = true
				queue = append(queue, otherID)
			}
		}
	}
	return skipped
}

// hasRefMode returns true if argsJSON contains a Ref with the given mode pointing at targetStepID.
func hasRefMode(argsJSON json.RawMessage, targetStepID string, mode RefMode) bool {
	var rawArgs []json.RawMessage
	if err := json.Unmarshal(argsJSON, &rawArgs); err != nil {
		return false
	}
	for _, raw := range rawArgs {
		if ref, ok := DecodeRef(raw); ok {
			if ref.StepID == targetStepID && ref.Mode == mode {
				return true
			}
		}
	}
	return false
}

// AddStep inserts a new step record into the state (used for dynamic DAGs).
// Returns error on duplicate ID.
func (s *DAGState) AddStep(rec StepRecord) error {
	if _, exists := s.Steps[rec.StepID]; exists {
		return ErrDuplicateStep
	}
	if rec.Status == "" {
		rec.Status = StatusPending
	}
	if rec.AddedAt.IsZero() {
		rec.AddedAt = time.Now().UTC()
	}
	s.Steps[rec.StepID] = rec
	return nil
}

// Terminal returns (status, done). done is true if all steps are in terminal states.
func (s *DAGState) Terminal() (DAGStatus, bool) {
	allTerminal := true
	hasFailure := false
	for _, step := range s.Steps {
		if !step.IsTerminal() {
			allTerminal = false
		}
		if !step.Optional && (step.Status == StatusFailed || step.Status == StatusSkipped) {
			hasFailure = true
		}
	}
	if !allTerminal {
		return DAGStatusRunning, false
	}
	if s.hasExitHandlers() {
		// Final only after the outcome is decided: the exit handlers can't
		// have run before that.
		if s.Meta.Status != DAGStatusFinalizing {
			return DAGStatusRunning, false
		}
		return s.exitFinalStatus(), true
	}
	if s.Meta.Status == DAGStatusCanceled {
		return DAGStatusCanceled, true
	}
	if s.Meta.Status == DAGStatusPausing || s.Meta.Status == DAGStatusPaused {
		return DAGStatusRunning, false
	}
	if hasFailure {
		return DAGStatusFailed, true
	}
	return DAGStatusDone, true
}

func stringSliceContains(ss []string, x string) bool {
	for _, s := range ss {
		if s == x {
			return true
		}
	}
	return false
}
