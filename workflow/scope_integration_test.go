package workflow_test

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// approvedIncDbl is a fragment: in+1, then doubled once this instance's own
// "approved" signal arrives.
func approvedIncDbl(b workflow.Builder, in workflow.Ref) *workflow.Step {
	inc := b.Step("inc", hAdd, in, 1)
	approved := workflow.WaitForSignal(path.Join(b.Path(), "approved"))
	return b.StepOpts("dbl", hDouble, []workflow.StepOption{approved}, inc.Ref())
}

// Two instances of one fragment in a DAG on real NATS: scoped IDs persist and
// run, a scope glob breakpoint stops one instance while the other runs
// through, and per-instance signal names gate each instance separately.
func TestIntegration_ScopedFragments(t *testing.T) {
	h := setup(t)
	task.MustRegister(h.reg, hAdd)
	task.MustRegister(h.reg, hDouble)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	d := workflow.New()
	src := d.Step("src", hAdd, 1, 2)             // 3
	a := approvedIncDbl(d.Scope("a"), src.Ref()) // (3+1)*2 = 8
	b := approvedIncDbl(d.Scope("b"), src.Ref()) // 8
	sum := d.Step("sum", hAdd, a.Ref(), b.Ref())
	stopA := workflow.BeforeStep("a/*")
	if err := d.Submit(ctx, h.wf, workflow.WithArmedBreakpoints(stopA)); err != nil {
		t.Fatal(err)
	}

	// Instance b runs to completion once its own signal arrives, while every
	// step of instance a is stopped by the glob.
	if _, err := workflow.Signal(ctx, h.wf, d.ID(), "b/approved", nil); err != nil {
		t.Fatal(err)
	}
	if v, err := workflow.Await[int](ctx, h.wf, d.ID(), b); err != nil || v != 8 {
		t.Fatalf("b = %v, %v; want 8", v, err)
	}
	bp, err := workflow.WaitForBreakpoint(ctx, h.wf, d.ID(), stopA)
	if err != nil || bp.StepID != "a/inc" {
		t.Fatalf("breakpoint = %+v, %v; want a/inc", bp, err)
	}

	// Disarm: a/inc runs, then a/dbl must keep waiting, because "b/approved"
	// is not its signal.
	if _, err := workflow.DisarmBreakpoints(ctx, h.wf, d.ID(), stopA); err != nil {
		t.Fatal(err)
	}
	if v, err := workflow.AwaitByID[int](ctx, h.wf, d.ID(), "a/inc"); err != nil || v != 4 {
		t.Fatalf("a/inc = %v, %v; want 4", v, err)
	}
	time.Sleep(300 * time.Millisecond)
	rec, _, err := h.wf.Store.GetStep(ctx, d.ID(), "a/dbl")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != workflow.StatusPending {
		t.Fatalf("a/dbl status = %s before its signal; want pending", rec.Status)
	}

	if _, err := workflow.Signal(ctx, h.wf, d.ID(), "a/approved", nil); err != nil {
		t.Fatal(err)
	}
	if v, err := workflow.Await[int](ctx, h.wf, d.ID(), sum); err != nil || v != 16 {
		t.Fatalf("sum = %v, %v; want 16", v, err)
	}
}

// Submit rejects a bad step ID before writing anything, so NATS never sees a
// half-written DAG.
func TestIntegration_InvalidStepIDPersistsNothing(t *testing.T) {
	h := setup(t)
	task.MustRegister(h.reg, hAdd)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	d := workflow.New()
	d.Step("first", hAdd, 1, 2)
	d.Step("bad:id", hAdd, 1, 2)
	if err := d.Submit(ctx, h.wf); err == nil {
		t.Fatal("Submit accepted an invalid step ID")
	}
	if _, _, err := h.wf.Store.GetMeta(ctx, d.ID()); err == nil {
		t.Fatal("meta was persisted for a rejected DAG")
	}
	if steps, err := h.wf.Store.ListSteps(ctx, d.ID()); err != nil || len(steps) != 0 {
		t.Fatalf("ListSteps = %v, %v; want none", steps, err)
	}
}
