package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Scheduler consumes completion + step-added events, advances DAG state, and
// enqueues newly-ready steps. Every worker starts one; leader gating via
// Workflow.Elector ensures at-most-one processes events at a time across workers;
// within a single scheduler, mu serializes event handling to avoid CAS races.
//
// On a false→true edge of IsLeader(), the scheduler runs a full sweep of all
// in-flight DAGs to re-enqueue any ready-but-stranded steps.
type Scheduler struct {
	wf *Workflow
	mu sync.Mutex

	leaderMu     sync.Mutex
	wasLeader    bool
	sweepRunning bool

	// resent holds the running steps the last sweep found to have a task
	// (resendPass). Guarded by mu.
	resent map[resendKey]struct{}
}

// Run subscribes to all DAG.>.completed.> and DAG.>.step-added.> events and
// dispatches them. Also spawns a leadership watcher that triggers a sweep on
// every false→true edge of IsLeader(). Blocks until ctx is done.
func (s *Scheduler) Run(ctx context.Context) error {
	sub, err := s.wf.Bus.Subscribe(ctx, "DAG.>", func(ev Event) {
		s.onEvent(ctx, ev)
	})
	if err != nil {
		return fmt.Errorf("scheduler: subscribe: %w", err)
	}
	go s.watchLeadership(ctx)
	<-ctx.Done()
	_ = sub.Stop()
	return nil
}

// watchLeadership polls IsLeader() every SweepCheckInterval and triggers a
// sweep on each false→true edge (immediate recovery on takeover) plus every
// SweepInterval while leadership is held, so crash/lost-event repair
// (pausing→paused, paused→finalized, orphaned holds) does not depend on
// leadership transitions. Initial state is wasLeader=false, so a scheduler
// that starts as leader performs a startup sweep on its very first tick.
func (s *Scheduler) watchLeadership(ctx context.Context) {
	poll := s.wf.SweepCheckInterval
	if poll <= 0 {
		poll = 5 * time.Second
	}
	sweepEvery := s.wf.SweepInterval
	if sweepEvery <= 0 {
		sweepEvery = time.Minute
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	var lastSweep time.Time // zero ⇒ Since() is huge ⇒ first leader tick sweeps
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			isLeader := s.wf.Elector.IsLeader()
			s.leaderMu.Lock()
			edge := isLeader && !s.wasLeader
			s.wasLeader = isLeader
			due := isLeader && (edge || time.Since(lastSweep) >= sweepEvery)
			start := due && !s.sweepRunning
			if start {
				s.sweepRunning = true
				lastSweep = time.Now()
			}
			s.leaderMu.Unlock()
			if start {
				go s.runSweep(ctx)
			}
		}
	}
}

// runSweep wraps sweep with overlap guard + per-sweep timeout.
func (s *Scheduler) runSweep(ctx context.Context) {
	defer func() {
		s.leaderMu.Lock()
		s.sweepRunning = false
		s.leaderMu.Unlock()
	}()
	timeout := s.wf.SweepTimeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	sweepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_ = s.sweep(sweepCtx)
}

