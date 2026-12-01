package workflow

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// submitWithDynamicParent submits a one-root DAG built with opts and returns a
// ContextDAG as the root's handler would see it. No scheduler is needed: the
// assertions are on the step record StepOpts persists.
func submitWithDynamicParent(t *testing.T, opts ...DAGOption) (*Workflow, *DAG, *ContextDAG) {
	t.Helper()
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	dag := New(opts...)
	_ = dag.Step("root", noopA, 1)
	if err := dag.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	return wf, dag, &ContextDAG{wf: wf, dagID: dag.ID(), parentStep: "root"}
}

func storedPolicy(t *testing.T, wf *Workflow, dagID, stepID string) *task.RetryPolicy {
	t.Helper()
	rec, _, err := wf.Store.GetStep(context.Background(), dagID, stepID)
	if err != nil {
		t.Fatalf("GetStep(%s): %v", stepID, err)
	}
	return rec.Policy
}

func TestContextDAG_DynamicStep_InheritsDAGDefaultRetry(t *testing.T) {
	p := task.RetryPolicy{
		InitialInterval:        5 * time.Millisecond,
		BackoffCoefficient:     1.5,
		MaximumInterval:        50 * time.Millisecond,
		MaximumAttempts:        1,
		NonRetryableErrorKinds: []string{"fatal"},
	}
	wf, dag, cd := submitWithDynamicParent(t, WithRetry(p))

	if _, err := cd.Step("dyn", noopA, 2); err != nil {
		t.Fatal(err)
	}
	got := storedPolicy(t, wf, dag.ID(), "dyn")
	if got == nil {
		t.Fatal("dynamic step Policy = nil; want the DAG's WithRetry default")
	}
	if !reflect.DeepEqual(*got, p) {
		t.Fatalf("dynamic step Policy = %+v; want %+v", *got, p)
	}

	// The step's policy is a copy: mutating it must not reach the DAG meta.
	got.NonRetryableErrorKinds[0] = "mutated"
	meta, _, err := wf.Store.GetMeta(context.Background(), dag.ID())
	if err != nil {
		t.Fatal(err)
	}
	if k := meta.DefaultPolicy.NonRetryableErrorKinds[0]; k != "fatal" {
		t.Fatalf("meta DefaultPolicy aliased by dynamic step: kind = %q", k)
	}
}

func TestContextDAG_DynamicStep_StepRetryOverridesDAGDefault(t *testing.T) {
	dagDefault := task.RetryPolicy{MaximumAttempts: 1}
	override := task.RetryPolicy{
		InitialInterval:    time.Millisecond,
		BackoffCoefficient: 2,
		MaximumInterval:    10 * time.Millisecond,
		MaximumAttempts:    7,
	}
	wf, dag, cd := submitWithDynamicParent(t, WithRetry(dagDefault))

	if _, err := cd.StepOpts("dyn", noopA, []StepOption{WithStepRetry(override)}, 2); err != nil {
		t.Fatal(err)
	}
	got := storedPolicy(t, wf, dag.ID(), "dyn")
	if got == nil || !reflect.DeepEqual(*got, override) {
		t.Fatalf("dynamic step Policy = %+v; want WithStepRetry override %+v", got, override)
	}
}

func TestContextDAG_DynamicStep_NoDAGDefault_LeavesPolicyNil(t *testing.T) {
	wf, dag, cd := submitWithDynamicParent(t)

	if _, err := cd.Step("dyn", noopA, 2); err != nil {
		t.Fatal(err)
	}
	if got := storedPolicy(t, wf, dag.ID(), "dyn"); got != nil {
		t.Fatalf("dynamic step Policy = %+v; want nil (worker default applies)", *got)
	}
}
