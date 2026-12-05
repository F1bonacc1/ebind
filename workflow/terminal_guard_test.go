package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// Tests for two defects:
//
//   - #51: a late completion report for a step that is already terminal
//     (a duplicate delivery that ends in a different outcome) changed the
//     stored outcome of the DAG: a done DAG became failed, and in a running
//     DAG a live dependent was skipped.
//   - #53: the scheduler acked an event even when handling it failed, and the
//     sweep never finalized a running DAG whose steps were all terminal, so a
//     lost last completion left the DAG running forever.
//
// The rule both fixes enforce: a terminal step record and a final DAG meta
// (done, failed, canceled) never change.

// waitMetaStatus polls the DAG meta until it has the wanted status or the
// timeout expires, and returns the last status it read.
func waitMetaStatus(t *testing.T, wf *Workflow, dagID string, want DAGStatus, timeout time.Duration) DAGStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var m DAGMeta
	for time.Now().Before(deadline) {
		m, _, _ = wf.Store.GetMeta(context.Background(), dagID)
		if m.Status == want {
			return m.Status
		}
		time.Sleep(10 * time.Millisecond)
	}
	return m.Status
}

func stepStatus(t *testing.T, wf *Workflow, dagID, stepID string) StepStatus {
	t.Helper()
	rec, _, err := wf.Store.GetStep(context.Background(), dagID, stepID)
	if err != nil {
		t.Fatalf("get step %q: %v", stepID, err)
	}
	return rec.Status
}

func lateFailure() *task.TaskError {
	return &task.TaskError{Kind: task.ErrKindHandler, Message: "late duplicate failed", Retryable: false}
}

// ---------------------------------------------------------------------------
// #51: late completion reports
// ---------------------------------------------------------------------------

// A done DAG stays done when a duplicate delivery of its step later fails.
func TestTerminalGuard_LateFailure_DoneDAGStaysDone(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 1, time.Second)

	tk := &task.Task{DAGID: dag.ID(), StepID: "a"}
	if err := wf.Hook().OnStepDone(ctx, tk, []byte(`2`)); err != nil {
		t.Fatal(err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusDone, 2*time.Second); got != DAGStatusDone {
		t.Fatalf("precondition: dag=%s, want done", got)
	}

	if err := wf.Hook().OnStepFailed(ctx, tk, lateFailure()); err != nil {
		t.Fatalf("late OnStepFailed: %v", err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusFailed, 300*time.Millisecond); got != DAGStatusDone {
		t.Fatalf("dag=%s after a late failure of a done step, want done", got)
	}
	if got := stepStatus(t, wf, dag.ID(), "a"); got != StatusDone {
		t.Fatalf("step a=%s, want done", got)
	}
}

// In a running DAG, a late failure of a done step must not skip the step's
// dependent (which is already running in a worker) and must not fail the DAG.
func TestTerminalGuard_LateFailure_RunningDAGKeepsDependent(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	a := dag.Step("a", noopA, 1)
	dag.Step("b", noopA, a.Ref())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 1, time.Second)

	ta := &task.Task{DAGID: dag.ID(), StepID: "a"}
	if err := wf.Hook().OnStepDone(ctx, ta, []byte(`2`)); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 2, time.Second) // b is dispatched and running

	if err := wf.Hook().OnStepFailed(ctx, ta, lateFailure()); err != nil {
		t.Fatalf("late OnStepFailed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := stepStatus(t, wf, dag.ID(), "b"); got != StatusRunning {
		t.Fatalf("dependent b=%s after a late failure of a, want running", got)
	}
	if m, _, _ := wf.Store.GetMeta(ctx, dag.ID()); m.Status != DAGStatusRunning {
		t.Fatalf("dag=%s after a late failure of a, want running", m.Status)
	}

	// b's handler finishes normally: the DAG ends done.
	if err := wf.Hook().OnStepDone(ctx, &task.Task{DAGID: dag.ID(), StepID: "b"}, []byte(`3`)); err != nil {
		t.Fatal(err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusDone, 2*time.Second); got != DAGStatusDone {
		t.Fatalf("dag=%s, want done", got)
	}
	if got := stepStatus(t, wf, dag.ID(), "b"); got != StatusDone {
		t.Fatalf("b=%s, want done", got)
	}
}

// The symmetric case: a failed DAG stays failed, and the failed step gets no
// result, when a duplicate delivery of the step later succeeds.
func TestTerminalGuard_LateSuccess_FailedDAGStaysFailed(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 1, time.Second)

	tk := &task.Task{DAGID: dag.ID(), StepID: "a"}
	if err := wf.Hook().OnStepFailed(ctx, tk, lateFailure()); err != nil {
		t.Fatal(err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusFailed, 2*time.Second); got != DAGStatusFailed {
		t.Fatalf("precondition: dag=%s, want failed", got)
	}

	if err := wf.Hook().OnStepDone(ctx, tk, []byte(`2`)); err != nil {
		t.Fatalf("late OnStepDone: %v", err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusDone, 300*time.Millisecond); got != DAGStatusFailed {
		t.Fatalf("dag=%s after a late success of a failed step, want failed", got)
	}
	if got := stepStatus(t, wf, dag.ID(), "a"); got != StatusFailed {
		t.Fatalf("step a=%s, want failed", got)
	}
	if res, err := wf.Store.GetResult(ctx, dag.ID(), "a"); err == nil {
		t.Fatalf("failed step a has a result %q, want none", res)
	}
}

// The scheduler guard alone (no hook involved): a contradictory completion
// event from any source does not change a final DAG.
func TestTerminalGuard_ContradictoryEvent_SchedulerIgnores(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 1, time.Second)
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusDone, 2*time.Second); got != DAGStatusDone {
		t.Fatalf("precondition: dag=%s, want done", got)
	}

	publishCompletion(t, wf, dag.ID(), "a", StatusFailed, task.ErrKindHandler)
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusFailed, 300*time.Millisecond); got != DAGStatusDone {
		t.Fatalf("dag=%s after a contradictory failed event, want done", got)
	}
}

