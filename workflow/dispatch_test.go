package workflow

import (
	"context"
	"errors"
	"testing"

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
