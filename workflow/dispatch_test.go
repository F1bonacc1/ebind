package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

var errPublish = errors.New("injected publish failure")

// failStepEnq fails the first fail enqueues of one step: the publish did not
// get through after the scheduler had marked the step running.
type failStepEnq struct {
	captureEnq
	step string
	fail int
}

func (e *failStepEnq) Enqueue(ctx context.Context, t task.Task) error {
	if t.StepID == e.step && e.fail > 0 {
		e.fail--
		return errPublish
	}
	return e.captureEnq.Enqueue(ctx, t)
}

// finishStep stores a step as done, as the worker's hook does, and returns
// its completion event.
func finishStep(t *testing.T, wf *Workflow, dagID, stepID string) Event {
	t.Helper()
	ctx := context.Background()
	rec, rev, err := wf.Store.GetStep(ctx, dagID, stepID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusDone
	if _, err := wf.Store.CompleteStep(ctx, dagID, stepID, rec, rev, []byte("1")); err != nil {
		t.Fatal(err)
	}
	return Event{Kind: EventCompleted, DAGID: dagID, StepID: stepID, Status: StatusDone}
}

func mustStep(t *testing.T, wf *Workflow, dagID, stepID string) StepRecord {
	t.Helper()
	rec, _, err := wf.Store.GetStep(context.Background(), dagID, stepID)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// The scheduler marks a step running and then publishes its task. When the
// publish fails, the step must not stay running with no task: the redelivered
// event dispatches it.
func TestDispatch_PublishFails_StepIsDispatchedByTheRedelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		step string // whose publish fails
		last string // whose completion dispatches it
	}{
		{"body step", "b", "a"},
		{"exit handler", "x", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			enq := &failStepEnq{step: tc.step, fail: 2}
			wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
			d := New()
			a := d.Step("a", noopA, 1)
			d.Step("b", noopA, a.Ref())
			d.StepOpts("x", hCleanup, []StepOption{ExitHandler()}, ExitOutcomeRef(), "u1")
			if err := d.Submit(ctx, wf); err != nil {
				t.Fatal(err)
			}
			s := &Scheduler{wf: wf}

			ev := finishStep(t, wf, d.ID(), "a")
			if tc.last == "b" {
				if err := s.handleEvent(ctx, ev); err != nil {
					t.Fatal(err)
				}
				ev = finishStep(t, wf, d.ID(), "b")
			}
			for range 2 {
				if err := s.handleEvent(ctx, ev); !errors.Is(err, errPublish) {
					t.Fatalf("handleEvent = %v, want the publish failure (so the event is redelivered)", err)
				}
			}
			if err := s.handleEvent(ctx, ev); err != nil {
				t.Fatalf("redelivery: %v", err)
			}
			if n := len(enq.stepTasks(tc.step)); n != 1 {
				t.Fatalf("step %s enqueued %d times, want 1 (status %s)", tc.step, n, mustStep(t, wf, d.ID(), tc.step).Status)
			}
			if rec := mustStep(t, wf, d.ID(), tc.step); rec.Status != StatusRunning || rec.StartedAt.IsZero() {
				t.Fatalf("step %s = %s, started %v, want running", tc.step, rec.Status, rec.StartedAt)
			}
		})
	}
}

// A step put back to pending has no start time: the next dispatch sets it,
// and the sweep reads the age of the dispatch from it.
func TestDispatch_PutBack_ClearsStartedAt(t *testing.T) {
	ctx := context.Background()
	enq := &failStepEnq{step: "b", fail: 1}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	d := twoStepDAG()
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	if err := s.handleEvent(ctx, finishStep(t, wf, d.ID(), "a")); !errors.Is(err, errPublish) {
		t.Fatalf("handleEvent = %v, want the publish failure", err)
	}
	if rec := mustStep(t, wf, d.ID(), "b"); rec.Status != StatusPending || !rec.StartedAt.IsZero() {
		t.Fatalf("b = %s, started %v, want pending and not started", rec.Status, rec.StartedAt)
	}
}

