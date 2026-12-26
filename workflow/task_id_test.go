package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// taskIDs returns the IDs sent for one step, in order.
func (c *captureEnq) taskIDs(stepID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, t := range c.tasks {
		if t.StepID == stepID {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// recordingEnq records every send, re-sends by the sweep included, and drops
// nothing: whether JetStream would is what the recorded IDs tell.
type recordingEnq struct{ captureEnq }

func (e *recordingEnq) Resend(ctx context.Context, t task.Task) (bool, error) {
	return false, e.Enqueue(ctx, t)
}

func (e *recordingEnq) DedupeWindow(context.Context) (time.Duration, error) {
	return 5 * time.Minute, nil
}

// dispatchFrom runs one scheduler pass over a state read earlier, the way a
// second scheduler does when it loses a race.
func dispatchFrom(t *testing.T, wf *Workflow, state *DAGState, stepIDs ...string) {
	t.Helper()
	if err := (&Scheduler{wf: wf}).enqueueReady(context.Background(), state, stepIDs); err != nil {
		t.Fatal(err)
	}
}

func loadTestState(t *testing.T, wf *Workflow, dagID string) *DAGState {
	t.Helper()
	state, err := (&Scheduler{wf: wf}).loadState(context.Background(), dagID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func submitDAG(t *testing.T, wf *Workflow, d *DAG) {
	t.Helper()
	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
}

func TestTaskRun(t *testing.T) {
	for _, tc := range []struct{ id, want string }{
		{"d:s", ""},
		{"d:s:run-1", "run-1"},
		{"d:s/t:run-1", ""}, // another step's
		{"0b1e", ""},        // not a step's ID at all
		{"", ""},
	} {
		if got := taskRun(&task.Task{ID: tc.id, DAGID: "d", StepID: "s"}); got != tc.want {
			t.Errorf("taskRun(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
	id := stepTaskID("d", "s", "r")
	if got := taskRun(&task.Task{ID: id, DAGID: "d", StepID: "s"}); got != "r" {
		t.Errorf("taskRun(%q) = %q, want the run it was built with", id, got)
	}
}

// A generated DAG ID can't be reused, so its steps keep the ID that every
// older scheduler derives, and their records say nothing about it.
func TestTaskID_GeneratedDAGID_KeepsDefaultForm(t *testing.T) {
	enq := &captureEnq{}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	d := twoStepDAG()
	submitDAG(t, wf, d)
	if got, want := enq.taskIDs("a"), []string{d.ID() + ":a"}; !slices.Equal(got, want) {
		t.Errorf("root sent as %v, want %v", got, want)
	}
	rec := stepRec(t, wf, d.ID(), "b")
	if data, err := json.Marshal(rec); err != nil || strings.Contains(string(data), "task_id") {
		t.Errorf("record = %s, %v; want no task_id", data, err)
	}
	if got, want := rec.taskID(), d.ID()+":b"; got != want {
		t.Errorf("dependent would be sent as %s, want %s", got, want)
	}
}

// All steps of one submission share its run, and no two submissions do.
func TestTaskID_PinnedDAGID_UniquePerSubmission(t *testing.T) {
	ctx := context.Background()
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	seen := map[string]bool{}
	for range 2 {
		d := twoStepDAG(WithDAGID("pin"))
		submitDAG(t, wf, d)
		a, b := stepRec(t, wf, "pin", "a").TaskID, stepRec(t, wf, "pin", "b").TaskID
		run, ok := strings.CutPrefix(a, "pin:a:")
		if !ok || run == "" || b != "pin:b:"+run {
			t.Errorf("task IDs %q and %q, want pin:a:<run> and pin:b:<same run>", a, b)
		}
		if seen[run] {
			t.Errorf("run %q used by two submissions", run)
		}
		seen[run] = true
		if err := DeleteDAG(ctx, wf, "pin"); err != nil {
			t.Fatal(err)
		}
	}
}

// ErrSubmitUncertain, then delete, then the same *DAG again. The first commit
// may have landed and dispatched the root, so the second one needs its own ID
// although DAGMeta.SubmitID is the same.
func TestTaskID_SameDAGResubmittedAfterUncertain(t *testing.T) {
	ctx := context.Background()
	store := &createFaultStore{MemStore: NewMemStore(), uncertainNext: 1}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	d := twoStepDAG(WithDAGID("pin"))
	if err := d.Submit(ctx, wf); !errors.Is(err, ErrSubmitUncertain) {
		t.Fatalf("Submit = %v, want ErrSubmitUncertain", err)
	}
	first := stepRec(t, wf, "pin", "a").TaskID

	// A plain retry finds its commit and leaves the stored ID alone.
	submitDAG(t, wf, d)
	if got := stepRec(t, wf, "pin", "a").TaskID; got != first {
		t.Errorf("the retry changed the task ID from %q to %q", first, got)
	}

	store.uncertainNext = 1
	d = twoStepDAG(WithDAGID("pin2"))
	if err := d.Submit(ctx, wf); !errors.Is(err, ErrSubmitUncertain) {
		t.Fatalf("Submit = %v, want ErrSubmitUncertain", err)
	}
	first = stepRec(t, wf, "pin2", "a").TaskID
	if err := DeleteDAG(ctx, wf, "pin2"); err != nil {
		t.Fatal(err)
	}
	submitDAG(t, wf, d)
	if got := stepRec(t, wf, "pin2", "a").TaskID; got == first {
		t.Errorf("task ID %q reused after the DAG was deleted", got)
	}
}

// A dynamic step gets the run of the task that added it.
func TestTaskID_DynamicStepInheritsRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []DAGOption
		pinned bool
	}{{"pinned", []DAGOption{WithDAGID("pin")}, true}, {"generated", nil, false}} {
		t.Run(tc.name, func(t *testing.T) {
			enq := &captureEnq{}
			wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
			d := twoStepDAG(tc.opts...)
			submitDAG(t, wf, d)
			parent := enq.tasks[0]
			_, err := wf.ContextMiddleware()(func(ctx context.Context, _ *task.Task) ([]byte, error) {
				_, err := FromContext(ctx).Step("dyn", noopA, 1)
				return nil, err
			})(context.Background(), &parent)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if tc.pinned {
				want = "pin:dyn:" + taskRun(&parent)
			}
			if got := stepRec(t, wf, d.ID(), "dyn").TaskID; got != want {
				t.Errorf("dynamic step's TaskID = %q, want %q", got, want)
			}
		})
	}
}

// Two dispatches of one step must carry the same ID, or it runs twice.
// "Older release" is a process that rewrites a record without task_id.
func TestTaskID_EveryDispatchOfAStepAgrees(t *testing.T) {
	ctx := context.Background()
	newDAG := func(t *testing.T) (*Workflow, *recordingEnq) {
		enq := &recordingEnq{}
		wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
		d := New(WithDAGID("pin"))
		d.Step("root", noopA, 1)
		d.StepOpts("gated", noopA, []StepOption{WaitForSignal("go")}, 1)
		submitDAG(t, wf, d)
		if _, err := Signal(ctx, wf, "pin", "go", nil); err != nil {
			t.Fatal(err)
		}
		return wf, enq
	}
	assertOneID := func(t *testing.T, enq *recordingEnq, stepID string, sends int) string {
		t.Helper()
		ids := enq.taskIDs(stepID)
		if len(ids) != sends || len(slices.Compact(slices.Clone(ids))) != 1 {
			t.Fatalf("%s sent as %v, want %d sends with one ID", stepID, ids, sends)
		}
		return ids[0]
	}

	t.Run("two schedulers", func(t *testing.T) {
		wf, enq := newDAG(t)
		late := loadTestState(t, wf, "pin")
		dispatchFrom(t, wf, loadTestState(t, wf, "pin"), "gated")
		dispatchFrom(t, wf, late, "gated")
		if id := assertOneID(t, enq, "gated", 2); id == "pin:gated" {
			t.Errorf("sent as %q, want an ID unique to the submission", id)
		}
	})

	t.Run("Submit and a scheduler", func(t *testing.T) {
		wf, enq := newDAG(t)
		late := loadTestState(t, wf, "pin") // as if read before Submit marked the root running
		root := late.Steps["root"]
		root.Status = StatusPending
		late.Steps["root"] = root
		dispatchFrom(t, wf, late, "root")
		assertOneID(t, enq, "root", 2)
	})

	t.Run("the sweep after Submit and a scheduler", func(t *testing.T) {
		wf, enq := newDAG(t)
		dispatchFrom(t, wf, loadTestState(t, wf, "pin"), "gated")
		mustSweep(t, &Scheduler{wf: wf})
		assertOneID(t, enq, "root", 2)
		assertOneID(t, enq, "gated", 2)
	})

	oldDispatch := func(t *testing.T, wf *Workflow, enq *recordingEnq) {
		t.Helper()
		rec, rev, err := wf.Store.GetStep(ctx, "pin", "gated")
		if err != nil {
			t.Fatal(err)
		}
		rec.Status, rec.StartedAt = StatusRunning, time.Now().UTC()
		rec.TaskID = ""
		if _, err := wf.Store.PutStep(ctx, "pin", "gated", rec, rev); err != nil {
			t.Fatal(err)
		}
		_ = enq.Enqueue(ctx, task.Task{ID: "pin:gated", DAGID: "pin", StepID: "gated"})
	}

	t.Run("a scheduler after one of an older release", func(t *testing.T) {
		wf, enq := newDAG(t)
		late := loadTestState(t, wf, "pin") // still has the task ID
		oldDispatch(t, wf, enq)
		dispatchFrom(t, wf, late, "gated")
		assertOneID(t, enq, "gated", 2)
	})

	t.Run("the sweep after a scheduler of an older release", func(t *testing.T) {
		wf, enq := newDAG(t)
		oldDispatch(t, wf, enq)
		mustSweep(t, &Scheduler{wf: wf})
		assertOneID(t, enq, "gated", 2)
	})
}

// The hook records the outcome of the step's own task only.
func TestHook_IgnoresTaskOfDeletedDAG(t *testing.T) {
	ctx := context.Background()
	for name, report := range map[string]func(h *StepHook, tk *task.Task) error{
		"done": func(h *StepHook, tk *task.Task) error { return h.OnStepDone(ctx, tk, []byte("1")) },
		"failed": func(h *StepHook, tk *task.Task) error {
			return h.OnStepFailed(ctx, tk, &task.TaskError{Kind: "x", Message: "y"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
			submitDAG(t, wf, twoStepDAG(WithDAGID("pin")))
			tap := tapBus(t, wf)
			own := stepRec(t, wf, "pin", "a").TaskID
			for _, id := range []string{"pin:a:deleted", "pin:a"} {
				if err := report(wf.Hook(), &task.Task{ID: id, DAGID: "pin", StepID: "a"}); err != nil {
					t.Fatalf("%s: %v, want nil so that the worker settles the task", id, err)
				}
				if rec := stepRec(t, wf, "pin", "a"); rec.Status != StatusRunning {
					t.Fatalf("task %s moved the step to %s", id, rec.Status)
				}
				if _, err := wf.Store.GetResult(ctx, "pin", "a"); !errors.Is(err, ErrStepNotFound) {
					t.Fatalf("task %s left a result (%v)", id, err)
				}
			}
			if err := report(wf.Hook(), &task.Task{ID: own, DAGID: "pin", StepID: "a"}); err != nil {
				t.Fatal(err)
			}
			if rec := stepRec(t, wf, "pin", "a"); string(rec.Status) != name {
				t.Errorf("own task left the step %s, want %s", rec.Status, name)
			}
			if ev := tap.waitForEvent(t, EventCompleted, "a", time.Second); string(ev.Status) != name {
				t.Errorf("completion event says %s, want %s", ev.Status, name)
			}
		})
	}
}

// A replica that still shows the deleted DAG's record must not make the hook
// drop the new DAG's completion.
func TestHook_LaggingReplicaShowsDeletedDAG(t *testing.T) {
	ctx := context.Background()
	store := &laggingReplicaStore{MemStore: NewMemStore()}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	submitDAG(t, wf, twoStepDAG(WithDAGID("pin")))
	old := store.capture(t, "pin")
	if err := DeleteDAG(ctx, wf, "pin"); err != nil {
		t.Fatal(err)
	}
	submitDAG(t, wf, twoStepDAG(WithDAGID("pin")))
	own := stepRec(t, wf, "pin", "a").TaskID

	store.replica = old
	if err := wf.Hook().OnStepDone(ctx, &task.Task{ID: own, DAGID: "pin", StepID: "a"}, []byte("1")); err != nil {
		t.Fatal(err)
	}
	if rec, _, err := store.GetStepLatest(ctx, "pin", "a"); err != nil || rec.Status != StatusDone {
		t.Errorf("step is %s (%v), want done", rec.Status, err)
	}
}

// A record without a TaskID (an older release wrote it, or the DAG's ID was
// generated) accepts its task whatever the ID.
func TestHook_RecordWithoutTaskIDAcceptsAnyTask(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	d := twoStepDAG()
	submitDAG(t, wf, d)
	if err := wf.Hook().OnStepDone(context.Background(),
		&task.Task{ID: "whatever", DAGID: d.ID(), StepID: "a"}, []byte("1")); err != nil {
		t.Fatal(err)
	}
	if rec := stepRec(t, wf, d.ID(), "a"); rec.Status != StatusDone {
		t.Errorf("step is %s, want done", rec.Status)
	}
}
