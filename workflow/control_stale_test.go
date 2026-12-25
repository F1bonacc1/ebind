package workflow

import (
	"context"
	"errors"
	"testing"
)

// laggingReplicaStore models NatsStore on a replicated bucket: writes and the
// *Latest reads go to the stream leader (MemStore), while GetMeta, GetStep and
// the values of ListSteps are direct gets answered by a replica that stopped
// applying writes at capture. As in NatsStore, ListSteps takes its keys from
// the leader and re-reads a key the replica misses there.
type laggingReplicaStore struct {
	*MemStore
	replica *replicaState // nil: the replica is current
}

type replicaState struct {
	metas map[string]staleMeta
	steps map[string]staleStep
}

type staleMeta struct {
	rec DAGMeta
	rev uint64
}

type staleStep struct {
	rec StepRecord
	rev uint64
}

// capture records what a replica holds now. A DAG that does not exist yet
// gives an empty replica.
func (s *laggingReplicaStore) capture(t *testing.T, dagID string) *replicaState {
	t.Helper()
	ctx := context.Background()
	r := &replicaState{metas: map[string]staleMeta{}, steps: map[string]staleStep{}}
	meta, rev, err := s.MemStore.GetMeta(ctx, dagID)
	if errors.Is(err, ErrDAGNotFound) {
		return r
	}
	if err != nil {
		t.Fatal(err)
	}
	r.metas[dagID] = staleMeta{meta, rev}
	steps, err := s.MemStore.ListSteps(ctx, dagID)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range steps {
		rec, rev, err := s.MemStore.GetStep(ctx, dagID, st.StepID)
		if err != nil {
			t.Fatal(err)
		}
		r.steps[stepKey(dagID, st.StepID)] = staleStep{rec, rev}
	}
	return r
}

func (s *laggingReplicaStore) GetMeta(ctx context.Context, dagID string) (DAGMeta, uint64, error) {
	if s.replica == nil {
		return s.MemStore.GetMeta(ctx, dagID)
	}
	m, ok := s.replica.metas[dagID]
	if !ok {
		return DAGMeta{}, 0, ErrDAGNotFound
	}
	return m.rec, m.rev, nil
}

func (s *laggingReplicaStore) GetMetaLatest(ctx context.Context, dagID string) (DAGMeta, uint64, error) {
	return s.MemStore.GetMeta(ctx, dagID)
}

func (s *laggingReplicaStore) GetStep(ctx context.Context, dagID, stepID string) (StepRecord, uint64, error) {
	if s.replica == nil {
		return s.MemStore.GetStep(ctx, dagID, stepID)
	}
	st, ok := s.replica.steps[stepKey(dagID, stepID)]
	if !ok {
		return StepRecord{}, 0, ErrStepNotFound
	}
	return st.rec, st.rev, nil
}

func (s *laggingReplicaStore) GetStepLatest(ctx context.Context, dagID, stepID string) (StepRecord, uint64, error) {
	return s.MemStore.GetStep(ctx, dagID, stepID)
}

func (s *laggingReplicaStore) ListSteps(ctx context.Context, dagID string) ([]StepRecord, error) {
	live, err := s.MemStore.ListSteps(ctx, dagID)
	if err != nil || s.replica == nil {
		return live, err
	}
	for i, rec := range live {
		if old, ok := s.replica.steps[stepKey(dagID, rec.StepID)]; ok {
			live[i] = old.rec
		}
	}
	return live, nil
}

const staleDAG = "d"

// newStaleDAG submits root -> dep. Both wait on a signal, so nothing starts.
func newStaleDAG(t *testing.T, opts ...SubmitOption) (*laggingReplicaStore, *Workflow) {
	t.Helper()
	store := &laggingReplicaStore{MemStore: NewMemStore()}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	dag := New(WithDAGID(staleDAG))
	root := dag.StepOpts("root", noopA, []StepOption{WaitForSignal("go")}, 1)
	_ = dag.Step("dep", noopA, root.Ref())
	if err := dag.Submit(context.Background(), wf, opts...); err != nil {
		t.Fatal(err)
	}
	return store, wf
}

// wantStored checks the leader's records: the DAG's status, and every step's
// status and hold.
func wantStored(t *testing.T, s *laggingReplicaStore, dagStatus DAGStatus, stepStatus StepStatus, held bool) {
	t.Helper()
	ctx := context.Background()
	meta, _, err := s.MemStore.GetMeta(ctx, staleDAG)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != dagStatus {
		t.Errorf("stored DAG status = %s, want %s", meta.Status, dagStatus)
	}
	steps, err := s.MemStore.ListSteps(ctx, staleDAG)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range steps {
		if rec.Status != stepStatus || rec.Held != held {
			t.Errorf("stored step %s = %s held=%v, want %s held=%v", rec.StepID, rec.Status, rec.Held, stepStatus, held)
		}
	}
}

