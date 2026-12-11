package workflow

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// runSnapshotContract checks Snapshot through any StateStore: the store's
// own SnapshotDAG when it has one, else the WatchDAG fallback.
func runSnapshotContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	t.Run("Snapshot_ReturnsMetaStepsSignals", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CreateDAG(ctx, createFixture("d", "c", "a", "b")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"zeta", "alpha"} {
			if err := s.PutSignal(ctx, "d", SignalRecord{Name: name, Payload: []byte(`1`), DeliveredAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		}
		// Another DAG's records never show up.
		if _, err := s.CreateDAG(ctx, createFixture("d2", "x")); err != nil {
			t.Fatal(err)
		}
		snap, err := snapshotStore(ctx, s, "d")
		if err != nil {
			t.Fatal(err)
		}
		if snap.Meta.ID != "d" || snap.Meta.Status != DAGStatusRunning {
			t.Errorf("meta = %+v", snap.Meta)
		}
		if got := stepIDs(snap.Steps); got != "a,b,c" {
			t.Errorf("steps = %s, want a,b,c (sorted by ID)", got)
		}
		var names []string
		for _, sig := range snap.Signals {
			names = append(names, sig.Name)
		}
		if got := strings.Join(names, ","); got != "alpha,zeta" {
			t.Errorf("signals = %s, want alpha,zeta (sorted by name)", got)
		}
	})

	t.Run("Snapshot_MissingDAG_NotFound", func(t *testing.T) {
		s := newStore(t)
		if _, err := snapshotStore(context.Background(), s, "nope"); !errors.Is(err, ErrDAGNotFound) {
			t.Fatalf("got %v, want ErrDAGNotFound", err)
		}
	})

	t.Run("Snapshot_DeletedMeta_NotFound", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMeta(ctx, "d"); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshotStore(ctx, s, "d"); !errors.Is(err, ErrDAGNotFound) {
			t.Fatalf("got %v, want ErrDAGNotFound", err)
		}
	})

	t.Run("Snapshot_DeletedStepOmitted", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CreateDAG(ctx, createFixture("d", "a", "b")); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteStep(ctx, "d", "a"); err != nil {
			t.Fatal(err)
		}
		snap, err := snapshotStore(ctx, s, "d")
		if err != nil {
			t.Fatal(err)
		}
		if got := stepIDs(snap.Steps); got != "b" {
			t.Errorf("steps = %s, want b", got)
		}
	})

	// A pinned DAG ID resubmitted after DeleteDAG: the old steps are
	// tombstones and must not come back.
	t.Run("Snapshot_PinnedResubmitAfterDelete", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CreateDAG(ctx, createFixture("d", "a", "b")); err != nil {
			t.Fatal(err)
		}
		if err := DeleteDAG(ctx, &Workflow{Store: s}, "d"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateDAG(ctx, createFixture("d", "x")); err != nil {
			t.Fatal(err)
		}
		snap, err := snapshotStore(ctx, s, "d")
		if err != nil {
			t.Fatal(err)
		}
		if got := stepIDs(snap.Steps); got != "x" {
			t.Errorf("steps = %s, want x", got)
		}
	})

	t.Run("Snapshot_SeesLatestStepWrite", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		revs, err := s.CreateDAG(ctx, createFixture("d", "a"))
		if err != nil {
			t.Fatal(err)
		}
		rec := StepRecord{DAGID: "d", StepID: "a", FnName: "f", Status: StatusDone}
		if _, err := s.CompleteStep(ctx, "d", "a", rec, revs["a"], []byte(`7`)); err != nil {
			t.Fatal(err)
		}
		snap, err := snapshotStore(ctx, s, "d")
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Steps) != 1 || snap.Steps[0].Status != StatusDone {
			t.Errorf("steps = %+v, want a done", snap.Steps)
		}
	})
}

func stepIDs(steps []StepRecord) string {
	ids := make([]string, len(steps))
	for i, s := range steps {
		ids[i] = s.StepID
	}
	return strings.Join(ids, ",")
}

// watchOnlyStore hides every optional interface of the store it wraps, so
// Snapshot takes the generic WatchDAG path.
type watchOnlyStore struct{ StateStore }

func TestMemStore_SnapshotContract(t *testing.T) {
	runSnapshotContract(t, func(t *testing.T) StateStore { return NewMemStore() })
}

func TestWatchFallback_SnapshotContract(t *testing.T) {
	runSnapshotContract(t, func(t *testing.T) StateStore { return watchOnlyStore{NewMemStore()} })
}

func TestNatsStore_SnapshotContract(t *testing.T) {
	runSnapshotContract(t, func(t *testing.T) StateStore { return newTestNatsStore(t) })
}