// sweep lists every running DAG in the store, loads its state, and re-enqueues
// any steps that are ready but stranded (Pending with all deps terminal).
// Idempotent: persistStatus + Nats-Msg-Id dedupe prevent duplicate work even
// if event-driven scheduling is already running for the same DAG.
func (s *Scheduler) sweep(ctx context.Context) error {
	dags, err := s.wf.Store.ListDAGs(ctx)
	if err != nil {
		return err
	}
	resend := s.newResendPass()
	defer resend.finish()
	for _, dag := range dags {
		switch dag.Status {
		case DAGStatusRunning:
			state, err := s.loadState(ctx, dag.ID)
			if err != nil {
				continue
			}
			// Leader meta, read after the step list: a disarm whose meta write
			// this replica has not applied yet must not keep the DAG idle
			// (stale matchers make ReadyToRun empty, so enqueueReady would
			// never take its own leader read).
			if err := s.refreshMeta(ctx, state); err != nil {
				continue
			}
			// Repair: a held step under a running meta means Pause crashed
			// between fencing and its meta write (or Resume crashed between
			// its meta write and releasing) — nothing else will ever release
			// it and the DAG stalls. Age-gated so an in-progress Pause is
			// never unfenced.
			// Repair: a fence token left by a DisarmBreakpoints or release
			// that crashed before its token cleanup. persistStatus honors
			// tokens, so nothing else would ever clear it.
			repaired := s.releaseOrphanedHolds(ctx, dag.ID, state)
			if releaseOrphanedBPFences(ctx, s.wf.Store, dag.ID, state) {
				repaired = true
			}
			if repaired {
				if state, err = s.loadState(ctx, dag.ID); err != nil {
					continue
				}
				if err := s.refreshMeta(ctx, state); err != nil {
					continue
				}
			}
			s.mu.Lock()
			// Repair: a step marked running by a scheduler (or Submit) that
			// died before it enqueued the task.
			resend.run(ctx, state)
			ready := state.ReadyToRun()
			err = s.enqueueReady(ctx, state, ready)
			s.markBlockedBreakpoints(ctx, state)
			// Repair: every other step is terminal but the exit-handler
			// outcome was never decided (the last completion event was
			// lost, or its handler died before the decision).
			if err == nil {
				err = s.advanceExit(ctx, state)
			}
			// Repair: every step is terminal but the meta is still running,
			// because the last completion event was lost (its handling kept
			// failing past EventRetryWindow, or a publish was lost). Nothing
			// else would ever finalize it.
			if err == nil {
				err = s.maybeFinalize(ctx, state)
			}
			s.mu.Unlock()
			_ = err

		case DAGStatusFinalizing:
			// Repair for a DAG whose outcome is decided: cancel steps that
			// Cancel's list missed, dispatch exit handlers whose dispatch
			// was lost, and write the final status once they have all
			// ended (a lost last completion event).
			state, err := s.loadState(ctx, dag.ID)
			if err != nil {
				continue
			}
			if err := s.refreshMeta(ctx, state); err != nil {
				continue
			}
			if releaseOrphanedBPFences(ctx, s.wf.Store, dag.ID, state) {
				if state, err = s.loadState(ctx, dag.ID); err != nil {
					continue
				}
				if err := s.refreshMeta(ctx, state); err != nil {
					continue
				}
			}
			s.mu.Lock()
			resend.run(ctx, state) // as above: a body step or an exit handler
			err = s.advanceExit(ctx, state)
			s.markBlockedBreakpoints(ctx, state)
			if err == nil {
				err = s.maybeFinalize(ctx, state)
			}
			s.mu.Unlock()
			_ = err

		case DAGStatusPausing:
			// D-16: Recovery for leader crash while pausing — transition to
			// paused. Re-fence first so dynamically-added stragglers are held
			// and the in-flight decision is made on a fresh, stable view.
			inFlight, err := fencePendingSteps(ctx, s.wf.Store, dag.ID, true)
			if err != nil {
				continue // transient; retry next sweep
			}
			if inFlight {
				// Still draining. A running step with no task would never
				// end, and the DAG would never be paused.
				if state, err := s.loadState(ctx, dag.ID); err == nil {
					s.mu.Lock()
					resend.run(ctx, state)
					s.mu.Unlock()
				}
				continue
			}
			meta, rev, err := s.wf.Store.GetMeta(ctx, dag.ID)
			if err != nil {
				continue
			}
			if meta.Status != DAGStatusPausing {
				continue // concurrent writer changed it
			}
			meta.Status = DAGStatusPaused
			meta.PausedAt = time.Now().UTC()
			_ = s.wf.Store.PutMeta(ctx, dag.ID, meta, rev) // CAS; benign fail on race

		case DAGStatusPaused:
			// D-18: Skip non-terminal paused DAGs — zero CPU.
			// D-17: Auto-finalize if all steps are terminal (repair-only —
			// the primary path is finalizeDAG in the event pipeline).
			// Can't use state.Terminal() here: it returns (running,false)
			// when meta is paused (by design). Check steps directly, then
			// decide from a settled read (#62): a step in flight when the
			// DAG paused can add a step and end while loadState reads.
			state, err := s.loadState(ctx, dag.ID)
			if err != nil {
				continue
			}
			if !state.AllStepsTerminal() {
				continue // not all terminal — skip (zero CPU per D-18)
			}
			s.mu.Lock()
			_ = s.finalizeStored(ctx, dag.ID) // CAS; benign fail on race
			s.mu.Unlock()

		default:
			continue // done/failed/canceled — existing behavior
		}
	}
	return nil
}

