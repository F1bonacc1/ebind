package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func newExclusiveWF(t *testing.T) (*Workflow, *MemStore, *captureEnq) {
	t.Helper()
	store := NewMemStore()
	enq := &captureEnq{}
	return NewWorkflow(store, NewMemBus(), enq), store, enq
}

// setDAGStatus moves a DAG's meta to status, as finalization, Cancel or
// Pause would.
func setDAGStatus(t *testing.T, s StateStore, dagID string, status DAGStatus) {
	t.Helper()
	ctx := context.Background()
	meta, rev, err := s.GetMetaLatest(ctx, dagID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Status = status
	if err := s.PutMeta(ctx, dagID, meta, rev); err != nil {
		t.Fatal(err)
	}
}

// assertHeld fails unless err is ErrExclusiveKeyHeld naming key and holder.
func assertHeld(t *testing.T, err error, key, holder string) {
	t.Helper()
	if !errors.Is(err, ErrExclusiveKeyHeld) {
		t.Fatalf("Submit = %v, want ErrExclusiveKeyHeld", err)
	}
	var held *ExclusiveKeyHeldError
	if !errors.As(err, &held) {
		t.Fatalf("Submit = %v, not an *ExclusiveKeyHeldError", err)
	}
	if held.Key != key || held.DAGID != holder {
		t.Fatalf("held = %+v, want key %q held by %s", held, key, holder)
	}
}

func assertLatest(t *testing.T, wf *Workflow, key, want string) {
	t.Helper()
	meta, err := LatestForKey(context.Background(), wf, key)
	if err != nil {
		t.Fatalf("LatestForKey(%q): %v", key, err)
	}
	if meta.ID != want {
		t.Fatalf("LatestForKey(%q) = %s, want %s", key, meta.ID, want)
	}
}

// While the holder is not terminal, a second Submit with the key fails,
// names the holder, persists nothing and can be submitted again later.
func TestExclusiveKey_HeldWhileActive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []SubmitOption
		status DAGStatus // "" keeps the status Submit wrote
	}{
		{name: "running"},
		{name: "start_paused", opts: []SubmitOption{StartPaused()}},
		{name: "pausing", status: DAGStatusPausing},
		{name: "paused", status: DAGStatusPaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf, store, enq := newExclusiveWF(t)
			ctx := context.Background()
			first := twoStepDAG()
			if err := first.Submit(ctx, wf, append(tc.opts, ExclusiveKey("upgrade"))...); err != nil {
				t.Fatal(err)
			}
			if tc.status != "" {
				setDAGStatus(t, store, first.ID(), tc.status)
			}
			enqueued := enq.count()

			second := twoStepDAG()
			assertHeld(t, second.Submit(ctx, wf, ExclusiveKey("upgrade")), "upgrade", first.ID())
			assertAbsent(t, store, second.ID(), "a", "b")
			if enq.count() != enqueued {
				t.Fatalf("a refused Submit enqueued %d tasks", enq.count()-enqueued)
			}
			assertLatest(t, wf, "upgrade", first.ID())

			// Refused before anything was claimed: the same *DAG goes
			// through once the holder ends.
			setDAGStatus(t, store, first.ID(), DAGStatusCanceled)
			if err := second.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
				t.Fatalf("resubmit after the holder ended: %v", err)
			}
			assertLatest(t, wf, "upgrade", second.ID())
		})
	}
}

// A terminal holder no longer holds the key: the next Submit takes it over
// and the key points to the new DAG.
func TestExclusiveKey_TakeoverAfterTerminal(t *testing.T) {
	for _, status := range []DAGStatus{DAGStatusDone, DAGStatusFailed, DAGStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			wf, store, _ := newExclusiveWF(t)
			ctx := context.Background()
			first := twoStepDAG()
			if err := first.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
				t.Fatal(err)
			}
			setDAGStatus(t, store, first.ID(), status)
			assertLatest(t, wf, "upgrade", first.ID()) // the last holder

			second := twoStepDAG()
			if err := second.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
				t.Fatalf("Submit after a %s holder: %v", status, err)
			}
			assertLatest(t, wf, "upgrade", second.ID())
			third := twoStepDAG()
			assertHeld(t, third.Submit(ctx, wf, ExclusiveKey("upgrade")), "upgrade", second.ID())
		})
	}
}

// A key that points to a DAG with no meta (DeleteDAG crashed after the meta)
// is free.
func TestExclusiveKey_MissingHolderTakenOver(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	ctx := context.Background()
	first := twoStepDAG()
	if err := first.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMeta(ctx, first.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := LatestForKey(ctx, wf, "upgrade"); !errors.Is(err, ErrDAGNotFound) {
		t.Fatalf("LatestForKey on a missing holder = %v, want ErrDAGNotFound", err)
	}
	second := twoStepDAG()
	if err := second.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatalf("Submit over a missing holder: %v", err)
	}
	assertLatest(t, wf, "upgrade", second.ID())
}