// The NatsStore fallback for a multi-get the server refuses (413) or cuts
// short: a watch-based read with strict decoding.
func TestNatsStore_SnapshotFallbackContract(t *testing.T) {
	runSnapshotContract(t, func(t *testing.T) StateStore {
		s := newTestNatsStore(t)
		s.multiLastHook = func(context.Context, []string) (multiLastResult, error) {
			return multiLastResult{tooMany: true}, nil
		}
		return s
	})
}

func TestNatsStore_Snapshot_UndecodableRecord_NamesKey(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		for _, bad := range []string{"step", "meta", "signal"} {
			t.Run(fmt.Sprintf("%s/fallback=%v", bad, fallback), func(t *testing.T) {
				s := newTestNatsStore(t)
				if fallback {
					s.multiLastHook = func(context.Context, []string) (multiLastResult, error) {
						return multiLastResult{tooMany: true}, nil
					}
				}
				ctx := context.Background()
				if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
					t.Fatal(err)
				}
				var key string
				switch bad {
				case "step":
					key = stepKey("d", "bad")
				case "meta":
					key = metaKey("d")
				case "signal":
					key = signalKey("d", "sig")
				}
				if _, err := s.kv.Put(ctx, key, []byte("{not json")); err != nil {
					t.Fatal(err)
				}
				_, err := snapshotStore(ctx, s, "d")
				if err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("got %v, want an error naming %q", err, key)
				}
			})
		}
	}
}

// More than the 1024 subjects one multi-get may return: the server refuses
// with 413 and the snapshot falls back, still complete.
func TestNatsStore_Snapshot_MoreThan1024Subjects(t *testing.T) {
	s := newTestNatsStore(t)
	var sawTooMany atomic.Bool
	s.multiLastHook = func(ctx context.Context, filters []string) (multiLastResult, error) {
		r, err := s.directMultiLast(ctx, filters)
		if r.tooMany {
			sawTooMany.Store(true)
		}
		return r, err
	}
	ctx := context.Background()
	ids := make([]string, 999)
	for i := range ids {
		ids[i] = fmt.Sprintf("s%04d", i)
	}
	if _, err := s.CreateDAG(ctx, createFixture("big", ids...)); err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if err := s.PutSignal(ctx, "big", SignalRecord{Name: fmt.Sprintf("sig%d", i), DeliveredAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := snapshotStore(ctx, s, "big")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Steps) != 999 || len(snap.Signals) != 30 {
		t.Fatalf("got %d steps, %d signals; want 999, 30", len(snap.Steps), len(snap.Signals))
	}
	if !sawTooMany.Load() {
		t.Error("the multi-get did not report 413; the fallback was not exercised")
	}
}

// A lagging replica answers the direct get without the meta the leader has:
// Snapshot retries until a read has it, never reports ErrDAGNotFound.
func TestNatsStore_Snapshot_LaggingReplicaRetries(t *testing.T) {
	s := newTestNatsStore(t)
	var calls atomic.Int32
	s.multiLastHook = func(ctx context.Context, filters []string) (multiLastResult, error) {
		if calls.Add(1) <= 2 {
			return multiLastResult{}, nil // "404 No Results" from a replica that is behind
		}
		return s.directMultiLast(ctx, filters)
	}
	ctx := context.Background()
	if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotStore(ctx, s, "d")
	if err != nil {
		t.Fatalf("got %v, want the snapshot after the replica catches up", err)
	}
	if snap.Meta.ID != "d" || len(snap.Steps) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if calls.Load() != 3 {
		t.Errorf("multi-get calls = %d, want 3", calls.Load())
	}
}

// A replica that never catches up within the bound: an error, but never
// ErrDAGNotFound for a DAG the leader has.
func TestNatsStore_Snapshot_LaggingReplicaGivesUp(t *testing.T) {
	s := newTestNatsStore(t)
	s.multiLastHook = func(context.Context, []string) (multiLastResult, error) {
		return multiLastResult{}, nil
	}
	ctx := context.Background()
	if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err := snapshotStore(ctx, s, "d")
	if err == nil || errors.Is(err, ErrDAGNotFound) {
		t.Fatalf("got %v, want a catch-up error that is not ErrDAGNotFound", err)
	}
}

// A DAG the leader does not have either: one read, one leader check, no
// retries.
func TestNatsStore_Snapshot_MissingOnLeader_NoRetry(t *testing.T) {
	s := newTestNatsStore(t)
	var calls atomic.Int32
	s.multiLastHook = func(ctx context.Context, filters []string) (multiLastResult, error) {
		calls.Add(1)
		return s.directMultiLast(ctx, filters)
	}
	if _, err := snapshotStore(context.Background(), s, "nope"); !errors.Is(err, ErrDAGNotFound) {
		t.Fatalf("got %v, want ErrDAGNotFound", err)
	}
	if calls.Load() != 1 {
		t.Errorf("multi-get calls = %d, want 1", calls.Load())
	}
}

// The acceptance property of #44, at the store level under concurrent step
// writes: steps end, then the meta is finalized (the order the scheduler
// writes them in). No snapshot may show a final meta with a step that is
// not terminal, or a step missing.
func TestNatsStore_Snapshot_ConsistentUnderConcurrentWrites(t *testing.T) {
	s := newTestNatsStore(t)
	runSnapshotConsistency(t, s, 15, 20)
}

func TestMemStore_Snapshot_ConsistentUnderConcurrentWrites(t *testing.T) {
	runSnapshotConsistency(t, NewMemStore(), 15, 20)
}

func runSnapshotConsistency(t *testing.T, s StateStore, rounds, steps int) {
	t.Helper()
	ctx := context.Background()
	for r := range rounds {
		dagID := fmt.Sprintf("dag%d", r)
		ids := make([]string, steps)
		for i := range ids {
			ids[i] = fmt.Sprintf("s%02d", i)
		}
		revs, err := s.CreateDAG(ctx, createFixture(dagID, ids...))
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		var snaps, finals atomic.Int32
		var readErr atomic.Value
		go func() {
			defer close(done)
			for {
				snap, err := snapshotStore(ctx, s, dagID)
				if err != nil {
					readErr.Store(err)
					return
				}
				snaps.Add(1)
				if len(snap.Steps) != steps {
					readErr.Store(fmt.Errorf("snapshot has %d steps, want %d", len(snap.Steps), steps))
					return
				}
				if metaTerminal(snap.Meta.Status) {
					for _, st := range snap.Steps {
						if !st.IsTerminal() {
							readErr.Store(fmt.Errorf("meta %s with step %s %s", snap.Meta.Status, st.StepID, st.Status))
							return
						}
					}
					finals.Add(1)
					return
				}
			}
		}()

		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
				rec := StepRecord{DAGID: dagID, StepID: id, FnName: "f", Status: StatusRunning}
				rev, err := s.PutStep(ctx, dagID, id, rec, revs[id])
				if err != nil {
					t.Error(err)
					return
				}
				rec.Status = StatusDone
				if _, err := s.CompleteStep(ctx, dagID, id, rec, rev, []byte(`1`)); err != nil {
					t.Error(err)
				}
			}(id)
		}
		wg.Wait()
		_, metaRev, err := s.GetMetaLatest(ctx, dagID)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PutMeta(ctx, dagID, DAGMeta{ID: dagID, Status: DAGStatusDone}, metaRev); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("reader never saw the final meta")
		}
		if err, _ := readErr.Load().(error); err != nil {
			t.Fatalf("round %d after %d snapshots: %v", r, snaps.Load(), err)
		}
		if finals.Load() != 1 {
			t.Fatalf("round %d: reader ended without a final snapshot", r)
		}
	}
}