// hookEnq runs before each enqueue of one step.
type hookEnq struct {
	captureEnq
	step   string
	before func(ctx context.Context) error
}

func (e *hookEnq) Enqueue(ctx context.Context, t task.Task) error {
	if t.StepID == e.step {
		if err := e.before(ctx); err != nil {
			return err
		}
	}
	return e.captureEnq.Enqueue(ctx, t)
}

// Cancel leaves a running step to end by itself. If that step's task is then
// not enqueued, putting it back must cancel it: nothing looks at a canceled
// DAG again, and whoever awaits the step would wait forever.
func TestDispatch_PublishFails_DAGCanceledMeanwhile(t *testing.T) {
	ctx := context.Background()
	d := twoStepDAG()
	enq := &hookEnq{step: "b"}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	enq.before = func(context.Context) error {
		if err := Cancel(ctx, wf, d.ID()); err != nil {
			t.Error(err)
		}
		if st := mustStep(t, wf, d.ID(), "b").Status; st != StatusRunning {
			t.Errorf("b = %s after Cancel, want running", st)
		}
		return errPublish
	}
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	_ = s.handleEvent(ctx, finishStep(t, wf, d.ID(), "a"))
	if st := mustStep(t, wf, d.ID(), "b").Status; st != StatusCanceled {
		t.Fatalf("b = %s, want canceled", st)
	}
}

// A scheduler told to stop after it marked a step running still enqueues it.
func TestDispatch_StoppedMidDispatch_StillEnqueues(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	enq := &hookEnq{step: "b", before: func(ctx context.Context) error {
		stop()
		return ctx.Err()
	}}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	d := twoStepDAG()
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	if err := s.handleEvent(ctx, finishStep(t, wf, d.ID(), "a")); err != nil {
		t.Fatal(err)
	}
	if n := len(enq.stepTasks("b")); n != 1 {
		t.Fatalf("b enqueued %d times, want 1", n)
	}
}

// resendEnq is a captureEnq with the task stream's dedupe by ID.
type resendEnq struct {
	captureEnq
	window  time.Duration
	lose    string // step whose tasks Enqueue drops, reporting success
	down    bool
	resends int
}

func (e *resendEnq) Enqueue(ctx context.Context, t task.Task) error {
	if t.StepID == e.lose {
		return nil
	}
	return e.captureEnq.Enqueue(ctx, t)
}

func (e *resendEnq) DedupeWindow(context.Context) (time.Duration, error) { return e.window, nil }

func (e *resendEnq) Resend(ctx context.Context, t task.Task) (bool, error) {
	e.resends++
	if e.down {
		return false, errPublish
	}
	if len(e.stepTasks(t.StepID)) > 0 {
		return false, nil
	}
	return true, e.captureEnq.Enqueue(ctx, t)
}

// newLostTask returns a scheduler over store for a DAG a -> b plus exit
// handler x, with a done and b running. lose is the step whose task never
// reached the stream, as after a crash between the two writes ("": none).
func newLostTask(t *testing.T, store StateStore, lose string) (*Scheduler, *resendEnq, string) {
	t.Helper()
	ctx := context.Background()
	enq := &resendEnq{window: 5 * time.Minute, lose: lose}
	wf := NewWorkflow(store, NewMemBus(), enq)
	wf.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	d := New()
	a := d.Step("a", noopA, 1)
	d.Step("b", noopA, a.Ref())
	d.StepOpts("x", hCleanup, []StepOption{ExitHandler()}, ExitOutcomeRef(), "u1")
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	if err := s.handleEvent(ctx, finishStep(t, wf, d.ID(), "a")); err != nil {
		t.Fatal(err)
	}
	if st := mustStep(t, wf, d.ID(), "b").Status; st != StatusRunning {
		t.Fatalf("b = %s, want running", st)
	}
	return s, enq, d.ID()
}

