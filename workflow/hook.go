package workflow

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/f1bonacc1/ebind/task"
)

// StepHook implements worker.StepHook by persisting the step outcome to the
// state store and publishing a completion event to the bus. The scheduler
// consumes these events to advance the DAG.
type StepHook struct {
	store StateStore
	bus   EventBus
	// maxErrBytes caps the failed-step error message persisted into the step
	// record. 0 ⇒ DefaultMaxStepErrorBytes; negative ⇒ store no message
	// (error kind only). Set via Workflow.MaxStepErrorBytes.
	maxErrBytes int
	log         *slog.Logger
}

// OnStepDone marks the step as done and stores its result in one atomic
// commit (StateStore.CompleteStep), then publishes a `completed` event with
// Status=done. A done step therefore always has its result: before, the two
// were separate writes, and a crash or a failed result write between them
// left a done step with no result (#52).
//
// The result of a done step never changes. A duplicate delivery that also
// succeeds keeps the stored result, since dependents may already have read
// it; it only repairs a missing one, which a step completed by an older
// worker (status and result written separately) can lack.
func (h *StepHook) OnStepDone(ctx context.Context, t *task.Task, result []byte) error {
	if t.DAGID == "" || t.StepID == "" {
		return nil
	}
	stored, wrote, err := h.casUpdateStatus(ctx, t, StatusDone, "", "",
		func(rec StepRecord, rev uint64) error {
			_, err := h.store.CompleteStep(ctx, t.DAGID, t.StepID, rec, rev, result)
			return err
		})
	if err != nil {
		return err
	}
	if stored != StatusDone {
		// The step already ended another way (a duplicate delivery of a
		// failed, skipped or canceled step), or the task is not its own.
		// Write no result and announce nothing.
		return nil
	}
	if !wrote {
		// A replay of a done step. GetResult is a direct get, so right after
		// another worker's commit it can miss the result; then this repair
		// overwrites it with this delivery's result. Rare, and only ever
		// replaces one successful result with another.
		_, err := h.store.GetResult(ctx, t.DAGID, t.StepID)
		if errors.Is(err, ErrStepNotFound) {
			err = h.store.PutResult(ctx, t.DAGID, t.StepID, result)
		}
		if err != nil {
			return err
		}
	}
	return publishEvent(ctx, h.bus,
		Event{Kind: EventCompleted, DAGID: t.DAGID, StepID: t.StepID, Status: StatusDone})
}

// OnStepFailed marks the step as failed and publishes a `completed` event with
// Status=failed so the scheduler can cascade skips and re-evaluate readiness.
func (h *StepHook) OnStepFailed(ctx context.Context, t *task.Task, taskErr *task.TaskError) error {
	if t.DAGID == "" || t.StepID == "" {
		return nil
	}
	msg := truncateErrorMessage(taskErr.Message, h.maxErrBytes)
	stored, _, err := h.casUpdateStatus(ctx, t, StatusFailed, taskErr.Kind, msg,
		func(rec StepRecord, rev uint64) error {
			_, err := h.store.PutStep(ctx, t.DAGID, t.StepID, rec, rev)
			return err
		})
	if err != nil {
		return err
	}
	if stored != StatusFailed {
		// The step already ended another way (a duplicate delivery of a done
		// step), or the task is not its own. Announce nothing, or the
		// scheduler would fail a DAG that succeeded.
		return nil
	}
	return publishEvent(ctx, h.bus, Event{Kind: EventCompleted, DAGID: t.DAGID,
		StepID: t.StepID, Status: StatusFailed, ErrorKind: taskErr.Kind, ErrorMessage: msg})
}

// casStaleRetryBackoff is the base delay between stale-revision CAS retries.
// It grows linearly per attempt. A non-zero delay is essential: GetStep is a
// JetStream KV direct-get that can be served by a replica lagging the quorum
// leader (the window is widest right after a node restart / fresh cluster
// formation). With no delay, all retries re-read the SAME stale revision and
// the CAS can never succeed, so a legitimate completion is dropped. Backing off
// lets the lagging replica catch up so a subsequent GetStep returns the
// committed revision and the CAS commits.
var casStaleRetryBackoff = 50 * time.Millisecond

// casUpdateStatus writes status unless the record is already terminal, and
// returns the status the record holds afterwards: status on a write, or the
// stored terminal status, which never changes. wrote reports whether this
// call made the write. write commits the updated record as a CAS on rev
// (PutStep, or CompleteStep to store the result with it) and must return
// ErrStaleRevision when it loses the race, having written nothing. Callers publish a completion
// event only when it equals the status they report. A same-status replay
// (a crash between the write and the publish) still publishes, so a lost
// event is recovered; a contradicting report publishes nothing.
//
// It returns "" and writes nothing when t is not the step's own task but one
// left behind by a deleted DAG with the same ID (StepRecord.TaskID): the step
// still waits for its own.
//
// It retries on stale revision (another writer won the race, or a direct-get
// read lagged the quorum), backing off between attempts so a lagging replica
// can converge rather than spinning on the same stale snapshot.
func (h *StepHook) casUpdateStatus(ctx context.Context, t *task.Task, status StepStatus, errKind, errMsg string,
	write func(rec StepRecord, rev uint64) error) (stored StepStatus, wrote bool, err error) {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		rec, rev, err := h.store.GetStep(ctx, t.DAGID, t.StepID)
		if err == nil && !rec.ownsTask(t) {
			// Ask the leader before dropping a completion for good: this
			// replica may still show the deleted DAG's record.
			rec, rev, err = h.store.GetStepLatest(ctx, t.DAGID, t.StepID)
		}
		if err != nil {
			return "", false, err
		}
		if !rec.ownsTask(t) {
			h.log.Info("workflow: ignoring the outcome of a task that is not the step's own; a deleted DAG with the same ID left it behind",
				"dag_id", t.DAGID, "step_id", t.StepID, "task_id", t.ID, "want_task_id", rec.TaskID, "status", status)
			return "", false, nil
		}
		if rec.IsTerminal() {
			return rec.Status, false, nil
		}
		rec.Status = status
		rec.ErrorKind = errKind
		rec.ErrorMessage = errMsg
		rec.WorkerID = t.WorkerID
		rec.FinishedAt = time.Now().UTC()
		err = write(rec, rev)
		if err == nil {
			return status, true, nil
		}
		if !errors.Is(err, ErrStaleRevision) {
			return "", false, err
		}
		// Stale revision — let the lagging replica converge before re-reading.
		if attempt < maxAttempts-1 {
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(casStaleRetryBackoff * time.Duration(attempt+1)):
			}
		}
	}
	return "", false, ErrStaleRevision
}

// DefaultMaxStepErrorBytes bounds how many bytes of a failed step's error
// message are persisted into the step record and carried on completion events.
// Handler errors can be large (wrapped chains, panic text), and the step record
// is CAS-updated and re-read by the scheduler on every readiness evaluation, so
// the message is capped. Override via Workflow.MaxStepErrorBytes.
const DefaultMaxStepErrorBytes = 4096

// truncateErrorMessage applies the configured byte cap to a failed step's error
// message. max == 0 selects DefaultMaxStepErrorBytes; max < 0 disables message
// persistence entirely (the step record keeps only the error kind). Truncation
// happens on a UTF-8 rune boundary so the stored value stays valid UTF-8.
func truncateErrorMessage(s string, max int) string {
	if max < 0 {
		return ""
	}
	if max == 0 {
		max = DefaultMaxStepErrorBytes
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