// The pure layer: a terminal step does not move to a different terminal
// status, and a contradictory transition cascades nothing.
func TestTerminalGuard_StateTransitions(t *testing.T) {
	newState := func(aStatus StepStatus) *DAGState {
		return &DAGState{
			Meta: DAGMeta{ID: "d", Status: DAGStatusRunning},
			Steps: map[string]StepRecord{
				"a": {StepID: "a", Status: aStatus},
				"b": {StepID: "b", Status: StatusRunning, Deps: []string{"a"}},
			},
		}
	}

	t.Run("failed over done", func(t *testing.T) {
		s := newState(StatusDone)
		_, skipped, err := s.MarkFailed("a", "handler", "late")
		if err != nil {
			t.Fatal(err)
		}
		if s.Steps["a"].Status != StatusDone {
			t.Fatalf("a=%s, want done", s.Steps["a"].Status)
		}
		if len(skipped) != 0 || s.Steps["b"].Status != StatusRunning {
			t.Fatalf("cascade from a done step: skipped=%v b=%s", skipped, s.Steps["b"].Status)
		}
	})
	t.Run("done over failed", func(t *testing.T) {
		s := newState(StatusFailed)
		if _, err := s.MarkDone("a"); err != nil {
			t.Fatal(err)
		}
		if s.Steps["a"].Status != StatusFailed {
			t.Fatalf("a=%s, want failed", s.Steps["a"].Status)
		}
	})
	t.Run("skipped over done", func(t *testing.T) {
		s := newState(StatusDone)
		skipped, err := s.MarkSkipped("a")
		if err != nil {
			t.Fatal(err)
		}
		if s.Steps["a"].Status != StatusDone {
			t.Fatalf("a=%s, want done", s.Steps["a"].Status)
		}
		if len(skipped) != 0 || s.Steps["b"].Status != StatusRunning {
			t.Fatalf("cascade from a done step: skipped=%v b=%s", skipped, s.Steps["b"].Status)
		}
	})
	t.Run("replay of the same status still cascades", func(t *testing.T) {
		s := newState(StatusFailed)
		_, skipped, err := s.MarkFailed("a", "handler", "x")
		if err != nil {
			t.Fatal(err)
		}
		if len(skipped) != 1 || s.Steps["b"].Status != StatusSkipped {
			t.Fatalf("replayed failure did not cascade: skipped=%v b=%s", skipped, s.Steps["b"].Status)
		}
	})
}

