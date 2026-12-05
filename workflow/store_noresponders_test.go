package workflow

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// An atomic batch is sent as raw core requests, so it does not get the
// retry that jetstream.Publish has for "no responders" (nats.go retries it
// for leadership blips). Right after the KV stream is created, or while its
// leader changes, a server can answer "no responders" for a moment: the e2e
// TestBucketStartupRace failed in CI with CreateDAG returning it. Nothing of
// a batch is stored when its first message has no responders, so the store
// retries it.

// parkSubjects takes the KV stream off its subjects (its data stays) so a
// request to a key gets "no responders", and puts them back after d. The
// returned func waits for the restore.
func parkSubjects(t *testing.T, s *NatsStore, d time.Duration) (wait func()) {
	t.Helper()
	ctx := context.Background()
	js := testJetStream(t, s)
	st, err := js.Stream(ctx, kvStreamName)
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.CachedInfo().Config
	orig := cfg.Subjects
	cfg.Subjects = []string{"$KV.ebind-parked.>"}
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(d)
		cfg.Subjects = orig
		_, err := js.UpdateStream(ctx, cfg)
		done <- err
	}()
	return func() {
		if err := <-done; err != nil {
			t.Fatalf("restore subjects: %v", err)
		}
	}
}

func TestNatsStore_CreateDAG_RetriesNoResponders(t *testing.T) {
	s := newTestNatsStore(t)
	ctx := context.Background()

	wait := parkSubjects(t, s, 300*time.Millisecond)
	_, err := s.CreateDAG(ctx, createFixture("d", "a"))
	wait()
	if err != nil {
		t.Fatalf("CreateDAG while the stream had no responders for 300ms: %v", err)
	}
	if _, _, err := s.GetStep(ctx, "d", "a"); err != nil {
		t.Fatalf("step after CreateDAG: %v", err)
	}
}

func TestNatsStore_CompleteStep_RetriesNoResponders(t *testing.T) {
	s := newTestNatsStore(t)
	ctx := context.Background()
	revs, err := s.CreateDAG(ctx, createFixture("d", "a"))
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := s.GetStep(ctx, "d", "a")
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusDone

	wait := parkSubjects(t, s, 300*time.Millisecond)
	_, err = s.CompleteStep(ctx, "d", "a", rec, revs["a"], []byte(`2`))
	wait()
	if err != nil {
		t.Fatalf("CompleteStep while the stream had no responders for 300ms: %v", err)
	}
	if res, err := s.GetResult(ctx, "d", "a"); err != nil || string(res) != `2` {
		t.Fatalf("result=%q err=%v, want 2", res, err)
	}
}

// The retry stops after noRespondersRetryFor and returns the error.
func TestNatsStore_NoResponders_GivesUp(t *testing.T) {
	orig := noRespondersRetryFor
	noRespondersRetryFor = 50 * time.Millisecond
	defer func() { noRespondersRetryFor = orig }()

	s := newTestNatsStore(t)
	wait := parkSubjects(t, s, time.Second)
	defer wait()
	if _, err := s.CreateDAG(context.Background(), createFixture("d", "a")); !errors.Is(err, nats.ErrNoResponders) {
		t.Fatalf("got %v, want nats.ErrNoResponders", err)
	}
}

// A commit whose reply was lost is uncertain: it may have been stored, so it
// is never retried, whatever the underlying error.
func TestRetryNoResponders_NotForUncertainCommit(t *testing.T) {
	if !retryNoResponders(nats.ErrNoResponders) {
		t.Fatal("no responders on the first message must be retried")
	}
	uncertain := fmt.Errorf("%w: commit reply: %w", ErrSubmitUncertain, nats.ErrNoResponders)
	if retryNoResponders(uncertain) {
		t.Fatal("an uncertain commit must not be retried")
	}
	if retryNoResponders(errors.New("other")) {
		t.Fatal("other errors must not be retried")
	}
}
