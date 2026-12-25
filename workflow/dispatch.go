package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// Dispatching a step is two writes to two streams, which nothing commits
// together: the step record becomes running (the CAS that Cancel, Pause and
// the breakpoints race against, so it must come first), then the task is
// published. A step left between the two is running with no task, and no
// other path would look at it again: the scheduler dispatches only pending
// steps. Two repairs close that gap:
//
//   - the publish failed: putBackPending, and the redelivered event or the
//     sweep dispatches the step again;
//   - the process died, or that write failed too: the sweep sends the task
//     again (resendPass).

// dispatchTimeout bounds the publish of one step, and the write that puts the
// step back if it fails.
const dispatchTimeout = 10 * time.Second

// detach returns a context that outlives ctx's cancellation. Once a step is
// marked running its dispatch is finished also when the scheduler is told to
// stop: cutting it off there is what leaves a step with no task.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), dispatchTimeout)
}

// dispatch enqueues the task of rec, a step stored as running, or stores it
// as skipped when a step whose result it requires failed or was skipped.
func (s *Scheduler) dispatch(ctx context.Context, state *DAGState, rec StepRecord,
	results map[string]json.RawMessage, statuses map[string]StepStatus, enq Enqueuer) error {
	ctx, cancel := detach(ctx)
	defer cancel()
	skip, err := enqueueStep(ctx, enq, rec, state.Steps, results, statuses, state.Signals, state.Meta.Outcome)
	if err != nil || !skip {
		return err
	}
	if err := s.persistSkipped(ctx, rec.DAGID, rec.StepID); err != nil {
		return err
	}
	rec.Status = StatusSkipped
	state.Steps[rec.StepID] = rec
	// Publish a synthetic skipped event so dependents can also advance.
	// Best-effort: the leader sweep backstops a lost publish.
	_ = publishEvent(ctx, s.wf.Bus,
		Event{Kind: EventCompleted, DAGID: rec.DAGID, StepID: rec.StepID, Status: StatusSkipped})
	return nil
}

// putBackPending returns a step to pending after its task could not be
// enqueued. rec is the record as stored at rev, when it was marked running.
// It reports false when the write failed: another writer owns the step now
// (its task arrived after all and the step ended), or the store is
// unreachable too and the sweep repairs the step.
//
// The task may have been stored although the enqueue reported an error, and
// be running now. The next dispatch then carries the same task ID, so
// JetStream drops it, and the hook accepts a completion from a pending step.
// Only a Cancel in between would treat the step as not started. To make that
// unlikely, NatsEnqueuer first retries for enqueueRetryFor, which turns a
// lost ack into a duplicate. Leaving the step running instead would strand
// it whenever the task stream is unavailable for longer than its duplicate
// window.
func putBackPending(ctx context.Context, wf *Workflow, rec StepRecord, rev uint64) bool {
	ctx, cancel := detach(ctx)
	defer cancel()
	rec.Status = StatusPending
	rec.StartedAt = time.Time{} // the next dispatch sets it: resendPass reads its age
	if _, err := wf.Store.PutStep(ctx, rec.DAGID, rec.StepID, rec, rev); err != nil {
		return false
	}
	// A Cancel that listed the steps while this one was running left it to
	// end by itself, and the scheduler ignores canceled DAGs. Cancel writes
	// the meta before it lists: if this read does not show it, its list
	// shows the step pending.
	meta, _, err := wf.Store.GetMetaLatest(ctx, rec.DAGID)
	if err == nil && meta.Status == DAGStatusCanceled {
		_, _ = cancelStep(ctx, wf, rec.DAGID, rec.StepID)
	}
	return true
}

// resendKey names one dispatch of a step.
type resendKey struct {
	dagID, stepID string
	startedAt     int64
}

// resendPass is the part of one sweep that repairs steps marked running by a
// process that died before it enqueued the task. Nothing in the record tells
// such a step from one whose task waits in the queue or runs, so the pass
// sends the task of either again, under the same ID: JetStream drops it if
// the first one arrived.
//
// That holds only within the stream's duplicate window, so older steps are
// left alone: sending the task of a step that has run for an hour would run
// it twice. A step is therefore repaired if a leader sweeps within the window
// (default 5m) of the crash.
type resendPass struct {
	s      *Scheduler
	enq    ResendingEnqueuer      // nil: the enqueuer can't, or it failed in this pass
	maxAge time.Duration          // 0 until a step needs it
	sent   map[resendKey]struct{} // running steps known to have a task
}