// DeleteDAG of the holder frees the key and removes the key record.
func TestExclusiveKey_DeleteDAGFreesKey(t *testing.T) {
	wf, _, _ := newExclusiveWF(t)
	ctx := context.Background()
	first := twoStepDAG()
	if err := first.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDAG(ctx, wf, first.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := LatestForKey(ctx, wf, "upgrade"); !errors.Is(err, ErrExclusiveKeyNotFound) {
		t.Fatalf("LatestForKey after DeleteDAG = %v, want ErrExclusiveKeyNotFound", err)
	}
	second := twoStepDAG()
	if err := second.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatalf("Submit after DeleteDAG: %v", err)
	}
	assertLatest(t, wf, "upgrade", second.ID())
}

// DeleteDAG of a DAG that no longer holds the key leaves the key alone.
func TestExclusiveKey_DeleteOldHolderKeepsNewClaim(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	ctx := context.Background()
	first := twoStepDAG()
	if err := first.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatal(err)
	}
	setDAGStatus(t, store, first.ID(), DAGStatusDone)
	second := twoStepDAG()
	if err := second.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDAG(ctx, wf, first.ID()); err != nil {
		t.Fatal(err)
	}
	assertLatest(t, wf, "upgrade", second.ID())
	assertHeld(t, twoStepDAG().Submit(ctx, wf, ExclusiveKey("upgrade")), "upgrade", second.ID())
}

func TestLatestForKey_NeverClaimed(t *testing.T) {
	wf, _, _ := newExclusiveWF(t)
	if _, err := LatestForKey(context.Background(), wf, "nothing"); !errors.Is(err, ErrExclusiveKeyNotFound) {
		t.Fatalf("got %v, want ErrExclusiveKeyNotFound", err)
	}
}

// The meta records the keys the DAG claimed.
func TestExclusiveKey_RecordedOnMeta(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	ctx := context.Background()
	d := twoStepDAG()
	if err := d.Submit(ctx, wf, ExclusiveKey("b"), ExclusiveKey("a"), ExclusiveKey("b")); err != nil {
		t.Fatal(err)
	}
	meta, _, err := store.GetMetaLatest(ctx, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(meta.ExclusiveKeys, []string{"b", "a"}) {
		t.Fatalf("ExclusiveKeys = %v, want [b a] (deduplicated, in order)", meta.ExclusiveKeys)
	}
}

// A DAG can hold several keys; a Submit that finds any of its keys held
// claims none of them.
func TestExclusiveKey_MultipleKeys(t *testing.T) {
	wf, _, _ := newExclusiveWF(t)
	ctx := context.Background()
	first := twoStepDAG()
	if err := first.Submit(ctx, wf, ExclusiveKey("x"), ExclusiveKey("y")); err != nil {
		t.Fatal(err)
	}
	second := twoStepDAG()
	assertHeld(t, second.Submit(ctx, wf, ExclusiveKey("z"), ExclusiveKey("y")), "y", first.ID())
	if _, err := LatestForKey(ctx, wf, "z"); !errors.Is(err, ErrExclusiveKeyNotFound) {
		t.Fatalf("refused Submit claimed z: %v", err)
	}
	third := twoStepDAG()
	if err := third.Submit(ctx, wf, ExclusiveKey("z")); err != nil {
		t.Fatalf("Submit with a free key: %v", err)
	}
	assertLatest(t, wf, "x", first.ID())
	assertLatest(t, wf, "y", first.ID())
	assertLatest(t, wf, "z", third.ID())
}

// A submit hook can make a workflow type exclusive in one place.
func TestExclusiveKey_FromSubmitHook(t *testing.T) {
	wf, _, _ := newExclusiveWF(t)
	wf.UseSubmitHook(func(_ context.Context, meta DAGMeta) ([]SubmitOption, error) {
		if slices.Contains(meta.Labels, "cluster-op") {
			return []SubmitOption{ExclusiveKey("exclusive-cluster-op")}, nil
		}
		return nil, nil
	})
	ctx := context.Background()
	first := twoStepDAG(WithLabels("cluster-op"))
	if err := first.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if err := twoStepDAG().Submit(ctx, wf); err != nil {
		t.Fatalf("unlabeled DAG: %v", err)
	}
	assertHeld(t, twoStepDAG(WithLabels("cluster-op")).Submit(ctx, wf), "exclusive-cluster-op", first.ID())
}

// Keys are arbitrary text; an empty key is refused before anything is
// written.
func TestExclusiveKey_Validation(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	ctx := context.Background()
	d := twoStepDAG()
	if err := d.Submit(ctx, wf, ExclusiveKey("")); !errors.Is(err, ErrInvalidExclusiveKey) {
		t.Fatalf("empty key: got %v, want ErrInvalidExclusiveKey", err)
	}
	assertAbsent(t, store, d.ID(), "a", "b")
	odd := "upgrade: cluster/eu-1 · ünïcode.meta"
	if err := d.Submit(ctx, wf, ExclusiveKey(odd)); err != nil {
		t.Fatalf("arbitrary key text: %v", err)
	}
	assertLatest(t, wf, odd, d.ID())
}

// Keys count toward the atomic commit's record limit.
func TestExclusiveKey_CountsTowardBatchLimit(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	wf.MaxSubmitBatch = 4 // meta + 2 steps + 1 key fit; a second key does not
	ctx := context.Background()
	d := twoStepDAG()
	if err := d.Submit(ctx, wf, ExclusiveKey("a"), ExclusiveKey("b")); !errors.Is(err, ErrDAGTooLarge) {
		t.Fatalf("got %v, want ErrDAGTooLarge", err)
	}
	assertAbsent(t, store, d.ID(), "a", "b")
	if err := d.Submit(ctx, wf, ExclusiveKey("a")); err != nil {
		t.Fatalf("one key: %v", err)
	}
}

// A lost commit reply: the retry finds the key held by its own DAG and
// recognizes its earlier commit instead of reporting the key held.
func TestExclusiveKey_UncertainRetryConverges(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore(), uncertainNext: 1}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG()
	if err := d.Submit(ctx, wf, ExclusiveKey("upgrade")); !errors.Is(err, ErrSubmitUncertain) {
		t.Fatalf("Submit = %v, want ErrSubmitUncertain", err)
	}
	if err := d.Submit(ctx, wf, ExclusiveKey("upgrade")); err != nil {
		t.Fatalf("retry after uncertain commit: %v", err)
	}
	assertLatest(t, wf, "upgrade", d.ID())
	assertHeld(t, twoStepDAG().Submit(ctx, wf, ExclusiveKey("upgrade")), "upgrade", d.ID())
}