func mustSweep(t *testing.T, s *Scheduler) {
	t.Helper()
	if err := s.sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func setStarted(t *testing.T, wf *Workflow, dagID, stepID string, at time.Time) {
	t.Helper()
	rec, rev, err := wf.Store.GetStep(context.Background(), dagID, stepID)
	if err != nil {
		t.Fatal(err)
	}
	rec.StartedAt = at
	if _, err := wf.Store.PutStep(context.Background(), dagID, stepID, rec, rev); err != nil {
		t.Fatal(err)
	}
}

// The sweep sends the task a crash lost, with the payload the first dispatch
// would have had.
func TestSweep_RunningStepWithNoTask_IsEnqueued(t *testing.T) {
	t.Run("running DAG", func(t *testing.T) {
		s, enq, id := newLostTask(t, NewMemStore(), "b")
		mustSweep(t, s)
		tasks := enq.stepTasks("b")
		if len(tasks) != 1 {
			t.Fatalf("b enqueued %d times, want 1", len(tasks))
		}
		if got := string(tasks[0].Payload); got != "[1]" || tasks[0].ID != id+":b" {
			t.Fatalf("task %s payload %s, want %s:b with a's result [1]", tasks[0].ID, got, id)
		}
	})
	t.Run("pausing DAG", func(t *testing.T) {
		s, enq, id := newLostTask(t, NewMemStore(), "b")
		if err := Pause(context.Background(), s.wf, id); err != nil {
			t.Fatal(err)
		}
		if st := getMeta(t, s.wf, id).Status; st != DAGStatusPausing {
			t.Fatalf("DAG = %s, want pausing", st)
		}
		mustSweep(t, s)
		if n := len(enq.stepTasks("b")); n != 1 {
			t.Fatalf("b enqueued %d times, want 1", n)
		}
	})
	t.Run("body step of a finalizing DAG", func(t *testing.T) {
		s, enq, id := newLostTask(t, NewMemStore(), "b")
		if err := Cancel(context.Background(), s.wf, id); err != nil {
			t.Fatal(err)
		}
		mustSweep(t, s)
		if n := len(enq.stepTasks("b")); n != 1 {
			t.Fatalf("b enqueued %d times, want 1", n)
		}
		if n := len(enq.stepTasks("x")); n != 0 {
			t.Fatal("exit handler enqueued while b runs")
		}
	})
	t.Run("exit handler", func(t *testing.T) {
		s, enq, id := newLostTask(t, NewMemStore(), "x")
		if err := s.handleEvent(context.Background(), finishStep(t, s.wf, id, "b")); err != nil {
			t.Fatal(err)
		}
		mustSweep(t, s)
		tasks := enq.stepTasks("x")
		if len(tasks) != 1 {
			t.Fatalf("x enqueued %d times, want 1", len(tasks))
		}
		if out := exitOutcomeArg(t, tasks[0]); out.Status != DAGStatusDone {
			t.Fatalf("x got outcome %s, want done", out.Status)
		}
	})
	t.Run("the next sweep, when the stream is down", func(t *testing.T) {
		s, enq, _ := newLostTask(t, NewMemStore(), "b")
		enq.down = true
		mustSweep(t, s)
		enq.down = false
		mustSweep(t, s)
		if n := len(enq.stepTasks("b")); n != 1 {
			t.Fatalf("b enqueued %d times, want 1", n)
		}
	})
}

// A step crashed between running and skipped has no task either; it must end
// skipped, not run.
func TestSweep_RunningStepOfFailedUpstream_IsSkipped(t *testing.T) {
	s, enq, id := newLostTask(t, NewMemStore(), "b")
	ctx := context.Background()
	rec, rev, _ := s.wf.Store.GetStep(ctx, id, "a")
	rec.Status = StatusFailed
	if _, err := s.wf.Store.PutStep(ctx, id, "a", rec, rev); err != nil {
		t.Fatal(err)
	}
	mustSweep(t, s)
	if st := mustStep(t, s.wf, id, "b").Status; st != StatusSkipped || len(enq.stepTasks("b")) != 0 {
		t.Fatalf("b = %s, enqueued %d times, want skipped and not enqueued", st, len(enq.stepTasks("b")))
	}
}

// Every dispatched step is running, so the sweep checks healthy ones too. It
// sends each once per scheduler, and forgets the ones that ended.
func TestSweep_RunningStep_CheckedOnce(t *testing.T) {
	s, enq, id := newLostTask(t, NewMemStore(), "")
	for range 3 {
		mustSweep(t, s)
	}
	if enq.resends != 1 || len(enq.stepTasks("b")) != 1 {
		t.Fatalf("%d resends, %d tasks after 3 sweeps, want 1 and 1", enq.resends, len(enq.stepTasks("b")))
	}
	if len(s.resent) != 1 {
		t.Fatalf("remembers %d steps, want 1", len(s.resent))
	}
	finishStep(t, s.wf, id, "b")
	setStarted(t, s.wf, id, "b", time.Now().Add(-time.Hour))
	mustSweep(t, s)
	for k := range s.resent {
		if k.stepID == "b" {
			t.Fatal("still remembers b, which has ended")
		}
	}
}

// Sending a task again is safe only while the stream remembers its ID, and
// only if the step still runs.
func TestSweep_RunningStep_NotSentAgainWhenUnsafe(t *testing.T) {
	t.Run("older than the dedupe window", func(t *testing.T) {
		s, enq, id := newLostTask(t, NewMemStore(), "b")
		setStarted(t, s.wf, id, "b", time.Now().Add(-enq.window*9/10))
		mustSweep(t, s)
		if enq.resends != 0 {
			t.Fatal("sent the task of a step near the end of the dedupe window")
		}
	})
	t.Run("ended, but listed as running by a lagging replica", func(t *testing.T) {
		store := &laggingReplicaStore{MemStore: NewMemStore()}
		s, enq, id := newLostTask(t, store, "")
		store.replica = store.capture(t, id)
		rec, rev, _ := store.MemStore.GetStep(context.Background(), id, "b")
		rec.Status = StatusDone
		if _, err := store.CompleteStep(context.Background(), id, "b", rec, rev, []byte("1")); err != nil {
			t.Fatal(err)
		}
		mustSweep(t, s)
		if enq.resends != 0 {
			t.Fatal("sent the task of a step that has ended")
		}
	})
	t.Run("the enqueuer does not dedupe", func(t *testing.T) {
		s, enq, _ := newLostTask(t, NewMemStore(), "")
		plain := &captureEnq{}
		s.wf.Enq = plain
		mustSweep(t, s)
		if plain.count() != 0 || enq.resends != 0 {
			t.Fatal("sent a task again through an Enqueuer that can't recognize it")
		}
	})
}

// lostReplyStore commits the write that marks one step running and reports a
// failure, as when the KV leader dies before it answers.
type lostReplyStore struct {
	*MemStore
	step string
}

func (s *lostReplyStore) PutStep(ctx context.Context, dagID, stepID string, rec StepRecord, rev uint64) (uint64, error) {
	next, err := s.MemStore.PutStep(ctx, dagID, stepID, rec, rev)
	if err == nil && stepID == s.step && rec.Status == StatusRunning {
		return 0, context.DeadlineExceeded
	}
	return next, err
}

func TestSweep_RunningWriteLostItsReply_StepIsEnqueued(t *testing.T) {
	ctx := context.Background()
	enq := &resendEnq{window: 5 * time.Minute}
	wf := NewWorkflow(&lostReplyStore{MemStore: NewMemStore(), step: "b"}, NewMemBus(), enq)
	d := twoStepDAG()
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wf: wf}
	if err := s.handleEvent(ctx, finishStep(t, wf, d.ID(), "a")); err == nil {
		t.Fatal("handleEvent = nil, want the store error")
	}
	mustSweep(t, s)
	tasks := enq.stepTasks("b")
	if len(tasks) != 1 {
		t.Fatalf("b enqueued %d times, want 1", len(tasks))
	}
	var args []int
	if err := json.Unmarshal(tasks[0].Payload, &args); err != nil || len(args) != 1 || args[0] != 1 {
		t.Fatalf("payload %s, want [1]", tasks[0].Payload)
	}
}
