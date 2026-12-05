package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

func hCleanup(_ context.Context, out ExitOutcome, id string) error { return nil }

// exitDAG builds a -> b plus exit handler x(ExitOutcomeRef(), "u1").
func exitDAG(t *testing.T, xOpts ...StepOption) (*Workflow, *DAG, *captureEnq) {
	t.Helper()
	wf, dag, enq := setupDAG(t)
	a := dag.Step("a", noopA, 1)
	dag.StepOpts("b", noopA, nil, a.Ref())
	dag.StepOpts("x", hCleanup, append([]StepOption{ExitHandler()}, xOpts...), ExitOutcomeRef(), "u1")
	return wf, dag, enq
}

// stepTasks returns the enqueued tasks of one step.
func (c *captureEnq) stepTasks(stepID string) []task.Task {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []task.Task
	for _, tk := range c.tasks {
		if tk.StepID == stepID {
			out = append(out, tk)
		}
	}
	return out
}

func waitStepEnqueued(t *testing.T, enq *captureEnq, stepID string, timeout time.Duration) task.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ts := enq.stepTasks(stepID); len(ts) > 0 {
			return ts[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("step %q never enqueued", stepID)
	return task.Task{}
}

// exitOutcomeArg decodes the ExitOutcome a dispatched exit handler receives.
func exitOutcomeArg(t *testing.T, tk task.Task) ExitOutcome {
	t.Helper()
	var args []json.RawMessage
	if err := json.Unmarshal(tk.Payload, &args); err != nil {
		t.Fatal(err)
	}
	var out ExitOutcome
	if err := json.Unmarshal(args[0], &out); err != nil {
		t.Fatalf("arg 0 %s: %v", args[0], err)
	}
	if string(args[1]) != `"u1"` {
		t.Fatalf("arg 1 = %s, want \"u1\"", args[1])
	}
	return out
}

func getMeta(t *testing.T, wf *Workflow, dagID string) DAGMeta {
	t.Helper()
	m, _, err := wf.Store.GetMeta(context.Background(), dagID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// assertFinal waits for the final status and checks the exit handler was
// enqueued exactly once.
func assertFinal(t *testing.T, wf *Workflow, enq *captureEnq, dagID string, want DAGStatus) {
	t.Helper()
	if got := waitMetaStatus(t, wf, dagID, want, 2*time.Second); got != want {
		t.Fatalf("final status = %s, want %s", got, want)
	}
	time.Sleep(50 * time.Millisecond) // let any duplicate dispatch show
	if n := len(enq.stepTasks("x")); n != 1 {
		t.Fatalf("exit handler enqueued %d times, want 1", n)
	}
}

func TestExitHandler_RunsOnceAfterDone(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	if n := len(enq.stepTasks("x")); n != 0 {
		t.Fatal("exit handler dispatched as a root")
	}
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	waitStepEnqueued(t, enq, "b", time.Second)
	if len(enq.stepTasks("x")) != 0 || getMeta(t, wf, dag.ID()).Status != DAGStatusRunning {
		t.Fatal("exit phase started while b is pending")
	}
	emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)

	x := waitStepEnqueued(t, enq, "x", time.Second)
	if out := exitOutcomeArg(t, x); out.Status != DAGStatusDone {
		t.Fatalf("exit outcome = %s, want done", out.Status)
	}
	m := getMeta(t, wf, dag.ID())
	if m.Status != DAGStatusFinalizing || m.Outcome != DAGStatusDone {
		t.Fatalf("meta = %s/%s while the exit handler runs, want finalizing/done", m.Status, m.Outcome)
	}
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusDone)
}

func TestExitHandler_RunsAfterFailure(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	emulateHook(t, wf, dag.ID(), "a", nil, lateFailure())

	x := waitStepEnqueued(t, enq, "x", time.Second)
	if out := exitOutcomeArg(t, x); out.Status != DAGStatusFailed {
		t.Fatalf("exit outcome = %s, want failed", out.Status)
	}
	if got := stepStatus(t, wf, dag.ID(), "b"); got != StatusSkipped {
		t.Fatalf("b = %s, want skipped", got)
	}
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusFailed)
}

func TestExitHandler_FailedHandlerFailsDoneDAG(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []StepOption
		want DAGStatus
	}{
		{"required", nil, DAGStatusFailed},
		{"optional", []StepOption{Optional()}, DAGStatusDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf, dag, enq := exitDAG(t, tc.opts...)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startScheduler(t, wf, ctx)
			if err := dag.Submit(ctx, wf); err != nil {
				t.Fatal(err)
			}
			waitStepEnqueued(t, enq, "a", time.Second)
			emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
			waitStepEnqueued(t, enq, "b", time.Second)
			emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
			waitStepEnqueued(t, enq, "x", time.Second)
			emulateHook(t, wf, dag.ID(), "x", nil, lateFailure())
			assertFinal(t, wf, enq, dag.ID(), tc.want)
		})
	}
}