// DAGInfo and Debug read through Snapshot: an undecodable step record is an
// error, not a step that silently does not exist.
func TestNatsStore_DAGInfoAndDebug_UndecodableStepIsError(t *testing.T) {
	s := newTestNatsStore(t)
	wf := &Workflow{Store: s}
	ctx := context.Background()
	if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.kv.Put(ctx, stepKey("d", "bad"), []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DAGInfo(ctx, wf, "d"); err == nil {
		t.Error("DAGInfo: got nil error, want a decode error")
	}
	if _, err := Debug(ctx, wf, "d"); err == nil {
		t.Error("Debug: got nil error, want a decode error")
	}
}

// "No responders" (no server serves direct gets on the stream yet, as right
// after a cluster starts) is retried, not returned.
func TestNatsStore_Snapshot_RetriesNoResponders(t *testing.T) {
	s := newTestNatsStore(t)
	var calls atomic.Int32
	s.multiLastHook = func(ctx context.Context, filters []string) (multiLastResult, error) {
		if calls.Add(1) <= 3 {
			return multiLastResult{}, nats.ErrNoResponders
		}
		return s.directMultiLast(ctx, filters)
	}
	ctx := context.Background()
	if _, err := s.CreateDAG(ctx, createFixture("d", "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotStore(ctx, s, "d"); err != nil {
		t.Fatalf("got %v, want the snapshot after the retries", err)
	}
	if calls.Load() != 4 {
		t.Errorf("multi-get calls = %d, want 4", calls.Load())
	}
}
