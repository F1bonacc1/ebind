package workflow

import (
	"context"
	"errors"
	"testing"
	"time"
)

// runCompleteStepContract is part of runStoreContract; NatsStore runs it on
// its own (TestNatsStore_CompleteStepContract). CompleteStep is the fix for
// #52: a step record and its result are written in one atomic commit.
func runCompleteStepContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	running := func(t *testing.T, s StateStore) uint64 {
		t.Helper()
		rev, err := s.PutStep(context.Background(), "d", "a",
			StepRecord{DAGID: "d", StepID: "a", FnName: "X", Status: StatusRunning}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	done := StepRecord{DAGID: "d", StepID: "a", FnName: "X", Status: StatusDone}

	t.Run("CompleteStep_CommitsBoth", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rev, err := s.CompleteStep(ctx, "d", "a", done, running(t, s), []byte(`42`))
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := s.GetStep(ctx, "d", "a")
		if err != nil || got.Status != StatusDone {
			t.Fatalf("step=%+v err=%v, want done", got, err)
		}
		if res, err := s.GetResult(ctx, "d", "a"); err != nil || string(res) != `42` {
			t.Fatalf("result=%q err=%v, want 42", res, err)
		}
		// The returned revision is the step's: a CAS from it succeeds
		// without a read-back.
		if _, err := s.PutStep(ctx, "d", "a", done, rev); err != nil {
			t.Fatalf("CAS from CompleteStep revision %d: %v", rev, err)
		}
	})

	t.Run("CompleteStep_StaleWritesNothing", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rev := running(t, s)
		if _, err := s.CompleteStep(ctx, "d", "a", done, rev+7, []byte(`42`)); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("stale CompleteStep: got %v, want ErrStaleRevision", err)
		}
		got, gotRev, _ := s.GetStep(ctx, "d", "a")
		if got.Status != StatusRunning || gotRev != rev {
			t.Fatalf("step=%s rev=%d after a stale CompleteStep, want running rev %d", got.Status, gotRev, rev)
		}
		if res, err := s.GetResult(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Fatalf("result=%q err=%v after a stale CompleteStep, want ErrStepNotFound", res, err)
		}
	})

	t.Run("CompleteStep_NeverCreates", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CompleteStep(ctx, "d", "a", done, 0, []byte(`42`)); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("CompleteStep with revision 0: got %v, want ErrStaleRevision", err)
		}
		if _, _, err := s.GetStep(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Fatalf("step created by CompleteStep: %v", err)
		}
		if _, err := s.GetResult(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Fatalf("result written by a refused CompleteStep: %v", err)
		}
	})

	t.Run("CompleteStep_ReplacesExistingResult", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		rev := running(t, s)
		if err := s.PutResult(ctx, "d", "a", []byte(`"orphan"`)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteStep(ctx, "d", "a", done, rev, []byte(`42`)); err != nil {
			t.Fatal(err)
		}
		if res, _ := s.GetResult(ctx, "d", "a"); string(res) != `42` {
			t.Fatalf("result=%q, want 42", res)
		}
	})

	t.Run("CompleteStep_EmptyResult", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CompleteStep(ctx, "d", "a", done, running(t, s), nil); err != nil {
			t.Fatal(err)
		}
		if res, err := s.GetResult(ctx, "d", "a"); err != nil || len(res) != 0 {
			t.Fatalf("result=%q err=%v, want an empty result", res, err)
		}
	})

	t.Run("CompleteStep_WakesWatchResult", func(t *testing.T) {
		s := newStore(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rev := running(t, s)
		ch, err := s.WatchResult(ctx, "d", "a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteStep(ctx, "d", "a", done, rev, []byte(`42`)); err != nil {
			t.Fatal(err)
		}
		select {
		case res := <-ch:
			if string(res) != `42` {
				t.Fatalf("watched result=%q, want 42", res)
			}
		case <-ctx.Done():
			t.Fatal("WatchResult never delivered the result")
		}
	})
}

func TestNatsStore_CompleteStepContract(t *testing.T) {
	runCompleteStepContract(t, func(t *testing.T) StateStore { return newTestNatsStore(t) })
}