func TestExitHandler_CancelWhileStepRuns(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second) // a is running

	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	m := getMeta(t, wf, dag.ID())
	if m.Status != DAGStatusFinalizing || m.Outcome != DAGStatusCanceled {
		t.Fatalf("meta after Cancel = %s/%s, want finalizing/canceled", m.Status, m.Outcome)
	}
	if got := stepStatus(t, wf, dag.ID(), "b"); got != StatusCanceled {
		t.Fatalf("b = %s, want canceled", got)
	}
	if got := stepStatus(t, wf, dag.ID(), "x"); got != StatusPending {
		t.Fatalf("x = %s after Cancel, want pending", got)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(enq.stepTasks("x")); n != 0 {
		t.Fatal("exit handler dispatched while a still runs")
	}
	// A repeated Cancel doesn't cancel the exit handler.
	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	if got := stepStatus(t, wf, dag.ID(), "x"); got != StatusPending {
		t.Fatalf("x = %s after a second Cancel, want pending", got)
	}

	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	x := waitStepEnqueued(t, enq, "x", time.Second)
	if out := exitOutcomeArg(t, x); out.Status != DAGStatusCanceled {
		t.Fatalf("exit outcome = %s, want canceled", out.Status)
	}
	if n := len(enq.stepTasks("b")); n != 0 {
		t.Fatal("b dispatched after Cancel")
	}
	// A failed exit handler leaves a canceled DAG canceled.
	emulateHook(t, wf, dag.ID(), "x", nil, lateFailure())
	assertFinal(t, wf, enq, dag.ID(), DAGStatusCanceled)
}

// Cancel of a paused DAG: no step runs, so no completion event would come.
// Cancel itself wakes the scheduler.
func TestExitHandler_CancelPausedDAG(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf, StartPaused()); err != nil {
		t.Fatal(err)
	}
	rec, _, err := wf.Store.GetStep(ctx, dag.ID(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Held || !rec.ExitHandler {
		t.Fatalf("x held=%v exit=%v, want an unheld exit handler", rec.Held, rec.ExitHandler)
	}
	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	x := waitStepEnqueued(t, enq, "x", time.Second)
	if out := exitOutcomeArg(t, x); out.Status != DAGStatusCanceled {
		t.Fatalf("exit outcome = %s, want canceled", out.Status)
	}
	if n := len(enq.stepTasks("a")); n != 0 {
		t.Fatal("a ran after Cancel")
	}
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusCanceled)
}

// Cancel after the outcome was decided changes nothing.
func TestExitHandler_CancelAfterDecision(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	waitStepEnqueued(t, enq, "b", time.Second)
	emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
	waitStepEnqueued(t, enq, "x", time.Second)

	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	m := getMeta(t, wf, dag.ID())
	if m.Status != DAGStatusFinalizing || m.Outcome != DAGStatusDone {
		t.Fatalf("meta = %s/%s after a late Cancel, want finalizing/done", m.Status, m.Outcome)
	}
	if got := stepStatus(t, wf, dag.ID(), "x"); got != StatusRunning {
		t.Fatalf("x = %s, want running", got)
	}
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusDone)
}

// The sweep decides, dispatches and finalizes when every event is lost.
func TestExitHandler_SweepRepairsLostEvents(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	wf.SweepCheckInterval = 20 * time.Millisecond
	wf.SweepInterval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)

	// a fails; its completion event is lost. b is cascade-skipped by nobody,
	// so mark it as the scheduler would have.
	complete := func(id string, st StepStatus) {
		rec, rev, err := wf.Store.GetStep(ctx, dag.ID(), id)
		if err != nil {
			t.Fatal(err)
		}
		rec.Status = st
		if _, err := wf.Store.PutStep(ctx, dag.ID(), id, rec, rev); err != nil {
			t.Fatal(err)
		}
	}
	complete("a", StatusFailed)
	complete("b", StatusSkipped)

	x := waitStepEnqueued(t, enq, "x", 2*time.Second)
	if out := exitOutcomeArg(t, x); out.Status != DAGStatusFailed {
		t.Fatalf("exit outcome = %s, want failed", out.Status)
	}
	complete("x", StatusDone) // its event is lost too
	assertFinal(t, wf, enq, dag.ID(), DAGStatusFailed)
}