// persistStatus never overwrites a terminal record, skipped included. A
// cascade computed from a stale in-memory state must not turn a done step
// into skipped.
func TestTerminalGuard_PersistStatus_SkippedDoesNotOverwriteTerminal(t *testing.T) {
	for _, stored := range []StepStatus{StatusDone, StatusFailed, StatusCanceled} {
		t.Run(string(stored), func(t *testing.T) {
			wf, dag, _ := setupDAG(t)
			dag.Step("a", noopA, 1)
			ctx := context.Background()
			if err := dag.Submit(ctx, wf); err != nil {
				t.Fatal(err)
			}
			rec, rev, _ := wf.Store.GetStep(ctx, dag.ID(), "a")
			rec.Status = stored
			if _, err := wf.Store.PutStep(ctx, dag.ID(), "a", rec, rev); err != nil {
				t.Fatal(err)
			}
			s := &Scheduler{wf: wf}
			if err := s.persistStatus(ctx, dag.ID(), "a", StatusSkipped); !errors.Is(err, errStepNotEnqueueable) {
				t.Fatalf("persistStatus(skipped) over %s: err=%v, want errStepNotEnqueueable", stored, err)
			}
			if got := stepStatus(t, wf, dag.ID(), "a"); got != stored {
				t.Fatalf("a=%s, want %s", got, stored)
			}
		})
	}
}

// Finalization decides from the stored step records, not from the caller's
// in-memory copy: a stale in-memory "skipped" must not fail a DAG whose
// stored steps are all done.
func TestTerminalGuard_FinalizeReadsStoredSteps(t *testing.T) {
	wf, dag, _ := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx := context.Background()
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	rec, rev, _ := wf.Store.GetStep(ctx, dag.ID(), "a")
	rec.Status = StatusDone
	if _, err := wf.Store.PutStep(ctx, dag.ID(), "a", rec, rev); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	state, err := s.loadState(ctx, dag.ID())
	if err != nil {
		t.Fatal(err)
	}
	stale := state.Steps["a"]
	stale.Status = StatusSkipped // what a stale cascade left in memory
	state.Steps["a"] = stale
	if err := s.maybeFinalize(ctx, state); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := wf.Store.GetMeta(ctx, dag.ID()); m.Status != DAGStatusDone {
		t.Fatalf("dag=%s, want done (stored step is done)", m.Status)
	}
}

// ---------------------------------------------------------------------------
// #53: lost events
// ---------------------------------------------------------------------------

// The sweep finalizes a running DAG whose steps are all terminal: the repair
// for a lost last completion event.
func TestTerminalGuard_Sweep_FinalizesAllTerminalRunningDAG(t *testing.T) {
	for _, tc := range []struct {
		step StepStatus
		want DAGStatus
	}{
		{StatusDone, DAGStatusDone},
		{StatusFailed, DAGStatusFailed},
	} {
		t.Run(string(tc.step), func(t *testing.T) {
			wf, dag, enq := setupDAG(t)
			dag.Step("a", noopA, 1)
			wf.SweepCheckInterval = 20 * time.Millisecond
			wf.SweepInterval = 50 * time.Millisecond
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startScheduler(t, wf, ctx)
			if err := dag.Submit(ctx, wf); err != nil {
				t.Fatal(err)
			}
			waitEnqueued(t, enq, 1, time.Second)

			// The step completes, but its completion event is lost.
			rec, rev, _ := wf.Store.GetStep(ctx, dag.ID(), "a")
			rec.Status = tc.step
			if _, err := wf.Store.PutStep(ctx, dag.ID(), "a", rec, rev); err != nil {
				t.Fatal(err)
			}
			if tc.step == StatusDone {
				_ = wf.Store.PutResult(ctx, dag.ID(), "a", []byte(`2`))
			}
			if got := waitMetaStatus(t, wf, dag.ID(), tc.want, 2*time.Second); got != tc.want {
				t.Fatalf("dag=%s after sweeps, want %s", got, tc.want)
			}
		})
	}
}

