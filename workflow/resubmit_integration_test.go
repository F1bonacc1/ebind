package workflow_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// A DAG with a pinned ID can be deleted and submitted again. Each submission
// is its own DAG and must run its own tasks, also inside the task stream's
// dedupe window (5m) of the previous one's, whose steps have the same IDs.

// resubmitProbe records handler runs as "<handler>(<arg>)", and holds the
// first run of hResubSlow until release is closed.
var resubmitProbe struct {
	mu      sync.Mutex
	runs    []string
	started chan struct{}
	release chan struct{}
}

func resetResubmitProbe() {
	resubmitProbe.mu.Lock()
	defer resubmitProbe.mu.Unlock()
	resubmitProbe.runs = nil
	resubmitProbe.started = make(chan struct{})
	resubmitProbe.release = make(chan struct{})
}

func recordResubmitRun(name string, arg any) {
	resubmitProbe.mu.Lock()
	defer resubmitProbe.mu.Unlock()
	resubmitProbe.runs = append(resubmitProbe.runs, fmt.Sprintf("%s(%v)", name, arg))
}

func resubmitRuns() []string {
	resubmitProbe.mu.Lock()
	defer resubmitProbe.mu.Unlock()
	return slices.Sorted(slices.Values(resubmitProbe.runs))
}

func hResubRoot(_ context.Context, round int) (int, error) {
	recordResubmitRun("root", round)
	return round, nil
}

func hResubParent(ctx context.Context, round int) (int, error) {
	recordResubmitRun("parent", round)
	_, err := workflow.FromContext(ctx).Step("child", hResubChild, round)
	return round, err
}

func hResubChild(_ context.Context, round int) error {
	recordResubmitRun("child", round)
	return nil
}

func hResubExit(_ context.Context, out workflow.ExitOutcome, round int) error {
	recordResubmitRun("exit-"+string(out.Status), round)
	return nil
}