func (s *Scheduler) onEvent(ctx context.Context, ev Event) {
	if !s.wf.Elector.IsLeader() {
		if ev.Nak != nil {
			_ = ev.Nak()
		}
		return
	}
	// Serialize intra-process event handling so CAS on step records doesn't race
	// between concurrent event deliveries. Cross-process serialization is the
	// user's LeaderElector responsibility.
	s.mu.Lock()
	err := s.handleEvent(ctx, ev)
	s.mu.Unlock()
	s.settleEvent(ev, err)
}

// settleEvent acks a handled event and redelivers one whose handling failed.
// An ack after a failure would lose the event for good: a lost completion of
// the last step left its DAG running forever. Replaying an event is safe:
// every transition it drives is idempotent (MarkX, the persistStatus CAS, and
// the Nats-Msg-Id dedupe of step enqueues), so work done before the failure
// is not done twice.
//
// Redelivery is bounded so a poison event cannot loop forever: an error for a
// deleted DAG is acked at once, and any other error is acked once the event is
// older than Workflow.EventRetryWindow. From then on the sweep repairs the DAG
// (re-enqueue of ready steps, finalization).
func (s *Scheduler) settleEvent(ev Event, err error) {
	if err == nil || errors.Is(err, ErrDAGNotFound) {
		if ev.Ack != nil {
			_ = ev.Ack()
		}
		return
	}
	log := s.wf.logger().With("dag_id", ev.DAGID, "step_id", ev.StepID, "kind", ev.Kind, "err", err)
	if !ev.PublishedAt.IsZero() && time.Since(ev.PublishedAt) < s.wf.eventRetryWindow() && ev.Nak != nil {
		log.Warn("workflow scheduler: handling an event failed; redelivering it")
		_ = ev.Nak()
		return
	}
	log.Error("workflow scheduler: handling an event failed; dropping it, the sweep repairs the DAG")
	if ev.Ack != nil {
		_ = ev.Ack()
	}
}

// handleEvent is the glue between the pure state machine and IO. It:
//  1. Loads the DAG state from the store
//  2. Applies the event (MarkDone / MarkFailed on the state)
//  3. For each newly-ready step, resolves args and enqueues
//  4. Writes back updated step records
//  5. Finalizes the DAG meta status if terminal
//
// The state-machine transitions themselves (MarkDone/MarkFailed/cascadeSkipFrom)
// are exercised in state_test.go against an in-memory DAGState — this function
// is tested in scheduler_test.go with fake store + bus + enqueuer.
func (s *Scheduler) handleEvent(ctx context.Context, ev Event) error {
	state, err := s.loadState(ctx, ev.DAGID)
	if err != nil {
		return err
	}
	// Canceled and fully paused DAGs — gate ALL events (no processing).
	if state.Meta.Status == DAGStatusCanceled || state.Meta.Status == DAGStatusPaused {
		return nil
	}
	// Pausing DAGs: gate step-added and signal events (no new work — and no
	// finalize check — during drain), but allow completion events through so
	// the pausing→paused auto-transition in onCompleted can fire when the last
	// in-flight step finishes (D-13). A gated signal is not lost: its record
	// is durable, and Resume's re-evaluation (or the sweep) picks it up.
	if state.Meta.Status == DAGStatusPausing &&
		(ev.Kind == EventStepAdded || ev.Kind == EventSignal) {
		return nil
	}
	switch ev.Kind {
	case EventCompleted:
		return s.onCompleted(ctx, state, ev)
	case EventStepAdded:
		return s.onStepAdded(ctx, state)
	case EventResumed:
		return s.onResumed(ctx, state)
	case EventSignal:
		// Scheduling-relevant: the durable signal record was created before
		// this event was published, so a plain readiness re-evaluation (the
		// step-added path) sees the opened gate.
		return s.onStepAdded(ctx, state)
	case EventBPHit, EventBPResumed:
		// Informational only (ebctl dag watch); nothing to schedule. Ack.
		return nil
	}
	return nil
}

// onResumed handles EventResumed. Before re-evaluating ready steps it re-applies
// cascade-skip for any failed/skipped step: completion events that arrived while
// the DAG was paused were gated, so After()-linked dependents never got
// cascade-skipped (Ref-linked ones are covered by ResolveArgs at enqueue time).
func (s *Scheduler) onResumed(ctx context.Context, state *DAGState) error {
	// DisarmBreakpoints and every release publish EventResumed. Re-read meta
	// from the leader so a disarm is seen even when this scheduler's replica
	// lags: with the old matchers ReadyToRun is empty and enqueueReady would
	// skip its own leader read, leaving the step waiting for another event.
	if err := s.refreshMeta(ctx, state); err != nil {
		return err
	}
	for id, step := range state.Steps {
		if step.Status != StatusFailed && step.Status != StatusSkipped {
			continue
		}
		for _, skipped := range state.cascadeSkipFrom(id) {
			if err := s.persistSkipped(ctx, state.Meta.ID, skipped); err != nil {
				return err
			}
		}
	}
	return s.onStepAdded(ctx, state)
}

