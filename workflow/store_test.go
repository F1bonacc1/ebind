package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// runStoreContract runs the contract tests against any StateStore implementation.
// Both store_mem and store_nats must pass these.
func runStoreContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	runWatchDAGContract(t, newStore)
	runGetMetaLatestContract(t, newStore)
	runGetStepLatestContract(t, newStore)
	runCreateDAGContract(t, newStore)
	runCompleteStepContract(t, newStore)

	t.Run("PutMeta_CreateOnce", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		m := DAGMeta{ID: "d1", Status: DAGStatusRunning, CreatedAt: time.Now().UTC()}
		if err := s.PutMeta(ctx, "d1", m, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.PutMeta(ctx, "d1", m, 0); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("second create should fail with ErrStaleRevision, got %v", err)
		}
	})

	t.Run("PutMeta_CAS", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		m := DAGMeta{ID: "d", Status: DAGStatusRunning}
		_ = s.PutMeta(ctx, "d", m, 0)
		_, rev, _ := s.GetMeta(ctx, "d")
		if err := s.PutMeta(ctx, "d", m, rev); err != nil {
			t.Errorf("valid CAS: %v", err)
		}
		if err := s.PutMeta(ctx, "d", m, rev); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("stale CAS: got %v", err)
		}
	})

	t.Run("Step_CRUD", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rec := StepRecord{DAGID: "d", StepID: "a", FnName: "X", Status: StatusPending}
		if _, err := s.PutStep(ctx, "d", "a", rec, 0); err != nil {
			t.Fatal(err)
		}
		got, rev, err := s.GetStep(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		if got.FnName != "X" {
			t.Errorf("got %+v", got)
		}
		rec.Status = StatusRunning
		if _, err := s.PutStep(ctx, "d", "a", rec, rev); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Step_PutReturnsUsableRevision", func(t *testing.T) {
		// The revision PutStep returns must be directly usable for a follow-up
		// CAS without a GetStep read-back. Submit relies on this to mark a root
		// Running straight from the create revision, avoiding a direct-get read
		// that a lagging replica can answer with a stale "not found". See
		// workflow/dag.go Submit.
		s := newStore(t)
		ctx := context.Background()
		rec := StepRecord{DAGID: "d", StepID: "a", FnName: "X", Status: StatusPending}
		rev, err := s.PutStep(ctx, "d", "a", rec, 0)
		if err != nil {
			t.Fatal(err)
		}
		if rev == 0 {
			t.Fatalf("create returned revision 0, want non-zero")
		}
		// CAS straight from the returned create revision — no read-back.
		rec.Status = StatusRunning
		rev2, err := s.PutStep(ctx, "d", "a", rec, rev)
		if err != nil {
			t.Fatalf("CAS from returned create revision: %v", err)
		}
		if rev2 == 0 || rev2 == rev {
			t.Fatalf("update revision: got %d (prev %d), want a new non-zero revision", rev2, rev)
		}
		// The revision PutStep reported must match what GetStep observes.
		got, grev, err := s.GetStep(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		if grev != rev2 {
			t.Errorf("revision mismatch: PutStep reported %d, GetStep sees %d", rev2, grev)
		}
		if got.Status != StatusRunning {
			t.Errorf("status: got %v, want Running", got.Status)
		}
		// The superseded create revision must now be stale.
		if _, err := s.PutStep(ctx, "d", "a", rec, rev); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("CAS with superseded revision: got %v, want ErrStaleRevision", err)
		}
	})

	t.Run("Step_StaleCAS", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rec := StepRecord{DAGID: "d", StepID: "a", Status: StatusPending}
		_, _ = s.PutStep(ctx, "d", "a", rec, 0)
		if _, err := s.PutStep(ctx, "d", "a", rec, 999); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("stale CAS: %v", err)
		}
	})

	t.Run("ListSteps", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		_, _ = s.PutStep(ctx, "d", "a", StepRecord{StepID: "a"}, 0)
		_, _ = s.PutStep(ctx, "d", "b", StepRecord{StepID: "b"}, 0)
		steps, err := s.ListSteps(ctx, "d")
		if err != nil {
			t.Fatal(err)
		}
		if len(steps) != 2 {
			t.Errorf("got %d steps", len(steps))
		}
	})

	t.Run("Result_PutGet", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		payload := json.RawMessage(`{"hello":"world"}`)
		if err := s.PutResult(ctx, "d", "a", payload); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetResult(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(payload) {
			t.Errorf("got %s", got)
		}
	})

	t.Run("Signal_CreateOnce_FirstWins", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		first := SignalRecord{DAGID: "d", Name: "go", Payload: json.RawMessage(`1`), DeliveredAt: time.Now().UTC()}
		if err := s.PutSignal(ctx, "d", first); err != nil {
			t.Fatal(err)
		}
		second := first
		second.Payload = json.RawMessage(`2`)
		if err := s.PutSignal(ctx, "d", second); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("duplicate create should fail with ErrStaleRevision, got %v", err)
		}
		got, err := s.GetSignal(ctx, "d", "go")
		if err != nil {
			t.Fatal(err)
		}
		if string(got.Payload) != `1` {
			t.Errorf("first payload must win, got %s", got.Payload)
		}
	})

	t.Run("Signal_GetMissing", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.GetSignal(context.Background(), "d", "nope"); !errors.Is(err, ErrSignalNotFound) {
			t.Errorf("want ErrSignalNotFound, got %v", err)
		}
	})

	// Names chosen to attack the KV key encoding: a name that could collide
	// with the .meta suffix scan, one containing the .step. delimiter, and
	// arbitrary unicode. All must round-trip and stay invisible to the other
	// scans.
	t.Run("Signal_ListAndEncodingHazards", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		names := []string{"meta", "a.step.b", "emoji 🎉 name", "x"}
		for _, n := range names {
			if err := s.PutSignal(ctx, "d", SignalRecord{DAGID: "d", Name: n, DeliveredAt: time.Now().UTC()}); err != nil {
				t.Fatalf("put %q: %v", n, err)
			}
		}
		sigs, err := s.ListSignals(ctx, "d")
		if err != nil {
			t.Fatal(err)
		}
		if len(sigs) != len(names) {
			t.Fatalf("want %d signals, got %d", len(names), len(sigs))
		}
		seen := map[string]bool{}
		for _, rec := range sigs {
			seen[rec.Name] = true
		}
		for _, n := range names {
			if !seen[n] {
				t.Errorf("name %q did not round-trip", n)
			}
		}
		// A signal named "meta" must not surface as a DAG in ListDAGs.
		dags, err := s.ListDAGs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(dags) != 0 {
			t.Errorf("signal keys leaked into ListDAGs: %+v", dags)
		}
		// Nor as steps of the DAG.
		steps, err := s.ListSteps(ctx, "d")
		if err != nil {
			t.Fatal(err)
		}
		if len(steps) != 0 {
			t.Errorf("signal keys leaked into ListSteps: %+v", steps)
		}
	})

	t.Run("Signal_DeleteIdempotent", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if err := s.PutSignal(ctx, "d", SignalRecord{DAGID: "d", Name: "go", DeliveredAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteSignal(ctx, "d", "go"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetSignal(ctx, "d", "go"); !errors.Is(err, ErrSignalNotFound) {
			t.Errorf("want ErrSignalNotFound after delete, got %v", err)
		}
		if err := s.DeleteSignal(ctx, "d", "go"); err != nil {
			t.Errorf("second delete must be idempotent, got %v", err)
		}
	})

	t.Run("WatchResult_Immediate", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		_ = s.PutResult(ctx, "d", "a", []byte(`42`))
		ch, err := s.WatchResult(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		select {
		case data := <-ch:
			if string(data) != `42` {
				t.Errorf("got %s", data)
			}
		case <-time.After(time.Second):
			t.Fatal("watch did not fire immediately when value exists")
		}
	})

	t.Run("WatchResult_Async", func(t *testing.T) {
		s := newStore(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ch, err := s.WatchResult(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(100 * time.Millisecond)
			_ = s.PutResult(ctx, "d", "a", []byte(`"x"`))
		}()
		select {
		case data := <-ch:
			if string(data) != `"x"` {
				t.Errorf("got %s", data)
			}
		case <-ctx.Done():
			t.Fatal("watch timed out")
		}
	})

	t.Run("Delete_Meta_Step_Result", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		_ = s.PutMeta(ctx, "d", DAGMeta{ID: "d", Status: DAGStatusDone}, 0)
		_, _ = s.PutStep(ctx, "d", "a", StepRecord{StepID: "a"}, 0)
		_ = s.PutResult(ctx, "d", "a", []byte(`42`))

		if err := s.DeleteResult(ctx, "d", "a"); err != nil {
			t.Fatalf("DeleteResult: %v", err)
		}
		if _, err := s.GetResult(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Errorf("expected ErrStepNotFound after result delete, got %v", err)
		}
		if err := s.DeleteStep(ctx, "d", "a"); err != nil {
			t.Fatalf("DeleteStep: %v", err)
		}
		if _, _, err := s.GetStep(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Errorf("expected ErrStepNotFound after step delete, got %v", err)
		}
		if err := s.DeleteMeta(ctx, "d"); err != nil {
			t.Fatalf("DeleteMeta: %v", err)
		}
		if _, _, err := s.GetMeta(ctx, "d"); !errors.Is(err, ErrDAGNotFound) {
			t.Errorf("expected ErrDAGNotFound after meta delete, got %v", err)
		}

		if err := s.DeleteMeta(ctx, "d"); err != nil {
			t.Errorf("DeleteMeta idempotent: %v", err)
		}
		if err := s.DeleteStep(ctx, "d", "a"); err != nil {
			t.Errorf("DeleteStep idempotent: %v", err)
		}
		if err := s.DeleteResult(ctx, "d", "a"); err != nil {
			t.Errorf("DeleteResult idempotent: %v", err)
		}
	})

	t.Run("ListDAGs", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		_ = s.PutMeta(ctx, "d1", DAGMeta{ID: "d1", Status: DAGStatusRunning}, 0)
		_ = s.PutMeta(ctx, "d2", DAGMeta{ID: "d2", Status: DAGStatusDone}, 0)
		dags, err := s.ListDAGs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(dags) != 2 {
			t.Errorf("got %d DAGs: %+v", len(dags), dags)
		}
	})

	t.Run("ConcurrentCAS", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rec := StepRecord{StepID: "a", Attempt: 0}
		_, _ = s.PutStep(ctx, "d", "a", rec, 0)

		var wg sync.WaitGroup
		var successes, failures int
		var muCounts sync.Mutex
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, rev, _ := s.GetStep(ctx, "d", "a")
				got.Attempt++
				_, err := s.PutStep(ctx, "d", "a", got, rev)
				muCounts.Lock()
				if err == nil {
					successes++
				} else {
					failures++
				}
				muCounts.Unlock()
			}()
		}
		wg.Wait()
		if successes == 0 {
			t.Error("expected at least one concurrent CAS to succeed")
		}
		if successes+failures != 10 {
			t.Errorf("lost updates: %d+%d != 10", successes, failures)
		}
	})
}