// hResubSlow blocks in round 1 until the test releases it, whatever happens
// to its DAG meanwhile.
func hResubSlow(ctx context.Context, round int) (int, error) {
	recordResubmitRun("slow", round)
	if round != 1 {
		return round, nil
	}
	resubmitProbe.mu.Lock()
	started, release := resubmitProbe.started, resubmitProbe.release
	resubmitProbe.mu.Unlock()
	close(started)
	select {
	case <-release:
		return round, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// waitResubmitted waits for the DAG to end done, and on a timeout says which
// steps are stuck and how many tasks were ever stored.
func waitResubmitted(t *testing.T, h *wfHarness, dagID string, round int) {
	t.Helper()
	ctx := context.Background()
	var meta workflow.DAGMeta
	var steps []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var recs []workflow.StepRecord
		meta, recs, _ = workflow.DAGInfo(ctx, h.wf, dagID)
		if meta.Status == workflow.DAGStatusDone {
			return
		}
		steps = steps[:0]
		for _, r := range recs {
			steps = append(steps, fmt.Sprintf("%s=%s", r.StepID, r.Status))
		}
		time.Sleep(20 * time.Millisecond)
	}
	stored := "unknown"
	if s, err := h.js.Stream(ctx, stream.TaskStream); err == nil {
		stored = fmt.Sprint(s.CachedInfo().State.LastSeq)
	}
	t.Fatalf("submission %d: DAG is %s, want done; steps %v; tasks ever stored: %s; handler runs: %v",
		round, meta.Status, steps, stored, resubmitRuns())
}

func TestIntegration_PinnedDAG_ResubmittedAfterDelete_Runs(t *testing.T) {
	h := setup(t)
	resetResubmitProbe()
	task.MustRegister(h.reg, hResubRoot)
	ctx := context.Background()

	for round := 1; round <= 2; round++ {
		d := workflow.New(workflow.WithDAGID("pinned"))
		root := d.Step("root", hResubRoot, round)
		if err := d.Submit(ctx, h.wf); err != nil {
			t.Fatal(err)
		}
		waitResubmitted(t, h, d.ID(), round)
		if got, err := workflow.AwaitByID[int](ctx, h.wf, d.ID(), root.ID()); err != nil || got != round {
			t.Errorf("submission %d: result = %d, %v; want %d", round, got, err, round)
		}
		if err := workflow.DeleteDAG(ctx, h.wf, d.ID()); err != nil {
			t.Fatal(err)
		}
	}
}

// Every way a step is dispatched: a root (by Submit), a dependent, a dynamic
// step and an exit handler (by the scheduler). Each runs once per submission.
func TestIntegration_PinnedDAG_ResubmittedAfterDelete_EveryStepRuns(t *testing.T) {
	h := setup(t)
	resetResubmitProbe()
	task.MustRegister(h.reg, hResubRoot)
	task.MustRegister(h.reg, hResubParent)
	task.MustRegister(h.reg, hResubChild)
	task.MustRegister(h.reg, hResubExit)
	ctx := context.Background()

	var want []string
	for round := 1; round <= 3; round++ {
		d := workflow.New(workflow.WithDAGID("pinned"))
		root := d.Step("root", hResubRoot, round)
		d.Step("parent", hResubParent, root.Ref())
		d.StepOpts("exit", hResubExit, []workflow.StepOption{workflow.ExitHandler()},
			workflow.ExitOutcomeRef(), round)
		if err := d.Submit(ctx, h.wf); err != nil {
			t.Fatal(err)
		}
		waitResubmitted(t, h, d.ID(), round)
		for _, name := range []string{"root", "parent", "child", "exit-done"} {
			want = append(want, fmt.Sprintf("%s(%d)", name, round))
		}
		if err := workflow.DeleteDAG(ctx, h.wf, d.ID()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(want)
	if got := resubmitRuns(); !slices.Equal(got, want) {
		t.Errorf("handler runs = %v, want %v", got, want)
	}
}

// A DAG deleted while one of its steps runs leaves that task behind. When it
// ends, it must not complete the step of the DAG submitted since under the
// same ID: that step has its own task, with its own args.
func TestIntegration_PinnedDAG_LeftoverTaskDoesNotCompleteResubmittedStep(t *testing.T) {
	h := setup(t)
	resetResubmitProbe()
	task.MustRegister(h.reg, hResubSlow)
	ctx := context.Background()

	first := workflow.New(workflow.WithDAGID("pinned"))
	first.Step("slow", hResubSlow, 1)
	if err := first.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	select {
	case <-resubmitProbe.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first DAG's step did not start")
	}
	if err := workflow.DeleteDAG(ctx, h.wf, first.ID()); err != nil {
		t.Fatal(err)
	}

	// Held by a breakpoint, so the leftover task ends while the new step is
	// not even dispatched.
	second := workflow.New(workflow.WithDAGID("pinned"))
	second.Step("slow", hResubSlow, 2)
	if err := second.Submit(ctx, h.wf, workflow.WithArmedBreakpoints(workflow.BeforeStep("slow"))); err != nil {
		t.Fatal(err)
	}
	close(resubmitProbe.release)
	waitTaskStreamEmpty(t, h)
	rec, _, err := h.wf.Store.GetStepLatest(ctx, second.ID(), "slow")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != workflow.StatusPending {
		t.Errorf("the deleted DAG's task moved the new DAG's step to %s, want it still pending", rec.Status)
	}

	if _, err := workflow.ReleaseStep(ctx, h.wf, second.ID(), "slow", workflow.BPPositionBefore); err != nil {
		t.Fatal(err)
	}
	waitResubmitted(t, h, second.ID(), 2)
	if got, err := workflow.AwaitByID[int](ctx, h.wf, second.ID(), "slow"); err != nil || got != 2 {
		t.Errorf("result = %d, %v; want 2, from the new DAG's own args", got, err)
	}
}

// Sweeps of several schedulers send the task of a running step again. In a
// resubmitted DAG it must be recognized as the step's own task, and not run
// the step twice.
func TestIntegration_PinnedDAG_SweepDoesNotRunResubmittedStepTwice(t *testing.T) {
	h := setupWorkerOnly(t)
	resetResubmitProbe()
	task.MustRegister(h.reg, hResubSlow)
	task.MustRegister(h.reg, hResubRoot)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	startSchedulers := func() {
		for range 3 {
			wf := h.newProcess(t)
			go func() { _ = wf.RunScheduler(ctx) }()
		}
	}
	startSchedulers()

	first := workflow.New(workflow.WithDAGID("pinned"))
	first.Step("slow", hResubSlow, 2)
	if err := first.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	waitResubmitted(t, h, first.ID(), 1)
	if err := workflow.DeleteDAG(ctx, h.wf, first.ID()); err != nil {
		t.Fatal(err)
	}

	second := workflow.New(workflow.WithDAGID("pinned"))
	slow := second.Step("slow", hResubSlow, 1)
	second.Step("next", hResubRoot, slow.Ref())
	if err := second.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	select {
	case <-resubmitProbe.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the resubmitted DAG's step did not start")
	}
	startSchedulers()       // none of these knows that the step has a task
	time.Sleep(time.Second) // several sweeps each
	close(resubmitProbe.release)
	waitResubmitted(t, h, second.ID(), 2)
	want := []string{"root(1)", "slow(1)", "slow(2)"}
	if got := resubmitRuns(); !slices.Equal(got, want) {
		t.Errorf("handler runs = %v, want %v", got, want)
	}
}

// waitTaskStreamEmpty waits until every stored task was settled.
func waitTaskStreamEmpty(t *testing.T, h *wfHarness) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, err := h.js.Stream(ctx, stream.TaskStream)
		if err == nil && s.CachedInfo().State.Msgs == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("tasks are still queued or running")
}