func (s *Scheduler) onCompleted(ctx context.Context, state *DAGState, ev Event) error {
	if _, exists := state.Steps[ev.StepID]; !exists {
		return ErrStepNotFound
	}
	// Advance the pure state machine and collect cascade side effects.
	// The hook may have already written the status to the store before this
	// event arrived, so MarkX returns nil newlyReady on the idempotent path.
	// We always re-compute ReadyToRun after applying the transition.
	var newlySkipped []string
	switch ev.Status {
	case StatusDone:
		_, _ = state.MarkDone(ev.StepID)
	case StatusFailed:
		_, newlySkipped, _ = state.MarkFailed(ev.StepID, ev.ErrorKind, ev.ErrorMessage)
	case StatusSkipped:
		newlySkipped, _ = state.MarkSkipped(ev.StepID)
	default:
		return fmt.Errorf("scheduler: unknown completion status %q", ev.Status)
	}
	newlyReady := state.ReadyToRun()
	for _, skipped := range newlySkipped {
		if err := s.persistSkipped(ctx, ev.DAGID, skipped); err != nil {
			return err
		}
	}

	// Enqueue newly ready steps. Build a results/statuses snapshot for ResolveArgs.
	if err := s.enqueueReady(ctx, state, newlyReady); err != nil {
		return err
	}
	// Advisory observability marks for steps now stopped at a breakpoint.
	s.markBlockedBreakpoints(ctx, state)
	// Exit handlers: decide the outcome once every other step is terminal,
	// cancel stragglers of a decided DAG, dispatch the exit handlers.
	if err := s.advanceExit(ctx, state); err != nil {
		return err
	}

	// ----- pausing→paused auto-transition (SG-04) -----
	if state.Meta.Status == DAGStatusPausing {
		// Re-fence before declaring quiescence: steps added dynamically during
		// the drain get held here, and the fresh observation (not the stale
		// event-time snapshot) decides whether the drain is complete.
		inFlight, err := fencePendingSteps(ctx, s.wf.Store, state.Meta.ID, true)
		if err != nil {
			return err
		}
		if inFlight {
			return nil // still draining
		}
		meta, rev, err := s.wf.Store.GetMeta(ctx, state.Meta.ID)
		if err != nil {
			return err
		}
		if meta.Status != DAGStatusPausing {
			return nil // concurrent Resume or Cancel changed it; benign (D-14)
		}
		meta.Status = DAGStatusPaused
		meta.PausedAt = time.Now().UTC()
		if err := s.wf.Store.PutMeta(ctx, state.Meta.ID, meta, rev); err != nil {
			if errors.Is(err, ErrStaleRevision) {
				return nil // benign CAS race (Resume won) — sweep handles it
			}
			return err
		}
		// If all steps are already terminal, finalize immediately instead of
		// staying paused (all-terminal paused DAG should be done/failed).
		if state.AllStepsTerminal() {
			return s.finalizeDAG(ctx, state)
		}
		return nil
	}
	// ----- end pausing→paused -----

	// Finalize DAG if all terminal.
	return s.maybeFinalize(ctx, state)
}

func (s *Scheduler) onStepAdded(ctx context.Context, state *DAGState) error {
	if err := s.enqueueReady(ctx, state, state.ReadyToRun()); err != nil {
		return err
	}
	// Advisory observability marks for steps now stopped at a breakpoint.
	s.markBlockedBreakpoints(ctx, state)
	if err := s.advanceExit(ctx, state); err != nil {
		return err
	}
	// If this is a resume and all steps are already terminal, finalize.
	if state.AllStepsTerminal() {
		return s.finalizeDAG(ctx, state)
	}
	return nil
}