// The sweep cancels a pending step a Cancel missed (a dynamic add that raced
// it), so the exit handler is not stuck behind it.
func TestExitHandler_SweepCancelsStraggler(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	wf.SweepCheckInterval = 20 * time.Millisecond
	wf.SweepInterval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf, StartPaused()); err != nil {
		t.Fatal(err)
	}
	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "x", time.Second)
	// A late dynamic step lands under the finalizing meta.
	if _, err := wf.Store.PutStep(ctx, dag.ID(), "late", StepRecord{
		DAGID: dag.ID(), StepID: "late", FnName: "x", ArgsJSON: json.RawMessage(`[]`), Status: StatusPending,
	}, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for stepStatus(t, wf, dag.ID(), "late") != StatusCanceled {
		if time.Now().After(deadline) {
			t.Fatal("straggler never canceled")
		}
		time.Sleep(10 * time.Millisecond)
	}
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusCanceled)
}

// Cancel and the last completion race on the meta CAS: exactly one outcome is
// decided, the exit handler runs once with it, and the DAG ends with it.
func TestExitHandler_CancelRacesLastCompletion(t *testing.T) {
	const rounds = 200
	outcomes := map[DAGStatus]int{}
	for i := 0; i < rounds; i++ {
		wf, dag, enq := exitDAG(t)
		ctx, cancel := context.WithCancel(context.Background())
		startScheduler(t, wf, ctx)
		if err := dag.Submit(ctx, wf); err != nil {
			t.Fatal(err)
		}
		waitStepEnqueued(t, enq, "a", time.Second)
		emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
		waitStepEnqueued(t, enq, "b", time.Second)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := Cancel(ctx, wf, dag.ID()); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
		}()
		wg.Wait()

		x := waitStepEnqueued(t, enq, "x", time.Second)
		out := exitOutcomeArg(t, x).Status
		if m := getMeta(t, wf, dag.ID()); m.Outcome != out {
			t.Fatalf("round %d: meta outcome %s, handler got %s", i, m.Outcome, out)
		}
		emulateHook(t, wf, dag.ID(), "x", nil, nil)
		if got := waitMetaStatus(t, wf, dag.ID(), out, 2*time.Second); got != out {
			t.Fatalf("round %d: final %s, want %s", i, got, out)
		}
		if n := len(enq.stepTasks("x")); n != 1 {
			t.Fatalf("round %d: exit handler enqueued %d times", i, n)
		}
		outcomes[out]++
		cancel()
	}
	t.Logf("outcomes over %d rounds: %v", rounds, outcomes)
}

