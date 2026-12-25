package workflow_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// lostEnq drops the tasks of one step and reports success. With the scheduler
// stopped right after, the store holds what a process leaves that died
// between marking the step running and publishing its task.
type lostEnq struct {
	workflow.Enqueuer
	step    string
	dropped chan struct{}
}

func (e *lostEnq) Enqueue(ctx context.Context, t task.Task) error {
	if t.StepID != e.step {
		return e.Enqueuer.Enqueue(ctx, t)
	}
	close(e.dropped)
	return nil
}

// newProcess connects another process to the harness's deployment.
func (h *wfHarness) newProcess(t *testing.T) *workflow.Workflow {
	t.Helper()
	wf, err := workflow.NewFromNATS(context.Background(), h.nc, 1)
	if err != nil {
		t.Fatal(err)
	}
	wf.SweepCheckInterval = 50 * time.Millisecond
	wf.SweepInterval = 200 * time.Millisecond
	wf.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return wf
}

// A scheduler that dies between marking a step running and publishing its
// task: the next leader's sweep sends the task, and the DAG ends.
func TestIntegration_Dispatch_SchedulerDiesBeforePublish(t *testing.T) {
	for _, step := range []string{"next", "cleanup"} {
		t.Run(step, func(t *testing.T) {
			h := setupWorkerOnly(t)
			task.MustRegister(h.reg, hExitSlow)
			task.MustRegister(h.reg, hExitNext)
			task.MustRegister(h.reg, hExitCleanup)
			resetExitProbe()
			close(exitProbe.release)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			dying := h.newProcess(t)
			lost := &lostEnq{Enqueuer: dying.Enq, step: step, dropped: make(chan struct{})}
			dying.Enq = lost
			dctx, die := context.WithCancel(ctx)
			defer die()
			go func() { _ = dying.RunScheduler(dctx) }()

			d, _ := exitTestDAG()
			if err := d.Submit(ctx, h.wf); err != nil {
				t.Fatal(err)
			}
			select {
			case <-lost.dropped:
			case <-ctx.Done():
				t.Fatalf("step %s was never dispatched", step)
			}
			die()

			next := h.newProcess(t)
			go func() { _ = next.RunScheduler(ctx) }()
			waitDAGStatus(t, h, d.ID(), workflow.DAGStatusDone, 5*time.Second)
			if runs := exitRuns(); len(runs) != 1 || runs[0] != workflow.DAGStatusDone {
				t.Fatalf("exit handler runs = %v, want [done]", runs)
			}
		})
	}
}

// The task stream refuses publishes for longer than one dispatch retries.
// The steps that became ready meanwhile run once it is back.
func TestIntegration_Dispatch_TaskStreamUnavailable(t *testing.T) {
	h := setupWorkerOnly(t)
	task.MustRegister(h.reg, hExitSlow)
	task.MustRegister(h.reg, hExitNext)
	task.MustRegister(h.reg, hExitCleanup)
	resetExitProbe()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	wf := h.newProcess(t)
	wf.SweepInterval = time.Hour // the redelivered event must do it
	go func() { _ = wf.RunScheduler(ctx) }()

	d, _ := exitTestDAG()
	if err := d.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	<-exitProbe.started

	// Stop the stream from accepting tasks; the running one stays in it.
	s, err := h.js.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.CachedInfo().Config
	subjects := cfg.Subjects
	cfg.Subjects = []string{"ELSEWHERE.>"}
	if _, err := h.js.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	close(exitProbe.release)
	time.Sleep(7 * time.Second)
	cfg.Subjects = subjects
	if _, err := h.js.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	waitDAGStatus(t, h, d.ID(), workflow.DAGStatusDone, 15*time.Second)
	if runs := exitRuns(); len(runs) != 1 {
		t.Fatalf("exit handler ran %d times, want 1", len(runs))
	}
}