func TestMemStore_Contract(t *testing.T) {
	runStoreContract(t, func(t *testing.T) StateStore { return NewMemStore() })
}

// runGetMetaLatestContract is part of runStoreContract; NatsStore runs it on
// its own (TestNatsStore_GetMetaLatestContract) like the watch contract.
func runGetMetaLatestContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	t.Run("GetMetaLatest_CASUsableRevision", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, _, err := s.GetMetaLatest(ctx, "nope"); !errors.Is(err, ErrDAGNotFound) {
			t.Fatalf("missing: got %v, want ErrDAGNotFound", err)
		}
		m := DAGMeta{ID: "d", Status: DAGStatusRunning}
		if err := s.PutMeta(ctx, "d", m, 0); err != nil {
			t.Fatal(err)
		}
		_, rev, _ := s.GetMeta(ctx, "d")
		m.ArmedMatchers = []BPMatcher{BeforeStep("x")}
		if err := s.PutMeta(ctx, "d", m, rev); err != nil {
			t.Fatal(err)
		}
		got, latestRev, err := s.GetMetaLatest(ctx, "d")
		if err != nil || len(got.ArmedMatchers) != 1 || latestRev == rev {
			t.Fatalf("latest = %+v rev %d (old %d), %v", got, latestRev, rev, err)
		}
		// The revision must CAS like GetMeta's.
		if err := s.PutMeta(ctx, "d", got, latestRev); err != nil {
			t.Fatalf("CAS from GetMetaLatest revision: %v", err)
		}
		if err := s.DeleteMeta(ctx, "d"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.GetMetaLatest(ctx, "d"); !errors.Is(err, ErrDAGNotFound) {
			t.Fatalf("deleted: got %v, want ErrDAGNotFound", err)
		}
	})

}