func TestExitHandler_PauseNeverHoldsIt(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	if err := Pause(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := wf.Store.GetStep(ctx, dag.ID(), "x")
	if rec.Held {
		t.Fatal("Pause held the exit handler")
	}
	if err := Resume(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	waitStepEnqueued(t, enq, "b", time.Second)
	emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
	waitStepEnqueued(t, enq, "x", time.Second)
	if err := Pause(ctx, wf, dag.ID()); !errors.Is(err, ErrDAGNotRunning) {
		t.Fatalf("Pause of a finalizing DAG = %v, want ErrDAGNotRunning", err)
	}
	if err := Resume(ctx, wf, dag.ID()); !errors.Is(err, ErrDAGNotPaused) {
		t.Fatalf("Resume of a finalizing DAG = %v, want ErrDAGNotPaused", err)
	}
}

func TestExitHandler_DynamicSteps(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	cd := &ContextDAG{wf: wf, dagID: dag.ID(), parentStep: "a"}
	if _, err := cd.StepOpts("dyn-exit", hCleanup, []StepOption{ExitHandler()}, ExitOutcomeRef(), "u"); err == nil {
		t.Fatal("dynamic ExitHandler accepted")
	}
	if _, err := cd.StepOpts("dyn-ref", hCleanup, nil, ExitOutcomeRef(), "u"); err == nil {
		t.Fatal("ExitOutcomeRef accepted in a dynamic step")
	}
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	waitStepEnqueued(t, enq, "b", time.Second)
	emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
	waitStepEnqueued(t, enq, "x", time.Second)
	cx := &ContextDAG{wf: wf, dagID: dag.ID(), parentStep: "x"}
	if _, err := cx.Step("from-exit", noopA, 1); !errors.Is(err, ErrDAGFinalizing) {
		t.Fatalf("step added by the exit handler: %v, want ErrDAGFinalizing", err)
	}
}

func TestExitHandler_SubmitValidation(t *testing.T) {
	enq := &captureEnq{}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	cases := []struct {
		name  string
		build func(d *DAG)
	}{
		{"only exit handlers", func(d *DAG) {
			d.StepOpts("x", hCleanup, []StepOption{ExitHandler()}, ExitOutcomeRef(), "u")
		}},
		{"required Ref", func(d *DAG) {
			a := d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler()}, a.Ref())
		}},
		{"After", func(d *DAG) {
			a := d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler(), After(a)}, 1)
		}},
		{"AfterAny", func(d *DAG) {
			a := d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler(), AfterAny(a)}, 1)
		}},
		{"ColocateWith", func(d *DAG) {
			a := d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler(), ColocateWith(a)}, 1)
		}},
		{"WaitForSignal", func(d *DAG) {
			d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler(), WaitForSignal("go")}, 1)
		}},
		{"SignalRef", func(d *DAG) {
			d.Step("a", noopA, 1)
			d.StepOpts("x", noopWithSignal, []StepOption{ExitHandler()}, SignalRef("go"), 1)
		}},
		{"BreakAfter", func(d *DAG) {
			d.Step("a", noopA, 1)
			d.StepOpts("x", noopA, []StepOption{ExitHandler(), BreakAfter("bp")}, 1)
		}},
		{"ref to another exit handler", func(d *DAG) {
			d.Step("a", noopA, 1)
			x := d.StepOpts("x", noopA, []StepOption{ExitHandler()}, 1)
			d.StepOpts("y", noopA, []StepOption{ExitHandler()}, x.RefOrDefault(0))
		}},
		{"step depends on an exit handler", func(d *DAG) {
			x := d.StepOpts("x", noopA, []StepOption{ExitHandler()}, 1)
			d.StepOpts("a", noopA, []StepOption{AfterAny(x)}, 1)
		}},
		{"ExitOutcomeRef in a body step", func(d *DAG) {
			d.Step("a", hCleanup, ExitOutcomeRef(), "u")
		}},
		{"reserved signal name", func(d *DAG) {
			d.StepOpts("a", noopA, []StepOption{WaitForSignal("__ebind/exit")}, 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := New()
			tc.build(d)
			if err := d.Submit(context.Background(), wf); err == nil {
				t.Fatal("Submit accepted an invalid DAG")
			}
			if _, _, err := wf.Store.GetMeta(context.Background(), d.ID()); !errors.Is(err, ErrDAGNotFound) {
				t.Fatalf("meta persisted after a rejected Submit: %v", err)
			}
		})
	}

	// Allowed: RefOrDefault to a body step, several exit handlers, BreakBefore.
	d := New()
	a := d.Step("a", noopA, 1)
	d.StepOpts("x", noopA, []StepOption{ExitHandler(), BreakBefore("bp")}, a.RefOrDefault(0))
	d.StepOpts("y", hCleanup, []StepOption{ExitHandler(), Optional()}, ExitOutcomeRef(), "u")
	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatalf("valid DAG rejected: %v", err)
	}
	m := getMeta(t, wf, d.ID())
	if len(m.ExitHandlers) != 2 {
		t.Fatalf("meta.ExitHandlers = %v, want [x y]", m.ExitHandlers)
	}

	if _, err := Signal(context.Background(), wf, d.ID(), "__ebind/exit", nil); err == nil {
		t.Fatal("Signal delivered a reserved name")
	}
}

// Several exit handlers run in parallel; the DAG ends when all have ended.
func TestExitHandler_Several(t *testing.T) {
	wf, dag, enq := exitDAG(t)
	dag.StepOpts("y", hCleanup, []StepOption{ExitHandler()}, ExitOutcomeRef(), "u1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	emulateHook(t, wf, dag.ID(), "a", []byte(`2`), nil)
	waitStepEnqueued(t, enq, "b", time.Second)
	emulateHook(t, wf, dag.ID(), "b", []byte(`3`), nil)
	waitStepEnqueued(t, enq, "x", time.Second)
	waitStepEnqueued(t, enq, "y", time.Second)
	emulateHook(t, wf, dag.ID(), "x", nil, nil)
	time.Sleep(50 * time.Millisecond)
	if got := getMeta(t, wf, dag.ID()).Status; got != DAGStatusFinalizing {
		t.Fatalf("status = %s with y still running, want finalizing", got)
	}
	emulateHook(t, wf, dag.ID(), "y", nil, nil)
	assertFinal(t, wf, enq, dag.ID(), DAGStatusDone)
}

// A DAG without exit handlers still cancels at once.
func TestExitHandler_NoneCancelUnchanged(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitStepEnqueued(t, enq, "a", time.Second)
	if err := Cancel(ctx, wf, dag.ID()); err != nil {
		t.Fatal(err)
	}
	if got := getMeta(t, wf, dag.ID()).Status; got != DAGStatusCanceled {
		t.Fatalf("status = %s, want canceled", got)
	}
}