// Resume right after Pause must resume, whatever a lagging replica still
// shows. With a stale running meta it took the "already running" path and
// returned nil with the DAG still paused; with stale step records it skipped
// the held steps.
func TestResume_StaleReplicaAfterPause(t *testing.T) {
	for _, tc := range []struct {
		name        string
		meta, steps bool // which records the replica has not caught up on
	}{
		{"meta and steps", true, true},
		{"meta only", true, false},
		{"steps only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, wf := newStaleDAG(t)
			before := store.capture(t, staleDAG)
			if err := Pause(ctx, wf, staleDAG); err != nil {
				t.Fatal(err)
			}
			wantStored(t, store, DAGStatusPaused, StatusPending, true)

			lag := store.capture(t, staleDAG)
			if tc.meta {
				lag.metas = before.metas
			}
			if tc.steps {
				lag.steps = before.steps
			}
			store.replica = lag
			if err := Resume(ctx, wf, staleDAG); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			wantStored(t, store, DAGStatusRunning, StatusPending, false)
		})
	}
}

// Pause right after Resume must hold every pending step, though a lagging
// replica still shows the DAG paused and its steps held.
func TestPause_StaleReplicaAfterResume(t *testing.T) {
	for _, tc := range []struct {
		name        string
		meta, steps bool
	}{
		{"meta and steps", true, true},
		{"meta only", true, false},
		{"steps only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, wf := newStaleDAG(t)
			if err := Pause(ctx, wf, staleDAG); err != nil {
				t.Fatal(err)
			}
			before := store.capture(t, staleDAG)
			if err := Resume(ctx, wf, staleDAG); err != nil {
				t.Fatal(err)
			}
			wantStored(t, store, DAGStatusRunning, StatusPending, false)

			lag := store.capture(t, staleDAG)
			if tc.meta {
				lag.metas = before.metas
			}
			if tc.steps {
				lag.steps = before.steps
			}
			store.replica = lag
			if err := Pause(ctx, wf, staleDAG); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			wantStored(t, store, DAGStatusPaused, StatusPending, true)
		})
	}
}

// Right after Submit a lagging replica has no record of the DAG at all. A
// control call must act on it, not report ErrDAGNotFound or ErrStepNotFound.
func TestControlOps_StaleReplicaAfterSubmit(t *testing.T) {
	ctx := context.Background()
	submitted := func(t *testing.T, opts ...SubmitOption) (*laggingReplicaStore, *Workflow) {
		store, wf := newStaleDAG(t, opts...)
		store.replica = store.capture(t, "not submitted yet")
		return store, wf
	}
	t.Run("Cancel", func(t *testing.T) {
		store, wf := submitted(t)
		if err := Cancel(ctx, wf, staleDAG); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		wantStored(t, store, DAGStatusCanceled, StatusCanceled, false)
	})
	t.Run("Pause", func(t *testing.T) {
		store, wf := submitted(t)
		if err := Pause(ctx, wf, staleDAG); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		wantStored(t, store, DAGStatusPaused, StatusPending, true)
	})
	t.Run("Resume of StartPaused", func(t *testing.T) {
		store, wf := submitted(t, StartPaused())
		if err := Resume(ctx, wf, staleDAG); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		wantStored(t, store, DAGStatusRunning, StatusPending, false)
	})
	t.Run("Signal", func(t *testing.T) {
		store, wf := submitted(t)
		delivered, err := Signal(ctx, wf, staleDAG, "go", "x")
		if err != nil || !delivered {
			t.Fatalf("Signal = %v, %v; want true, nil", delivered, err)
		}
		if _, err := store.GetSignal(ctx, staleDAG, "go"); err != nil {
			t.Fatalf("stored signal: %v", err)
		}
	})
}

// Cancel must reach a step whose record changed since the replica's copy.
func TestCancel_StaleReplicaAfterPause(t *testing.T) {
	ctx := context.Background()
	store, wf := newStaleDAG(t)
	before := store.capture(t, staleDAG)
	if err := Pause(ctx, wf, staleDAG); err != nil {
		t.Fatal(err)
	}
	store.replica = before
	if err := Cancel(ctx, wf, staleDAG); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	wantStored(t, store, DAGStatusCanceled, StatusCanceled, true)
}

// A signal to a DAG that has just ended writes nothing, though a lagging
// replica still shows it running.
func TestSignal_StaleReplicaAfterCancel(t *testing.T) {
	ctx := context.Background()
	store, wf := newStaleDAG(t)
	before := store.capture(t, staleDAG)
	if err := Cancel(ctx, wf, staleDAG); err != nil {
		t.Fatal(err)
	}
	store.replica = before
	delivered, err := Signal(ctx, wf, staleDAG, "go", nil)
	if err != nil || delivered {
		t.Fatalf("Signal = %v, %v; want false, nil", delivered, err)
	}
	if _, err := store.GetSignal(ctx, staleDAG, "go"); !errors.Is(err, ErrSignalNotFound) {
		t.Fatalf("GetSignal after a signal to a canceled DAG: %v, want ErrSignalNotFound", err)
	}
}

// Leader reads must not hide a DAG that really does not exist.
func TestControlOps_UnknownDAG(t *testing.T) {
	ctx := context.Background()
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	_, sigErr := Signal(ctx, wf, "nope", "go", nil)
	for name, err := range map[string]error{
		"Pause":  Pause(ctx, wf, "nope"),
		"Resume": Resume(ctx, wf, "nope"),
		"Cancel": Cancel(ctx, wf, "nope"),
		"Signal": sigErr,
	} {
		if !errors.Is(err, ErrDAGNotFound) {
			t.Errorf("%s of an unknown DAG: %v, want ErrDAGNotFound", name, err)
		}
	}
}
