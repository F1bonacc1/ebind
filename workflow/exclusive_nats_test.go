package workflow

import (
	"context"
	"testing"
)

// Concurrent Submits with one key through a real NatsStore: the key claim is
// a CAS inside the atomic batch, so exactly one wins.
func TestNatsExclusiveKey_Race_OneWins(t *testing.T) {
	s := newTestNatsStore(t)
	wf := NewWorkflow(s, NewMemBus(), &captureEnq{})
	runExclusiveRace(t, wf, 30)
}

// Once the holder ends, concurrent takeovers race on the key's revision:
// exactly one wins again.
func TestNatsExclusiveKey_TakeoverRace_OneWins(t *testing.T) {
	s := newTestNatsStore(t)
	wf := NewWorkflow(s, NewMemBus(), &captureEnq{})
	ctx := context.Background()
	first := twoStepDAG()
	if err := first.Submit(ctx, wf, ExclusiveKey("race")); err != nil {
		t.Fatal(err)
	}
	setDAGStatus(t, s, first.ID(), DAGStatusDone)
	if winner := runExclusiveRace(t, wf, 30); winner == first.ID() {
		t.Fatal("the terminal holder won")
	}
}

// DeleteDAG on NATS removes the key record, and a pinned ID resubmitted over
// its own tombstones claims the key again.
func TestNatsExclusiveKey_DeleteAndResubmitPinned(t *testing.T) {
	s := newTestNatsStore(t)
	wf := NewWorkflow(s, NewMemBus(), &captureEnq{})
	ctx := context.Background()
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf, ExclusiveKey("k")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDAG(ctx, wf, "pin"); err != nil {
		t.Fatal(err)
	}
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf, ExclusiveKey("k")); err != nil {
		t.Fatalf("resubmit after delete: %v", err)
	}
	assertLatest(t, wf, "k", "pin")
	assertHeld(t, twoStepDAG().Submit(ctx, wf, ExclusiveKey("k")), "k", "pin")
}
