package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Cancel marks a DAG as canceled and prevents any new steps from being enqueued.
// Pending steps are transitioned to canceled immediately. Running steps are left
// untouched and may still finish, but their completion does not schedule follow-on work.
//
// Cancel is safe to re-run. On an already-canceled DAG it skips the meta write
// but still sweeps pending steps: ListSteps is a relaxed read that can omit a
// record a lagging replica has not applied yet, and the scheduler ignores
// canceled DAGs, so calling Cancel again is the only repair for a step an
// earlier call missed. A sweep that cannot finish returns an error, never nil.
//
// A DAG with exit handlers (ExitHandler) is not canceled at once: Cancel
// decides its outcome as canceled (meta DAGStatusFinalizing, Outcome
// canceled; a paused DAG included), cancels its pending steps except the exit
// handlers, and returns. The exit handlers run once the steps that were
// running have ended, and the DAG becomes canceled when they have ended. If
// the outcome was already decided (done or failed), Cancel changes nothing:
// the exit handlers run with that outcome.
func Cancel(ctx context.Context, wf *Workflow, dagID string) error {
	meta, finished, err := cancelMeta(ctx, wf, dagID)
	if err != nil || finished {
		return err
	}
	steps, err := wf.Store.ListSteps(ctx, dagID)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if step.ExitHandler {
			continue
		}
		if _, err := cancelStep(ctx, wf, dagID, step.StepID); err != nil {
			return err
		}
	}
	if meta.Status == DAGStatusFinalizing {
		// Wake the scheduler: when no step is running, no completion event
		// would ever come to dispatch the exit handlers. The sweep backstops
		// a lost publish.
		return publishResumeEvent(ctx, wf, dagID)
	}
	return nil
}

// cancelMeta CAS-writes the DAG meta to canceled, or, for a DAG with exit
// handlers, to finalizing with the canceled outcome. It reports true for a
// DAG with nothing left to cancel: one that already ended done or failed, or
// whose exit-handler outcome is already decided done or failed. An
// already-canceled DAG (or one finalizing as canceled) reports false: the
// caller still runs the step sweep. It returns the meta as written or found.
func cancelMeta(ctx context.Context, wf *Workflow, dagID string) (DAGMeta, bool, error) {
	for attempt := 0; attempt < 5; attempt++ {
		meta, rev, err := wf.Store.GetMetaLatest(ctx, dagID)
		if err != nil {
			return DAGMeta{}, false, err
		}
		switch meta.Status {
		case DAGStatusDone, DAGStatusFailed:
			return meta, true, nil
		case DAGStatusCanceled:
			return meta, false, nil
		case DAGStatusFinalizing:
			// The outcome is decided once. A canceled one still gets the
			// step sweep (repair); done or failed is left alone.
			return meta, meta.Outcome != DAGStatusCanceled, nil
		}
		// Running, pausing and paused DAGs all transition.
		if len(meta.ExitHandlers) > 0 {
			meta.Status = DAGStatusFinalizing
			meta.Outcome = DAGStatusCanceled
			meta.FinalizingAt = time.Now().UTC()
			meta.PausedAt = time.Time{}
		} else {
			meta.Status = DAGStatusCanceled
		}
		if err := wf.Store.PutMeta(ctx, dagID, meta, rev); err != nil {
			if errors.Is(err, ErrStaleRevision) {
				continue
			}
			return DAGMeta{}, false, err
		}
		return meta, false, nil
	}
	return DAGMeta{}, false, fmt.Errorf("workflow: cancel %s: %w", dagID, ErrStaleRevision)
}

// cancelStep CAS-writes one pending step to canceled. Terminal and running
// steps are left as they are. It returns the record as it now is.
func cancelStep(ctx context.Context, wf *Workflow, dagID, stepID string) (StepRecord, error) {
	for attempt := 0; attempt < 5; attempt++ {
		rec, rev, err := wf.Store.GetStepLatest(ctx, dagID, stepID)
		if err != nil {
			return StepRecord{}, err
		}
		if rec.IsTerminal() || rec.Status == StatusRunning {
			return rec, nil
		}
		rec.Status = StatusCanceled
		rec.FinishedAt = time.Now().UTC()
		if _, err := wf.Store.PutStep(ctx, dagID, stepID, rec, rev); err != nil {
			if errors.Is(err, ErrStaleRevision) {
				continue
			}
			return StepRecord{}, err
		}
		return rec, nil
	}
	return StepRecord{}, fmt.Errorf("workflow: cancel step %s: %w", stepID, ErrStaleRevision)
}