func (s *Scheduler) newResendPass() *resendPass {
	enq, _ := s.wf.Enq.(ResendingEnqueuer)
	return &resendPass{s: s, enq: enq, sent: map[resendKey]struct{}{}}
}

// finish keeps the steps this pass found to have a task, so that later sweeps
// of this scheduler don't send them again, and forgets those that ended.
func (p *resendPass) finish() {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.s.resent = p.sent
}

// run sends the tasks of state's running steps. Called under s.mu. A step
// that fails is tried again by the next sweep. When the enqueuer fails, so
// are the rest: each would likely fail the same way, after a timeout.
func (p *resendPass) run(ctx context.Context, state *DAGState) {
	for id, step := range state.Steps {
		if p.enq == nil || ctx.Err() != nil {
			return
		}
		if step.Status != StatusRunning {
			continue
		}
		if err := p.resend(ctx, state, step); err != nil {
			p.s.wf.logger().Warn("workflow scheduler: could not check that a running step has a task; the next sweep tries again",
				"dag_id", state.Meta.ID, "step_id", id, "err", err)
		}
	}
}

func (p *resendPass) resend(ctx context.Context, state *DAGState, step StepRecord) error {
	if p.maxAge == 0 {
		window, err := p.enq.DedupeWindow(ctx)
		if err != nil {
			p.enq = nil
			return fmt.Errorf("read the dedupe window: %w", err)
		}
		// The margin covers clock skew between the process that set
		// StartedAt and this one, and the time a send takes.
		p.maxAge = window - window/5
	}
	if time.Since(step.StartedAt) >= p.maxAge {
		return nil
	}
	key := resendKey{step.DAGID, step.StepID, step.StartedAt.UnixNano()}
	if _, ok := p.s.resent[key]; ok {
		p.sent[key] = struct{}{}
		return nil
	}
	// Ask the leader whether the step still runs. The list can show a step
	// that has ended as running, and JetStream may not know its task any
	// more: a restarted server rebuilds its duplicate window from the
	// messages still in the stream, and an acked task has left it.
	rec, _, err := p.s.wf.Store.GetStepLatest(ctx, step.DAGID, step.StepID)
	if err != nil {
		return err
	}
	if rec.Status != StatusRunning || !rec.StartedAt.Equal(step.StartedAt) {
		return nil
	}
	results, statuses, err := p.upstream(ctx, state, rec)
	if err != nil {
		return err
	}
	err = p.s.dispatch(ctx, state, rec, results, statuses, enqueueFunc(func(ctx context.Context, t task.Task) error {
		enqueued, err := p.enq.Resend(ctx, t)
		if err != nil {
			p.enq = nil
			return err
		}
		if enqueued {
			p.s.wf.logger().Info("workflow scheduler: a running step had no task in the queue; enqueued it",
				"dag_id", rec.DAGID, "step_id", rec.StepID, "started_at", rec.StartedAt)
		}
		return nil
	}))
	if err != nil {
		return err
	}
	p.sent[key] = struct{}{}
	return nil
}

// upstream returns what rec's args need: the statuses of all steps and the
// results of the done steps it refers to.
func (p *resendPass) upstream(ctx context.Context, state *DAGState, rec StepRecord) (map[string]json.RawMessage, map[string]StepStatus, error) {
	statuses := make(map[string]StepStatus, len(state.Steps))
	for id, step := range state.Steps {
		statuses[id] = step.Status
	}
	var rawArgs []json.RawMessage
	if err := json.Unmarshal(rec.ArgsJSON, &rawArgs); err != nil {
		return nil, nil, fmt.Errorf("unmarshal args: %w", err)
	}
	results := map[string]json.RawMessage{}
	for _, raw := range rawArgs {
		ref, ok := DecodeRef(raw)
		if !ok || statuses[ref.StepID] != StatusDone || results[ref.StepID] != nil {
			continue
		}
		data, err := p.s.wf.Store.GetResult(ctx, rec.DAGID, ref.StepID)
		if err != nil {
			return nil, nil, fmt.Errorf("result of %s: %w", ref.StepID, err)
		}
		results[ref.StepID] = data
	}
	return results, statuses, nil
}

// enqueueFunc adapts a function to Enqueuer.
type enqueueFunc func(ctx context.Context, t task.Task) error

func (f enqueueFunc) Enqueue(ctx context.Context, t task.Task) error { return f(ctx, t) }
