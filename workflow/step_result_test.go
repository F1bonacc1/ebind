package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// Tests for #52: OnStepDone wrote the step status `done` first and the result
// second. A crash or a failed result write between the two left a `done` step
// with no result: readers saw a done step whose GetResult failed (the
// scheduler's snapshotUpstream failed for the whole DAG), and only a second
// run of the handler could restore the result.
//
// The rule: a `done` step always has its result, and that result never
// changes.

// completionFailStore fails every write of a step's result, whichever store
// method carries it: PutResult (the separate write) or CompleteStep (the
// status and the result in one commit).
type completionFailStore struct {
	StateStore
}

var errInjectedWrite = errors.New("injected: result write failed")

func (s *completionFailStore) PutResult(context.Context, string, string, []byte) error {
	return errInjectedWrite
}

func (s *completionFailStore) CompleteStep(context.Context, string, string, StepRecord, uint64, []byte) (uint64, error) {
	return 0, errInjectedWrite
}

func submitOneStep(t *testing.T, store StateStore) (*Workflow, string) {
	t.Helper()
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	dag := New()
	dag.Step("a", noopA, 1)
	if err := dag.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	return wf, dag.ID()
}

// The issue's repro, with the assertions inverted: when the result cannot be
// written, the step must not be stored as done.
func TestStepResult_FailedResultWrite_StepNotDone(t *testing.T) {
	store := &completionFailStore{StateStore: NewMemStore()}
	wf, dagID := submitOneStep(t, store)
	ctx := context.Background()

	err := wf.Hook().OnStepDone(ctx, &task.Task{DAGID: dagID, StepID: "a"}, []byte(`2`))
	if err == nil {
		t.Fatal("OnStepDone returned nil although the result write failed")
	}
	rec, _, _ := store.GetStep(ctx, dagID, "a")
	if rec.Status == StatusDone {
		t.Fatalf("step is done but its result write failed (OnStepDone err=%v)", err)
	}
	if _, err := store.GetResult(ctx, dagID, "a"); err == nil {
		t.Fatal("result stored although the completion failed")
	}
}

// A duplicate delivery that also succeeds keeps the first result: dependents
// may already have read it.
func TestStepResult_DuplicateSuccess_KeepsFirstResult(t *testing.T) {
	wf, dagID := submitOneStep(t, NewMemStore())
	ctx := context.Background()
	tk := &task.Task{DAGID: dagID, StepID: "a"}

	if err := wf.Hook().OnStepDone(ctx, tk, []byte(`2`)); err != nil {
		t.Fatal(err)
	}
	if err := wf.Hook().OnStepDone(ctx, tk, []byte(`99`)); err != nil {
		t.Fatalf("duplicate OnStepDone: %v", err)
	}
	res, err := wf.Store.GetResult(ctx, dagID, "a")
	if err != nil {
		t.Fatal(err)
	}
	if string(res) != `2` {
		t.Fatalf("result=%s after a duplicate success, want the first result 2", res)
	}
}

// A step stored as done without a result (left by a worker that predates the
// fix and crashed between its two writes) is repaired by the next delivery,
// and the DAG finishes.
func TestStepResult_Replay_RepairsMissingResult(t *testing.T) {
	wf, dag, enq := setupDAG(t)
	dag.Step("a", noopA, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)
	if err := dag.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	waitEnqueued(t, enq, 1, time.Second)

	rec, rev, _ := wf.Store.GetStep(ctx, dag.ID(), "a")
	rec.Status = StatusDone
	if _, err := wf.Store.PutStep(ctx, dag.ID(), "a", rec, rev); err != nil {
		t.Fatal(err)
	}

	if err := wf.Hook().OnStepDone(ctx, &task.Task{DAGID: dag.ID(), StepID: "a"}, []byte(`2`)); err != nil {
		t.Fatalf("redelivered OnStepDone: %v", err)
	}
	if res, err := wf.Store.GetResult(ctx, dag.ID(), "a"); err != nil || string(res) != `2` {
		t.Fatalf("result=%q err=%v, want 2", res, err)
	}
	if got := waitMetaStatus(t, wf, dag.ID(), DAGStatusDone, 2*time.Second); got != DAGStatusDone {
		t.Fatalf("dag=%s, want done", got)
	}
}

// staleOnceStore makes the first completion commit lose its CAS, as if
// another writer (Cancel, a sweep repair) changed the record between the
// hook's read and its write.
type staleOnceStore struct {
	StateStore
	mu    sync.Mutex
	calls int
}

func (s *staleOnceStore) CompleteStep(ctx context.Context, dagID, stepID string, rec StepRecord, rev uint64, result []byte) (uint64, error) {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if first {
		return 0, ErrStaleRevision
	}
	return s.StateStore.(interface {
		CompleteStep(context.Context, string, string, StepRecord, uint64, []byte) (uint64, error)
	}).CompleteStep(ctx, dagID, stepID, rec, rev, result)
}

// A lost CAS writes nothing; the hook re-reads and commits status and result
// together on the retry.
func TestStepResult_StaleCommit_RetriesAndCommitsBoth(t *testing.T) {
	store := &staleOnceStore{StateStore: NewMemStore()}
	wf, dagID := submitOneStep(t, store)
	ctx := context.Background()

	if err := wf.Hook().OnStepDone(ctx, &task.Task{DAGID: dagID, StepID: "a"}, []byte(`2`)); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := store.GetStep(ctx, dagID, "a")
	res, err := store.GetResult(ctx, dagID, "a")
	if rec.Status != StatusDone || err != nil || string(res) != `2` {
		t.Fatalf("step=%s result=%q err=%v, want done with result 2", rec.Status, res, err)
	}
}
