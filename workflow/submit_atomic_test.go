package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// createFaultStore wraps a MemStore's CreateDAG:
//   - failNext > 0: fail that many calls with errCreate, writing nothing;
//   - uncertainNext > 0: commit, then report ErrSubmitUncertain (lost reply);
//   - afterCommit: run after a successful commit (e.g. cancel the caller's ctx).
type createFaultStore struct {
	*MemStore
	mu            sync.Mutex
	failNext      int
	uncertainNext int
	afterCommit   func()
	calls         int
}

var errCreate = errors.New("injected create failure")

func (s *createFaultStore) CreateDAG(ctx context.Context, c DAGCreate) (map[string]uint64, error) {
	s.mu.Lock()
	s.calls++
	fail := s.failNext > 0
	if fail {
		s.failNext--
	}
	uncertain := !fail && s.uncertainNext > 0
	if uncertain {
		s.uncertainNext--
	}
	after := s.afterCommit
	s.mu.Unlock()
	if fail {
		return nil, errCreate
	}
	revs, err := s.MemStore.CreateDAG(ctx, c)
	if err != nil {
		return nil, err
	}
	if after != nil {
		after()
	}
	if uncertain {
		return nil, ErrSubmitUncertain
	}
	return revs, nil
}

// ctxEnq fails like a real enqueuer once ctx is done, and fails the first
// failFirst calls outright.
type ctxEnq struct {
	captureEnq
	mu        sync.Mutex
	failFirst int
}

func (e *ctxEnq) Enqueue(ctx context.Context, t task.Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.failFirst > 0 {
		e.failFirst--
		e.mu.Unlock()
		return errors.New("injected enqueue failure")
	}
	e.mu.Unlock()
	return e.captureEnq.Enqueue(ctx, t)
}

func twoStepDAG(opts ...DAGOption) *DAG {
	d := New(opts...)
	a := d.Step("a", noopA, 1)
	_ = d.Step("b", noopA, a.Ref())
	return d
}

// A failed create leaves nothing behind, and the same *DAG can be submitted
// again.
func TestSubmit_CreateFails_NothingVisible_Resubmittable(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore(), failNext: 1}
	enq := &captureEnq{}
	wf := NewWorkflow(store, NewMemBus(), enq)
	d := twoStepDAG()
	ctx := context.Background()

	if err := d.Submit(ctx, wf); !errors.Is(err, errCreate) {
		t.Fatalf("Submit = %v, want the injected failure", err)
	}
	assertAbsent(t, store, d.ID(), "a", "b")
	if enq.count() != 0 {
		t.Fatalf("enqueued %d tasks for a failed Submit", enq.count())
	}
	if dags, _ := store.ListDAGs(ctx); len(dags) != 0 {
		t.Fatalf("ListDAGs = %+v after a failed Submit", dags)
	}

	if err := d.Submit(ctx, wf); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if enq.count() != 1 || enq.nthStepID(0) != "a" {
		t.Fatalf("enqueued %d (first %q), want root a", enq.count(), enq.nthStepID(0))
	}
	if err := d.Submit(ctx, wf); err == nil {
		t.Fatal("third Submit of a committed DAG succeeded")
	}
}

// A lost commit reply: Submit reports ErrSubmitUncertain; a retry on the same
// *DAG recognizes its own commit, returns nil and gets the roots dispatched
// (by the scheduler); a different *DAG with the same pinned ID is refused.
func TestSubmit_Uncertain_RetryConverges(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore(), uncertainNext: 1}
	enq := &captureEnq{}
	wf := NewWorkflow(store, NewMemBus(), enq)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)

	d := twoStepDAG(WithDAGID("pinned"))
	if err := d.Submit(ctx, wf); !errors.Is(err, ErrSubmitUncertain) {
		t.Fatalf("Submit = %v, want ErrSubmitUncertain", err)
	}
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatalf("retry after uncertain commit: %v", err)
	}
	waitEnqueued(t, enq, 1, 2*time.Second)
	if got := enq.nthStepID(0); got != "a" {
		t.Fatalf("first enqueued = %q, want a", got)
	}
	steps, _ := store.ListSteps(ctx, "pinned")
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want 2 (one DAG)", len(steps))
	}

	other := twoStepDAG(WithDAGID("pinned"))
	if err := other.Submit(ctx, wf); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("other *DAG with the same ID: %v, want ErrStaleRevision", err)
	}
}