// enqueueReady resolves args and publishes task envelopes for each ready step.
// If arg resolution returns cascade-skip, we mark the step skipped instead.
func (s *Scheduler) enqueueReady(ctx context.Context, state *DAGState, ready []string) error {
	if len(ready) == 0 || state.Meta.Status == DAGStatusCanceled ||
		state.Meta.Status == DAGStatusPausing ||
		state.Meta.Status == DAGStatusPaused {
		return nil
	}
	// The step list was read before this point; now read meta from the
	// leader and keep only steps still ready under it. A direct-get meta can
	// predate a runtime ArmBreakpoints, and this read is what lets that
	// arm's single fence pass suffice (see the argument on ArmBreakpoints).
	// Paid only when something would be dispatched.
	if err := s.refreshMeta(ctx, state); err != nil {
		return err
	}
	if state.Meta.Status != DAGStatusRunning && state.Meta.Status != DAGStatusFinalizing {
		return nil
	}
	stillReady := state.ReadyToRun()
	ready = slices.DeleteFunc(slices.Clone(ready), func(id string) bool {
		return !slices.Contains(stillReady, id)
	})
	if len(ready) == 0 {
		return nil
	}
	results, statuses, err := s.snapshotUpstream(ctx, state)
	if err != nil {
		return err
	}
	for _, id := range ready {
		// Transition to running in the store (CAS). If a concurrent writer
		// (e.g. workflow.Cancel) already wrote a terminal status, we must not
		// enqueue the step — our snapshot of it is stale. Dispatch the record
		// as stored, not the snapshot: it holds the task ID that any other
		// dispatcher of this step uses.
		rec, rev, err := s.writeStatus(ctx, state.Meta.ID, id, StatusRunning)
		if err != nil {
			if errors.Is(err, errStepNotEnqueueable) {
				continue
			}
			return err
		}
		// Keep the in-memory view in step with the write: a later
		// ReadyToRun in the same pass (advanceExit) must not dispatch the
		// step again.
		state.Steps[id] = rec
		if err := s.dispatch(ctx, state, rec, results, statuses, s.wf.Enq); err != nil {
			// Running with no task: nothing would dispatch it again. rev 0
			// means another scheduler marked it running, and owns it.
			if rev != 0 && putBackPending(ctx, s.wf, rec, rev) {
				rec.Status = StatusPending
				state.Steps[id] = rec
			}
			return err
		}
	}
	return nil
}

// snapshotUpstream collects result bytes + statuses for all completed upstream steps.
func (s *Scheduler) snapshotUpstream(ctx context.Context, state *DAGState) (map[string]json.RawMessage, map[string]StepStatus, error) {
	results := map[string]json.RawMessage{}
	statuses := map[string]StepStatus{}
	for id, step := range state.Steps {
		statuses[id] = step.Status
		if step.Status == StatusDone {
			data, err := s.wf.Store.GetResult(ctx, state.Meta.ID, id)
			if err != nil {
				return nil, nil, err
			}
			results[id] = data
		}
	}
	return results, statuses, nil
}

// persistStatus CAS-updates a step's status in the store. Retries on stale.
// Returns errStepNotEnqueueable when the stored record is terminal (a terminal
// record never changes), or is held by Pause (held→running refused — the
// step-level pause fence) — callers must treat this as "don't enqueue" (or,
// for a cascade skip, "already ended") rather than a silent no-op.
func (s *Scheduler) persistStatus(ctx context.Context, dagID, stepID string, status StepStatus) error {
	_, _, err := s.writeStatus(ctx, dagID, stepID, status)
	return err
}

// writeStatus is persistStatus, and returns the record as stored with its
// revision. Revision 0 means this call wrote nothing: the record already had
// status.
func (s *Scheduler) writeStatus(ctx context.Context, dagID, stepID string, status StepStatus) (StepRecord, uint64, error) {
	for attempt := 0; attempt < 5; attempt++ {
		rec, rev, err := s.wf.Store.GetStep(ctx, dagID, stepID)
		if err != nil {
			return StepRecord{}, 0, err
		}
		if rec.Status == status {
			return rec, 0, nil // already set
		}
		if rec.Held && status == StatusRunning {
			return StepRecord{}, 0, errStepNotEnqueueable
		}
		if status == StatusRunning && len(rec.BPFence) > 0 {
			// The breakpoint dispatch guard. A runtime arm that wrote its
			// token before this CAS wins; one that writes after it finds the
			// step running and reports it Missed.
			live, err := liveFenceTokens(ctx, s.wf.Store, dagID, rec)
			if err != nil {
				return StepRecord{}, 0, err
			}
			if len(live) > 0 {
				return StepRecord{}, 0, errStepNotEnqueueable
			}
			rec.BPFence = nil // every token was void (released); drop them
		}
		if rec.IsTerminal() {
			// Terminal is final, skipped included: a cascade computed from a
			// stale in-memory state must not turn a done step into skipped.
			return StepRecord{}, 0, errStepNotEnqueueable
		}
		rec.Status = status
		if status == StatusRunning && rec.StartedAt.IsZero() {
			rec.StartedAt = time.Now().UTC()
		}
		rev, err = s.wf.Store.PutStep(ctx, dagID, stepID, rec, rev)
		if err == nil {
			return rec, rev, nil
		}
		if !errors.Is(err, ErrStaleRevision) {
			return StepRecord{}, 0, err
		}
	}
	return StepRecord{}, 0, ErrStaleRevision
}