// listFailStore fails ListSteps while failing is set: handleEvent's loadState
// returns an error.
type listFailStore struct {
	StateStore
	mu      sync.Mutex
	failing bool
}

func (s *listFailStore) setFailing(v bool) { s.mu.Lock(); s.failing = v; s.mu.Unlock() }

func (s *listFailStore) ListSteps(ctx context.Context, dagID string) ([]StepRecord, error) {
	s.mu.Lock()
	f := s.failing
	s.mu.Unlock()
	if f {
		return nil, errors.New("injected: store unavailable")
	}
	return s.StateStore.ListSteps(ctx, dagID)
}

// settleRecorder is an Event's Ack/Nak pair that records which one ran.
type settleRecorder struct{ acks, naks int }

func (r *settleRecorder) attach(ev Event) Event {
	ev.Ack = func() error { r.acks++; return nil }
	ev.Nak = func() error { r.naks++; return nil }
	return ev
}

func newSettleTest(t *testing.T) (*Scheduler, *listFailStore, string) {
	t.Helper()
	store := &listFailStore{StateStore: NewMemStore()}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	dag := New()
	dag.Step("a", noopA, 1)
	if err := dag.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	return &Scheduler{wf: wf}, store, dag.ID()
}

// A handling error redelivers the event (Nak) instead of acking it away.
func TestTerminalGuard_OnEvent_NaksOnHandlingError(t *testing.T) {
	s, store, dagID := newSettleTest(t)
	store.setFailing(true)
	var r settleRecorder
	s.onEvent(context.Background(), r.attach(Event{
		Kind: EventCompleted, DAGID: dagID, StepID: "a", Status: StatusDone,
		PublishedAt: time.Now(),
	}))
	if r.naks != 1 || r.acks != 0 {
		t.Fatalf("acks=%d naks=%d after a handling error, want a Nak", r.acks, r.naks)
	}

	// The redelivery succeeds once the store is back: it is acked.
	store.setFailing(false)
	r = settleRecorder{}
	s.onEvent(context.Background(), r.attach(Event{
		Kind: EventCompleted, DAGID: dagID, StepID: "a", Status: StatusDone,
		PublishedAt: time.Now(),
	}))
	if r.acks != 1 || r.naks != 0 {
		t.Fatalf("acks=%d naks=%d after success, want an Ack", r.acks, r.naks)
	}
}

// An event that still fails after the retry window is acked: the sweep owns
// the repair from then on, and a poison event cannot loop forever.
func TestTerminalGuard_OnEvent_AcksAfterRetryWindow(t *testing.T) {
	s, store, dagID := newSettleTest(t)
	store.setFailing(true)
	var r settleRecorder
	s.onEvent(context.Background(), r.attach(Event{
		Kind: EventCompleted, DAGID: dagID, StepID: "a", Status: StatusDone,
		PublishedAt: time.Now().Add(-2 * DefaultEventRetryWindow),
	}))
	if r.acks != 1 || r.naks != 0 {
		t.Fatalf("acks=%d naks=%d for an event older than the retry window, want an Ack", r.acks, r.naks)
	}
}

// An event for a DAG that no longer exists is acked at once: no retry can
// make it succeed.
func TestTerminalGuard_OnEvent_AcksDeletedDAG(t *testing.T) {
	s, _, _ := newSettleTest(t)
	var r settleRecorder
	s.onEvent(context.Background(), r.attach(Event{
		Kind: EventCompleted, DAGID: "no-such-dag", StepID: "a", Status: StatusDone,
		PublishedAt: time.Now(),
	}))
	if r.acks != 1 || r.naks != 0 {
		t.Fatalf("acks=%d naks=%d for a deleted DAG, want an Ack", r.acks, r.naks)
	}
}