// A pinned DAG ID that is taken is reported as such, not as a held key, even
// when the key points to that same ID.
func TestExclusiveKey_PinnedIDTaken(t *testing.T) {
	wf, _, _ := newExclusiveWF(t)
	ctx := context.Background()
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf, ExclusiveKey("k")); err != nil {
		t.Fatal(err)
	}
	err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf, ExclusiveKey("k"))
	if !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("got %v, want ErrStaleRevision (DAG ID taken)", err)
	}
}

// runExclusiveRace starts n concurrent Submits with the same key: exactly one
// succeeds, every other one is refused with ErrExclusiveKeyHeld naming the
// winner, and the key points to the winner.
func runExclusiveRace(t *testing.T, wf *Workflow, n int) string {
	t.Helper()
	ctx := context.Background()
	type res struct {
		id  string
		err error
	}
	out := make(chan res, n)
	var start sync.WaitGroup
	start.Add(1)
	for i := 0; i < n; i++ {
		d := twoStepDAG(WithDAGID(fmt.Sprintf("racer-%d", i)))
		go func() {
			start.Wait()
			out <- res{d.ID(), d.Submit(ctx, wf, ExclusiveKey("race"))}
		}()
	}
	start.Done()
	winner := ""
	var refused []error
	for i := 0; i < n; i++ {
		r := <-out
		switch {
		case r.err == nil:
			if winner != "" {
				t.Fatalf("two winners: %s and %s", winner, r.id)
			}
			winner = r.id
		case errors.Is(r.err, ErrExclusiveKeyHeld):
			refused = append(refused, r.err)
		default:
			t.Errorf("racer %s: %v", r.id, r.err)
		}
	}
	if winner == "" {
		t.Fatal("no winner")
	}
	for _, err := range refused {
		var held *ExclusiveKeyHeldError
		if errors.As(err, &held) && held.DAGID != winner {
			t.Errorf("refused naming %s, the winner is %s", held.DAGID, winner)
		}
	}
	assertLatest(t, wf, "race", winner)
	return winner
}

func TestExclusiveKey_Race_OneWins(t *testing.T) {
	wf, store, _ := newExclusiveWF(t)
	winner := runExclusiveRace(t, wf, 50)
	dags, _ := store.ListDAGs(context.Background())
	if len(dags) != 1 || dags[0].ID != winner {
		t.Fatalf("ListDAGs = %+v, want only %s", dags, winner)
	}
}