// persistSkipped writes a cascade skip. A step whose stored record is already
// terminal (it ended before the cascade reached it, or the cascade came from
// a stale in-memory state) keeps its status: that is not an error.
func (s *Scheduler) persistSkipped(ctx context.Context, dagID, stepID string) error {
	err := s.persistStatus(ctx, dagID, stepID, StatusSkipped)
	if errors.Is(err, errStepNotEnqueueable) {
		return nil
	}
	return err
}

// markBlockedBreakpoints CAS-writes advisory BPBefore/BPAfter=blocked (+
// BPBlockedAt) marks for steps currently stopped at an armed breakpoint, so
// the raw step record is self-describing for operators (ebctl). The marks are
// NEVER read by the gate logic (beforeBPBlocks/afterBPHolds compute from
// immutable config + the monotonic released flag), so losing a CAS race or
// crashing before writing them cannot affect correctness. Best-effort: gives
// up silently after a few stale retries.
func (s *Scheduler) markBlockedBreakpoints(ctx context.Context, state *DAGState) {
	markBlockedBreakpoints(ctx, s.wf, state)
}

// markBlockedBreakpoints is the scheduler-independent body, shared with
// ArmBreakpoints (a runtime arm wakes no scheduler, so it writes the marks
// and bp_hit events itself).
func markBlockedBreakpoints(ctx context.Context, wf *Workflow, state *DAGState) {
	now := time.Now().UTC()
	mark := func(stepID string, pos BPPosition) {
		for attempt := 0; attempt < 3; attempt++ {
			rec, rev, err := wf.Store.GetStep(ctx, state.Meta.ID, stepID)
			if err != nil {
				return
			}
			// Re-verify on the fresh read: never clobber a released flag, and
			// only mark records still in the position's expected status.
			var labels []string
			switch pos {
			case BPPositionBefore:
				if rec.Status != StatusPending || rec.BPBefore != "" {
					return
				}
				rec.BPBefore = BPStateBlocked
				labels = rec.BreakBefore
			case BPPositionAfter:
				if rec.Status != StatusDone || rec.BPAfter != "" {
					return
				}
				rec.BPAfter = BPStateBlocked
				labels = rec.BreakAfter
			}
			if rec.BPBlockedAt.IsZero() {
				rec.BPBlockedAt = now
			}
			_, err = wf.Store.PutStep(ctx, state.Meta.ID, stepID, rec, rev)
			if err == nil {
				// The CAS winner announces the hit, so racing schedulers
				// produce exactly one bp_hit per breakpoint instance.
				// Informational — delivery is best-effort (see EventBPHit).
				_ = publishEvent(ctx, wf.Bus, Event{Kind: EventBPHit,
					DAGID: state.Meta.ID, StepID: stepID, BPPosition: pos, BPLabels: labels})
				return
			}
			if !errors.Is(err, ErrStaleRevision) {
				return
			}
		}
	}
	for _, id := range state.BlockedAtBefore() {
		if state.Steps[id].BPBefore == "" {
			mark(id, BPPositionBefore)
		}
	}
	for _, id := range state.HoldingAtAfter() {
		if state.Steps[id].BPAfter == "" {
			mark(id, BPPositionAfter)
		}
	}
}

// heldOrphanAge is how old a step hold must be before the sweep treats it as
// orphaned (a crashed Pause/Resume) and releases it. Pause normally completes
// in milliseconds, so holds under a running meta older than this have no
// owner. Deliberately conservative: releasing a hold that a live Pause just
// placed would reopen the lost-pause race.
const heldOrphanAge = 2 * time.Minute

