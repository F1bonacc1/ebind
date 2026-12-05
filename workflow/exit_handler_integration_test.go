package workflow_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// exitProbe records exit-handler runs and gates the slow step.
var exitProbe struct {
	mu       sync.Mutex
	runs     []workflow.DAGStatus
	started  chan struct{}
	release  chan struct{}
	ranAfter bool // the slow step had ended when the exit handler ran
	slowDone bool
}

func resetExitProbe() {
	exitProbe.mu.Lock()
	defer exitProbe.mu.Unlock()
	exitProbe.runs = nil
	exitProbe.started = make(chan struct{})
	exitProbe.release = make(chan struct{})
	exitProbe.ranAfter = false
	exitProbe.slowDone = false
}

func hExitSlow(ctx context.Context) (int, error) {
	exitProbe.mu.Lock()
	started, release := exitProbe.started, exitProbe.release
	exitProbe.mu.Unlock()
	close(started)
	select {
	case <-release:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	exitProbe.mu.Lock()
	exitProbe.slowDone = true
	exitProbe.mu.Unlock()
	return 1, nil
}

func hExitNext(_ context.Context, x int) (int, error) { return x + 1, nil }

func hExitCleanup(_ context.Context, out workflow.ExitOutcome, tag string) error {
	exitProbe.mu.Lock()
	defer exitProbe.mu.Unlock()
	exitProbe.runs = append(exitProbe.runs, out.Status)
	exitProbe.ranAfter = exitProbe.slowDone
	return nil
}

func exitRuns() []workflow.DAGStatus {
	exitProbe.mu.Lock()
	defer exitProbe.mu.Unlock()
	return append([]workflow.DAGStatus(nil), exitProbe.runs...)
}

func waitDAGStatus(t *testing.T, h *wfHarness, dagID string, want workflow.DAGStatus, timeout time.Duration) workflow.DAGMeta {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var m workflow.DAGMeta
	for time.Now().Before(deadline) {
		m, _, _ = h.wf.Store.GetMeta(context.Background(), dagID)
		if m.Status == want {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("DAG %s status = %s, want %s", dagID, m.Status, want)
	return m
}

func exitTestDAG() (*workflow.DAG, *workflow.Step) {
	d := workflow.New()
	slow := d.Step("slow", hExitSlow)
	d.Step("next", hExitNext, slow.Ref())
	d.StepOpts("cleanup", hExitCleanup, []workflow.StepOption{workflow.ExitHandler()},
		workflow.ExitOutcomeRef(), "u1")
	return d, slow
}

// Cancel while a step runs: the exit handler runs once, after that step has
// ended, with the canceled outcome; the exclusive key stays held until then.
func TestIntegration_ExitHandler_CancelWhileStepRuns(t *testing.T) {
	h := setup(t)
	task.MustRegister(h.reg, hExitSlow)
	task.MustRegister(h.reg, hExitNext)
	task.MustRegister(h.reg, hExitCleanup)
	resetExitProbe()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d, _ := exitTestDAG()
	if err := d.Submit(ctx, h.wf, workflow.ExclusiveKey("upgrade")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exitProbe.started:
	case <-ctx.Done():
		t.Fatal("slow step never started")
	}

	if err := workflow.Cancel(ctx, h.wf, d.ID()); err != nil {
		t.Fatal(err)
	}
	m, _, err := h.wf.Store.GetMeta(ctx, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != workflow.DAGStatusFinalizing || m.Outcome != workflow.DAGStatusCanceled {
		t.Fatalf("meta after Cancel = %s/%s, want finalizing/canceled", m.Status, m.Outcome)
	}
	// Still held: the DAG has not ended.
	other, _ := exitTestDAG()
	if err := other.Submit(ctx, h.wf, workflow.ExclusiveKey("upgrade")); !errors.Is(err, workflow.ErrExclusiveKeyHeld) {
		t.Fatalf("second Submit while finalizing = %v, want ErrExclusiveKeyHeld", err)
	}
	time.Sleep(300 * time.Millisecond)
	if runs := exitRuns(); len(runs) != 0 {
		t.Fatalf("exit handler ran while the slow step runs: %v", runs)
	}

	close(exitProbe.release)
	waitDAGStatus(t, h, d.ID(), workflow.DAGStatusCanceled, 10*time.Second)
	if runs := exitRuns(); len(runs) != 1 || runs[0] != workflow.DAGStatusCanceled {
		t.Fatalf("exit handler runs = %v, want [canceled]", runs)
	}
	exitProbe.mu.Lock()
	ranAfter := exitProbe.ranAfter
	exitProbe.mu.Unlock()
	if !ranAfter {
		t.Fatal("exit handler ran before the slow step ended")
	}
	_, steps, err := workflow.DAGInfo(ctx, h.wf, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		want := map[string]workflow.StepStatus{
			"slow": workflow.StatusDone, "next": workflow.StatusCanceled, "cleanup": workflow.StatusDone,
		}[s.StepID]
		if s.Status != want {
			t.Errorf("step %s = %s, want %s", s.StepID, s.Status, want)
		}
	}

	// The DAG ended, so the key is free again.
	resetExitProbe()
	close(exitProbe.release)
	third, _ := exitTestDAG()
	if err := third.Submit(ctx, h.wf, workflow.ExclusiveKey("upgrade")); err != nil {
		t.Fatalf("Submit after the DAG ended: %v", err)
	}
	waitDAGStatus(t, h, third.ID(), workflow.DAGStatusDone, 10*time.Second)
	if runs := exitRuns(); len(runs) != 1 || runs[0] != workflow.DAGStatusDone {
		t.Fatalf("exit handler runs = %v, want [done]", runs)
	}
}