// The caller's ctx is canceled right after the commit: Submit still returns
// nil and still dispatches the root, on its detached context.
func TestSubmit_CtxCanceledAfterCommit_RootsStillDispatched(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &createFaultStore{MemStore: NewMemStore(), afterCommit: cancel}
	enq := &ctxEnq{}
	wf := NewWorkflow(store, NewMemBus(), enq)
	d := twoStepDAG()

	if err := d.Submit(ctx, wf); err != nil {
		t.Fatalf("Submit = %v, want nil once committed", err)
	}
	if enq.count() != 1 || enq.nthStepID(0) != "a" {
		t.Fatalf("enqueued %d, want root a", enq.count())
	}
	rec, _, _ := store.GetStep(context.Background(), d.ID(), "a")
	if rec.Status != StatusRunning {
		t.Fatalf("root status = %s, want running", rec.Status)
	}
}

// A ctx canceled before Submit commits writes nothing.
func TestSubmit_CtxCanceledBeforeCommit_NothingVisible(t *testing.T) {
	store := NewMemStore()
	wf := NewWorkflow(&ctxCheckStore{MemStore: store}, NewMemBus(), &captureEnq{})
	d := twoStepDAG()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Submit(ctx, wf); !errors.Is(err, context.Canceled) {
		t.Fatalf("Submit = %v, want context.Canceled", err)
	}
	assertAbsent(t, store, d.ID(), "a", "b")
	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
}

// ctxCheckStore refuses CreateDAG on a done ctx, as NatsStore does before it
// sends the commit.
type ctxCheckStore struct{ *MemStore }

func (s *ctxCheckStore) CreateDAG(ctx context.Context, c DAGCreate) (map[string]uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.MemStore.CreateDAG(ctx, c)
}

// A root whose enqueue fails is put back to pending (never left running
// with no task) and the scheduler dispatches it; Submit returns nil.
func TestSubmit_RootEnqueueFails_RevertedAndRedispatched(t *testing.T) {
	enq := &ctxEnq{failFirst: 1}
	store := NewMemStore()
	wf := NewWorkflow(store, NewMemBus(), enq)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScheduler(t, wf, ctx)

	d := twoStepDAG()
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatalf("Submit = %v, want nil once committed", err)
	}
	waitEnqueued(t, &enq.captureEnq, 1, 2*time.Second)
	if got := enq.nthStepID(0); got != "a" {
		t.Fatalf("enqueued %q, want a", got)
	}
	rec, _, _ := store.GetStep(ctx, d.ID(), "a")
	if rec.Status != StatusRunning {
		t.Fatalf("root status = %s, want running after redispatch", rec.Status)
	}
}

// A DAG over Workflow.MaxSubmitBatch fails before anything is written.
func TestSubmit_TooLarge_RejectedBeforeWrite(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore()}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	wf.MaxSubmitBatch = 3
	d := New()
	_ = d.Step("a", noopA, 1)
	_ = d.Step("b", noopA, 1)
	_ = d.Step("c", noopA, 1) // 3 steps + meta = 4 records
	hookRan := false
	wf.UseSubmitHook(func(context.Context, DAGMeta) ([]SubmitOption, error) {
		hookRan = true
		return nil, nil
	})
	if err := d.Submit(context.Background(), wf); !errors.Is(err, ErrDAGTooLarge) {
		t.Fatalf("Submit = %v, want ErrDAGTooLarge", err)
	}
	if store.calls != 0 || hookRan {
		t.Fatalf("CreateDAG calls = %d, hook ran = %v; want neither", store.calls, hookRan)
	}

	ok := New()
	_ = ok.Step("a", noopA, 1)
	_ = ok.Step("b", noopA, 1) // 2 steps + meta = 3 records
	if err := ok.Submit(context.Background(), wf); err != nil {
		t.Fatalf("Submit at the limit: %v", err)
	}
}

// StartPaused commits a paused meta and held steps together, and enqueues
// nothing.
func TestSubmit_StartPaused_OneCommit(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore()}
	enq := &captureEnq{}
	wf := NewWorkflow(store, NewMemBus(), enq)
	d := twoStepDAG()
	if err := d.Submit(context.Background(), wf, StartPaused()); err != nil {
		t.Fatal(err)
	}
	if store.calls != 1 || enq.count() != 0 {
		t.Fatalf("creates = %d, enqueued = %d; want 1 and 0", store.calls, enq.count())
	}
	meta, _, _ := store.GetMeta(context.Background(), d.ID())
	if meta.Status != DAGStatusPaused {
		t.Fatalf("status = %s", meta.Status)
	}
	steps, _ := store.ListSteps(context.Background(), d.ID())
	for _, s := range steps {
		if !s.Held {
			t.Errorf("step %s not held", s.StepID)
		}
	}
}