// releaseOrphanedHolds CAS-releases held pending steps whose hold is older
// than heldOrphanAge (zero HeldAt counts as ancient). Only called for DAGs
// whose meta is running — holds under pausing/paused metas are owned by the
// pause lifecycle and are released by Resume. Reports whether anything was
// released so the caller can reload state before enqueueing.
func (s *Scheduler) releaseOrphanedHolds(ctx context.Context, dagID string, state *DAGState) bool {
	released := false
	for id, snap := range state.Steps {
		if !snap.Held || snap.Status != StatusPending {
			continue
		}
		if !snap.HeldAt.IsZero() && time.Since(snap.HeldAt) < heldOrphanAge {
			continue
		}
		rec, rev, err := s.wf.Store.GetStep(ctx, dagID, id)
		if err != nil || !rec.Held || rec.Status != StatusPending {
			continue
		}
		rec.Held = false
		rec.HeldAt = time.Time{}
		if _, err := s.wf.Store.PutStep(ctx, dagID, id, rec, rev); err == nil {
			released = true
		}
	}
	return released
}

// finalizeDAG transitions a running or paused DAG to its final status
// (done/failed) once every step is terminal. state is only a cheap pre-check:
// like maybeFinalize, the decision is made from a settled read of the stored
// step records (finalizeStored), never from the caller's in-memory copy. That
// copy comes from a step list that can miss a dynamic step added while it
// was read (#62).
func (s *Scheduler) finalizeDAG(ctx context.Context, state *DAGState) error {
	if state.hasExitHandlers() {
		// Final only from finalizing, decided from stored records.
		return s.maybeFinalize(ctx, state)
	}
	if !state.AllStepsTerminal() {
		return nil
	}
	return s.finalizeStored(ctx, state.Meta.ID)
}

// finalizeStored writes the final status of a running or paused DAG without
// exit handlers when every stored step is terminal, deciding from a settled
// read (settledSteps).
func (s *Scheduler) finalizeStored(ctx context.Context, dagID string) error {
	meta, rev, err := s.wf.Store.GetMeta(ctx, dagID)
	if err != nil {
		return err
	}
	if meta.Status != DAGStatusRunning && meta.Status != DAGStatusPaused {
		return nil // final already, or pausing/finalizing: not ours
	}
	steps, settled, err := settledSteps(ctx, s.wf.Store, dagID)
	if err != nil || !settled {
		return err
	}
	fresh := &DAGState{Meta: meta, Steps: make(map[string]StepRecord, len(steps))}
	for _, rec := range steps {
		fresh.Steps[rec.StepID] = rec
	}
	if fresh.hasExitHandlers() || !fresh.AllStepsTerminal() {
		return nil
	}
	meta.Status = fresh.DeriveFinalStatus()
	return s.wf.Store.PutMeta(ctx, dagID, meta, rev)
}

// settledSteps reads a DAG's step records for a decision that ends the DAG's
// body (finalize, the exit-handler outcome). settled is false when a step was
// added while the records were read: the caller must then decide nothing now.
// The step-added and completion events of that step's parent are published
// after both writes, so their handling (or the sweep) decides later.
//
// ListSteps is not a snapshot. NatsStore lists the keys, then gets each
// value, so a running step can add a dynamic step and end in between: the
// list has no new step and shows its parent done, and every step looks
// terminal (#62). A second ListSteps closes that gap, because:
//   - step records are only added while a DAG runs (DeleteDAG aside);
//   - a dynamic step is created before its parent is written done (the
//     handler adds it, the hook writes done after the handler returns);
//   - so a parent the first read shows done had its child stored before that
//     value read, and the second read, which lists keys after it, has the
//     child. A child missing from the first read is then a step it lacks.
//
// The decision uses the first read's records. Compare whole reads, not key
// lists: on NatsStore a deleted step key stays listed as a tombstone subject
// (a pinned DAG ID resubmitted after DeleteDAG), and ListSteps skips it.
func settledSteps(ctx context.Context, store StateStore, dagID string) ([]StepRecord, bool, error) {
	steps, err := store.ListSteps(ctx, dagID)
	if err != nil {
		return nil, false, err
	}
	again, err := store.ListSteps(ctx, dagID)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]struct{}, len(steps))
	for _, rec := range steps {
		seen[rec.StepID] = struct{}{}
	}
	for _, rec := range again {
		if _, ok := seen[rec.StepID]; !ok {
			return steps, false, nil
		}
	}
	return steps, true, nil
}

