package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// Tests for #62: a DAG whose step adds a dynamic step was finalized done
// while the new step was still pending.
//
// NatsStore.ListSteps is not a snapshot: it lists the step keys, then reads
// each value with its own get. A step that adds a dynamic step and then ends
// can do both inside that gap: the key list has no new step, and the value
// read shows the parent done. Every step then looks terminal.
//
// keysThenValuesStore reproduces that gap deterministically over MemStore:
// once armed, the next ListSteps of the DAG takes the key set, runs inject,
// then reads each listed key again.

type keysThenValuesStore struct {
	StateStore
	mu     sync.Mutex
	dagID  string
	inject func()
}

// arm makes the next ListSteps of dagID run inject between its key list and
// its value reads.
func (s *keysThenValuesStore) arm(dagID string, inject func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dagID, s.inject = dagID, inject
}

func (s *keysThenValuesStore) ListSteps(ctx context.Context, dagID string) ([]StepRecord, error) {
	keys, err := s.StateStore.ListSteps(ctx, dagID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	inject := s.inject
	if dagID != s.dagID {
		inject = nil
	}
	if inject != nil {
		s.inject = nil
	}
	s.mu.Unlock()
	if inject == nil {
		return keys, nil
	}
	inject()
	out := make([]StepRecord, 0, len(keys))
	for _, k := range keys {
		rec, _, err := s.StateStore.GetStep(ctx, dagID, k.StepID)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// addChildAndFinish does what a handler of parent does when it adds a dynamic
// step and returns: the child is created (StepOpts), then the parent is
// written done with its result (the hook). Neither event is published, as if
// both were still on their way to the scheduler.
func addChildAndFinish(t *testing.T, store StateStore, dagID, parent, child string) func() {
	return func() {
		ctx := context.Background()
		rec := StepRecord{
			DAGID:    dagID,
			StepID:   child,
			FnName:   mustFnName(t),
			ArgsJSON: json.RawMessage(`[1]`),
			Deps:     []string{parent},
			Status:   StatusPending,
			AddedAt:  time.Now().UTC(),
		}
		if _, err := store.PutStep(ctx, dagID, child, rec, 0); err != nil {
			t.Errorf("create %s: %v", child, err)
			return
		}
		prec, rev, err := store.GetStep(ctx, dagID, parent)
		if err != nil {
			t.Errorf("get %s: %v", parent, err)
			return
		}
		prec.Status = StatusDone
		if _, err := store.CompleteStep(ctx, dagID, parent, prec, rev, []byte(`2`)); err != nil {
			t.Errorf("complete %s: %v", parent, err)
		}
	}
}

// setupRaceDAG submits d over a keysThenValuesStore and returns the scheduler
// to drive by hand (no scheduler goroutine runs). The roots are dispatched
// and running.
func setupRaceDAG(t *testing.T, d *DAG) (*keysThenValuesStore, *Scheduler, *captureEnq) {
	t.Helper()
	store := &keysThenValuesStore{StateStore: NewMemStore()}
	enq := &captureEnq{}
	wf := NewWorkflow(store, NewMemBus(), enq)
	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	return store, &Scheduler{wf: wf}, enq
}

func metaStatus(t *testing.T, store StateStore, dagID string) DAGStatus {
	t.Helper()
	m, _, err := store.GetMeta(context.Background(), dagID)
	if err != nil {
		t.Fatal(err)
	}
	return m.Status
}

// The path of the report: the scheduler handles an event of the DAG while
// its only running step adds a step and ends. onStepAdded saw every step
// terminal and finalizeDAG wrote done from that in-memory state.
func TestDynamicFinalize_StepAddedEvent_DoesNotFinalizeEarly(t *testing.T) {
	d := New()
	d.Step("a", noopA, 1)
	store, s, enq := setupRaceDAG(t, d)
	ctx := context.Background()
	id := d.ID()

	store.arm(id, addChildAndFinish(t, store.StateStore, id, "a", "b"))
	if err := s.handleEvent(ctx, Event{Kind: EventStepAdded, DAGID: id, StepID: "a"}); err != nil {
		t.Fatal(err)
	}
	if got := metaStatus(t, store, id); got != DAGStatusRunning {
		t.Fatalf("dag=%s while dynamic step b is pending, want running", got)
	}

	// The events the handler published arrive: b runs, then the DAG ends.
	if err := s.handleEvent(ctx, Event{Kind: EventStepAdded, DAGID: id, StepID: "b"}); err != nil {
		t.Fatal(err)
	}
	if len(enq.stepTasks("b")) != 1 {
		t.Fatalf("b dispatched %d times, want 1", len(enq.stepTasks("b")))
	}
	if err := s.wf.Hook().OnStepDone(ctx, &enq.stepTasks("b")[0], []byte(`3`)); err != nil {
		t.Fatal(err)
	}
	if err := s.handleEvent(ctx, Event{Kind: EventCompleted, DAGID: id, StepID: "b", Status: StatusDone}); err != nil {
		t.Fatal(err)
	}
	if got := metaStatus(t, store, id); got != DAGStatusDone {
		t.Fatalf("dag=%s after b ended, want done", got)
	}
}

// maybeFinalize re-reads the steps before it writes, but through the same
// ListSteps. The in-memory state can be all terminal while another scheduler
// runs a step that adds a child: the re-read itself must not miss it.
func TestDynamicFinalize_MaybeFinalize_ReReadMissesChild(t *testing.T) {
	d := New()
	d.Step("a", noopA, 1)
	store, s, _ := setupRaceDAG(t, d)
	ctx := context.Background()
	id := d.ID()

	state, err := s.loadState(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	stale := state.Steps["a"]
	stale.Status = StatusDone
	state.Steps["a"] = stale

	store.arm(id, addChildAndFinish(t, store.StateStore, id, "a", "b"))
	if err := s.maybeFinalize(ctx, state); err != nil {
		t.Fatal(err)
	}
	if got := metaStatus(t, store, id); got != DAGStatusRunning {
		t.Fatalf("dag=%s while dynamic step b is pending, want running", got)
	}
}

// A DAG with an exit handler: the outcome decision lists the steps the same
// way. Deciding while a dynamic step is pending makes it a straggler, which
// the scheduler cancels, and records the outcome as done.
func TestDynamicFinalize_DecideExit_DoesNotDecideEarly(t *testing.T) {
	d := New()
	d.Step("a", noopA, 1)
	d.StepOpts("exit", noopA, []StepOption{ExitHandler()}, 1)
	store, _, _ := setupRaceDAG(t, d)
	ctx := context.Background()
	id := d.ID()

	store.arm(id, addChildAndFinish(t, store.StateStore, id, "a", "b"))
	meta, decided, err := decideExit(ctx, store, id)
	if err != nil {
		t.Fatal(err)
	}
	if decided || meta.Status != DAGStatusRunning {
		t.Fatalf("decided=%v status=%s outcome=%s while dynamic step b is pending, want undecided running",
			decided, meta.Status, meta.Outcome)
	}
	if got := metaStatus(t, store, id); got != DAGStatusRunning {
		t.Fatalf("dag=%s while dynamic step b is pending, want running", got)
	}
}

// The sweep's paused case finalized a paused DAG from loadState. A step that
// was in flight when the DAG paused can add a step and end during that read.
func TestDynamicFinalize_SweepPaused_DoesNotFinalizeEarly(t *testing.T) {
	d := New()
	d.Step("a", noopA, 1)
	store, s, _ := setupRaceDAG(t, d)
	ctx := context.Background()
	id := d.ID()

	meta, rev, err := store.GetMeta(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	meta.Status = DAGStatusPaused
	meta.PausedAt = time.Now().UTC()
	if err := store.PutMeta(ctx, id, meta, rev); err != nil {
		t.Fatal(err)
	}

	store.arm(id, addChildAndFinish(t, store.StateStore, id, "a", "b"))
	if err := s.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := metaStatus(t, store, id); got != DAGStatusPaused {
		t.Fatalf("dag=%s while dynamic step b is pending, want paused", got)
	}
}

// settledSteps refuses a read whose key set grew while it ran, and accepts
// one that did not.
func TestSettledSteps(t *testing.T) {
	d := New()
	d.Step("a", noopA, 1)
	store, _, _ := setupRaceDAG(t, d)
	ctx := context.Background()
	id := d.ID()

	steps, ok, err := settledSteps(ctx, store, id)
	if err != nil || !ok || len(steps) != 1 {
		t.Fatalf("quiet read: steps=%d ok=%v err=%v, want 1 true nil", len(steps), ok, err)
	}

	store.arm(id, addChildAndFinish(t, store.StateStore, id, "a", "b"))
	steps, ok, err = settledSteps(ctx, store, id)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("read that missed a new step reported settled: %+v", steps)
	}

	errList := errors.New("injected: list failed")
	_, _, err = settledSteps(ctx, &failListStore{StateStore: store.StateStore, err: errList}, id)
	if !errors.Is(err, errList) {
		t.Fatalf("err=%v, want %v", err, errList)
	}
}

type failListStore struct {
	StateStore
	err error
}

func (s *failListStore) ListSteps(context.Context, string) ([]StepRecord, error) {
	return nil, s.err
}