// runGetStepLatestContract is runGetMetaLatestContract for step records.
func runGetStepLatestContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	t.Run("GetStepLatest_CASUsableRevision", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, _, err := s.GetStepLatest(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Fatalf("missing: got %v, want ErrStepNotFound", err)
		}
		rec := StepRecord{DAGID: "d", StepID: "a", Status: StatusPending}
		rev, err := s.PutStep(ctx, "d", "a", rec, 0)
		if err != nil {
			t.Fatal(err)
		}
		rec.Held = true
		if rev, err = s.PutStep(ctx, "d", "a", rec, rev); err != nil {
			t.Fatal(err)
		}
		got, latestRev, err := s.GetStepLatest(ctx, "d", "a")
		if err != nil || !got.Held || latestRev != rev {
			t.Fatalf("latest = %+v rev %d, %v; want held at rev %d", got, latestRev, err, rev)
		}
		if _, err := s.PutStep(ctx, "d", "a", got, latestRev); err != nil {
			t.Fatalf("CAS from GetStepLatest revision: %v", err)
		}
		if err := s.DeleteStep(ctx, "d", "a"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.GetStepLatest(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Fatalf("deleted: got %v, want ErrStepNotFound", err)
		}
	})
}

func TestNatsStore_GetStepLatestContract(t *testing.T) {
	runGetStepLatestContract(t, func(t *testing.T) StateStore { return newTestNatsStore(t) })
}

func TestNatsStore_GetMetaLatestContract(t *testing.T) {
	runGetMetaLatestContract(t, func(t *testing.T) StateStore { return newTestNatsStore(t) })
}