// maybeFinalize writes the DAG's final status (done or failed) when every step
// is terminal. Only a running DAG, or a finalizing one (exit handlers), is
// finalized: a final meta (done, failed, canceled) never changes, and a
// pausing or paused DAG has its own path (finalizeDAG, the sweep's paused
// case). A DAG with exit handlers is final only from finalizing, with the
// status its decided outcome gives (DAGState.Terminal).
//
// state is only a cheap pre-check. The decision is made from a fresh read of
// the stored step records, which are final once terminal, never from the
// caller's in-memory copy: that copy can hold a stale cascade skip of a step
// that is actually done. A read that lags our own writes shows a step as not
// terminal yet, never as a wrong terminal status, so the worst case is no
// finalization here; the sweep finalizes the DAG on its next pass. The read
// is a settled one (settledSteps): a step list can also miss a dynamic step
// added while it was read.
func (s *Scheduler) maybeFinalize(ctx context.Context, state *DAGState) error {
	if _, done := state.Terminal(); !done {
		return nil
	}
	meta, rev, err := s.wf.Store.GetMeta(ctx, state.Meta.ID)
	if err != nil {
		return err
	}
	if meta.Status != DAGStatusRunning && meta.Status != DAGStatusFinalizing {
		return nil
	}
	steps, settled, err := settledSteps(ctx, s.wf.Store, state.Meta.ID)
	if err != nil || !settled {
		return err
	}
	fresh := &DAGState{Meta: meta, Steps: make(map[string]StepRecord, len(steps))}
	for _, rec := range steps {
		fresh.Steps[rec.StepID] = rec
	}
	status, done := fresh.Terminal()
	if !done {
		return nil
	}
	meta.Status = status
	return s.wf.Store.PutMeta(ctx, state.Meta.ID, meta, rev)
}

// advanceExit drives the exit phase of a DAG with exit handlers; a no-op for
// any other DAG. On a running DAG whose other steps are all terminal it
// decides the outcome (decideExit: meta CAS to finalizing). On a finalizing
// DAG it cancels the pending steps that are not exit handlers (nothing would
// ever run them) and dispatches the exit handlers once every other step is
// terminal. Every step is idempotent, so a replayed event or the sweep can
// run it again.
func (s *Scheduler) advanceExit(ctx context.Context, state *DAGState) error {
	if !state.hasExitHandlers() {
		return nil
	}
	if _, due := state.NeedsExitDecision(); due {
		meta, _, err := decideExit(ctx, s.wf.Store, state.Meta.ID)
		if err != nil {
			return err
		}
		state.Meta = meta
	}
	if state.Meta.Status != DAGStatusFinalizing {
		return nil
	}
	for _, id := range state.StragglersToCancel() {
		// The returned record, not "canceled": a step that started
		// meanwhile keeps the exit handlers waiting until it ends.
		rec, err := cancelStep(ctx, s.wf, state.Meta.ID, id)
		if err != nil {
			return err
		}
		state.Steps[id] = rec
	}
	return s.enqueueReady(ctx, state, state.ReadyToRun())
}

// refreshMeta replaces state.Meta with the leader's copy (GetMetaLatest).
// Callers read the step list first: the ordering is what the ArmBreakpoints
// argument relies on.
func (s *Scheduler) refreshMeta(ctx context.Context, state *DAGState) error {
	meta, _, err := s.wf.Store.GetMetaLatest(ctx, state.Meta.ID)
	if err != nil {
		return err
	}
	state.Meta = meta
	return nil
}

// loadState fetches DAG meta + all step records + delivered signals into an
// in-memory DAGState. Signals must be loaded here — this is the single point
// where every gate consumer (handleEvent, sweep, onResumed) learns of them;
// without it the signalBlocks gate would keep waiting steps blocked forever.
func (s *Scheduler) loadState(ctx context.Context, dagID string) (*DAGState, error) {
	meta, _, err := s.wf.Store.GetMeta(ctx, dagID)
	if err != nil {
		return nil, err
	}
	steps, err := s.wf.Store.ListSteps(ctx, dagID)
	if err != nil {
		return nil, err
	}
	sigs, err := s.wf.Store.ListSignals(ctx, dagID)
	if err != nil {
		return nil, err
	}
	m := make(map[string]StepRecord, len(steps))
	for _, s := range steps {
		m[s.StepID] = s
	}
	return &DAGState{Meta: meta, Steps: m, Signals: signalMap(sigs)}, nil
}
