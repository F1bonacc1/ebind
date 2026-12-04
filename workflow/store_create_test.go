package workflow

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// testJetStream returns a JetStream handle on the store's own connection.
func testJetStream(t *testing.T, s *NatsStore) jetstream.JetStream {
	t.Helper()
	js, err := jetstream.New(s.nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

func createFixture(dagID string, stepIDs ...string) DAGCreate {
	c := DAGCreate{Meta: DAGMeta{ID: dagID, Status: DAGStatusRunning, CreatedAt: time.Now().UTC()}}
	for _, id := range stepIDs {
		c.Steps = append(c.Steps, StepRecord{DAGID: dagID, StepID: id, FnName: "f", Status: StatusPending})
	}
	return c
}

// assertAbsent fails unless dagID has no meta and none of stepIDs exist.
func assertAbsent(t *testing.T, s StateStore, dagID string, stepIDs ...string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := s.GetMetaLatest(ctx, dagID); !errors.Is(err, ErrDAGNotFound) {
		t.Errorf("meta of %s: got %v, want ErrDAGNotFound", dagID, err)
	}
	for _, id := range stepIDs {
		if _, _, err := s.GetStep(ctx, dagID, id); !errors.Is(err, ErrStepNotFound) {
			t.Errorf("step %s/%s: got %v, want ErrStepNotFound", dagID, id, err)
		}
	}
}

// runCreateDAGContract is part of runStoreContract; NatsStore runs it on its
// own (TestNatsStore_CreateDAGContract).
func runCreateDAGContract(t *testing.T, newStore func(t *testing.T) StateStore) {
	t.Run("CreateDAG_CommitsAll_RevisionsCAS", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		revs, err := s.CreateDAG(ctx, createFixture("d", "a", "b", "c"))
		if err != nil {
			t.Fatal(err)
		}
		if meta, _, err := s.GetMetaLatest(ctx, "d"); err != nil || meta.ID != "d" {
			t.Fatalf("meta = %+v, %v", meta, err)
		}
		steps, err := s.ListSteps(ctx, "d")
		if err != nil || len(steps) != 3 {
			t.Fatalf("steps = %d, %v", len(steps), err)
		}
		for _, id := range []string{"a", "b", "c"} {
			rev, ok := revs[id]
			if !ok || rev == 0 {
				t.Fatalf("no revision for %s: %v", id, revs)
			}
			rec := StepRecord{DAGID: "d", StepID: id, FnName: "f", Status: StatusRunning}
			if _, err := s.PutStep(ctx, "d", id, rec, rev); err != nil {
				t.Errorf("CAS %s from create revision %d: %v", id, rev, err)
			}
		}
	})

	t.Run("CreateDAG_MetaExists_WritesNothing", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if err := s.PutMeta(ctx, "d", DAGMeta{ID: "d", Status: DAGStatusRunning}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateDAG(ctx, createFixture("d", "a")); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("got %v, want ErrStaleRevision", err)
		}
		if _, _, err := s.GetStep(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Errorf("step a written by a rejected create: %v", err)
		}
	})

	t.Run("CreateDAG_LastStepExists_WritesNothing", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.PutStep(ctx, "d", "c", StepRecord{DAGID: "d", StepID: "c"}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateDAG(ctx, createFixture("d", "a", "b", "c")); !errors.Is(err, ErrStaleRevision) {
			t.Fatalf("got %v, want ErrStaleRevision", err)
		}
		assertAbsent(t, s, "d", "a", "b")
	})

	t.Run("CreateDAG_AfterDelete_Recreates", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, err := s.CreateDAG(ctx, createFixture("d", "a", "b")); err != nil {
			t.Fatal(err)
		}
		wf := &Workflow{Store: s}
		if err := DeleteDAG(ctx, wf, "d"); err != nil {
			t.Fatal(err)
		}
		// Same DAG ID, an overlapping and a new step: deleted keys count as
		// absent.
		revs, err := s.CreateDAG(ctx, createFixture("d", "b", "c"))
		if err != nil {
			t.Fatalf("recreate after delete: %v", err)
		}
		for id, rev := range revs {
			rec := StepRecord{DAGID: "d", StepID: id, Status: StatusRunning}
			if _, err := s.PutStep(ctx, "d", id, rec, rev); err != nil {
				t.Errorf("CAS %s from recreate revision %d: %v", id, rev, err)
			}
		}
		if _, _, err := s.GetStep(ctx, "d", "a"); !errors.Is(err, ErrStepNotFound) {
			t.Errorf("deleted step a came back: %v", err)
		}
		// A live record is still a conflict.
		if _, err := s.CreateDAG(ctx, createFixture("d", "x")); !errors.Is(err, ErrStaleRevision) {
			t.Errorf("create over live DAG: got %v, want ErrStaleRevision", err)
		}
	})
}

func TestNatsStore_CreateDAGContract(t *testing.T) {
	runCreateDAGContract(t, func(t *testing.T) StateStore { return newTestNatsStore(t) })
}

// The server caps an atomic batch at max_batch_size (1000 by default): the
// meta plus 1000 steps is rejected whole.
func TestNatsStore_CreateDAG_TooLarge(t *testing.T) {
	s := newTestNatsStore(t)
	ctx := context.Background()
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = fmt.Sprintf("s%04d", i)
	}
	if _, err := s.CreateDAG(ctx, createFixture("big", ids...)); !errors.Is(err, ErrDAGTooLarge) {
		t.Fatalf("got %v, want ErrDAGTooLarge", err)
	}
	assertAbsent(t, s, "big", ids[0], ids[999])
	// 999 steps + meta fit.
	if _, err := s.CreateDAG(ctx, createFixture("big", ids[:999]...)); err != nil {
		t.Fatalf("999 steps: %v", err)
	}
}

// More concurrent creates than the stream's 50 open batches: the busy
// rejections are retried, so every create lands.
func TestNatsStore_CreateDAG_ConcurrentBeyondInflightLimit(t *testing.T) {
	s := newTestNatsStore(t)
	ctx := context.Background()
	const n = 200
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			ids := make([]string, 50)
			for j := range ids {
				ids[j] = fmt.Sprintf("s%d", j)
			}
			_, err := s.CreateDAG(ctx, createFixture(fmt.Sprintf("c%d", i), ids...))
			errs <- err
		}(i)
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Errorf("create: %v", err)
		}
	}
	dags, err := s.ListDAGs(ctx)
	if err != nil || len(dags) != n {
		t.Fatalf("ListDAGs = %d, %v; want %d", len(dags), err, n)
	}
}

// Many racers create the same DAG ID: exactly one wins, the rest get
// ErrStaleRevision, and the winner's steps are the ones stored.
func TestNatsStore_CreateDAG_SameIDRace_OneWins(t *testing.T) {
	s := newTestNatsStore(t)
	ctx := context.Background()
	const n = 60
	type res struct {
		i   int
		err error
	}
	out := make(chan res, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			_, err := s.CreateDAG(ctx, createFixture("same", fmt.Sprintf("only-%d", i), "shared"))
			out <- res{i, err}
		}(i)
	}
	winner := -1
	for i := 0; i < n; i++ {
		r := <-out
		switch {
		case r.err == nil:
			if winner >= 0 {
				t.Fatalf("two winners: %d and %d", winner, r.i)
			}
			winner = r.i
		case !errors.Is(r.err, ErrStaleRevision):
			t.Errorf("racer %d: %v", r.i, r.err)
		}
	}
	if winner < 0 {
		t.Fatal("no winner")
	}
	steps, err := s.ListSteps(ctx, "same")
	if err != nil || len(steps) != 2 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}
	if _, _, err := s.GetStep(ctx, "same", fmt.Sprintf("only-%d", winner)); err != nil {
		t.Errorf("winner's step missing: %v", err)
	}
}

// A process from an older release rewrites the bucket config with
// CreateOrUpdateKeyValue, which turns atomic publish off: CreateDAG then
// fails with ErrAtomicPublishDisabled (after a short retry), and the next
// NewNatsStore turns it back on.
func TestNatsStore_CreateDAG_AtomicDisabled(t *testing.T) {
	orig := atomicDisabledRetryFor
	atomicDisabledRetryFor = 50 * time.Millisecond
	defer func() { atomicDisabledRetryFor = orig }()

	s := newTestNatsStore(t)
	ctx := context.Background()
	js := testJetStream(t, s)
	st, err := js.Stream(ctx, kvStreamName)
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.CachedInfo().Config
	cfg.AllowAtomicPublish = false
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDAG(ctx, createFixture("d", "a")); !errors.Is(err, ErrAtomicPublishDisabled) {
		t.Fatalf("got %v, want ErrAtomicPublishDisabled", err)
	}
	assertAbsent(t, s, "d", "a")

	s2, err := NewNatsStore(ctx, js, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.CreateDAG(ctx, createFixture("d", "a")); err != nil {
		t.Fatalf("after NewNatsStore re-enabled it: %v", err)
	}
}

// Submit through a real NatsStore: a pinned DAG ID deleted and submitted
// again lands over the tombstones, and the new run's root is dispatched from
// the revisions the batch commit returned.
func TestNatsSubmit_PinnedIDAfterDelete(t *testing.T) {
	s := newTestNatsStore(t)
	enq := &captureEnq{}
	wf := NewWorkflow(s, NewMemBus(), enq)
	ctx := context.Background()
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDAG(ctx, wf, "pin"); err != nil {
		t.Fatal(err)
	}
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf); err != nil {
		t.Fatalf("resubmit after delete: %v", err)
	}
	if enq.count() != 2 {
		t.Fatalf("enqueued %d roots, want 2 (one per run)", enq.count())
	}
	rec, _, err := s.GetStep(ctx, "pin", "a")
	if err != nil || rec.Status != StatusRunning {
		t.Fatalf("root = %+v, %v; want running", rec, err)
	}
	if err := twoStepDAG(WithDAGID("pin")).Submit(ctx, wf); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("submit over a live DAG: %v, want ErrStaleRevision", err)
	}
}

// kvStreamConfig hand-builds the KV stream config (to add AllowAtomicPublish,
// which KeyValueConfig cannot express). It must stay identical to what
// nats.go's CreateKeyValue produces; this fails on a nats.go upgrade that
// changes the KV stream shape, before a bucket created by ebind differs from
// one created by any other KV client.
func TestKVStreamConfig_MatchesCreateKeyValue(t *testing.T) {
	s := newTestNatsStore(t)
	js := testJetStream(t, s)
	ctx := context.Background()

	if _, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "probe-kv", Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateStream(ctx, kvStreamConfig("probe-ours", 1)); err != nil {
		t.Fatal(err)
	}
	read := func(name string) jetstream.StreamConfig {
		st, err := js.Stream(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return st.CachedInfo().Config
	}
	theirs, ours := read("KV_probe-kv"), read("KV_probe-ours")
	if !ours.AllowAtomicPublish {
		t.Error("our KV stream config lost AllowAtomicPublish")
	}
	ours.Name, ours.Subjects, ours.AllowAtomicPublish = theirs.Name, theirs.Subjects, theirs.AllowAtomicPublish
	// The server writes _nats.* metadata itself (atomic publish raises the
	// required API level, _nats.req.level); only what clients set matters.
	for _, c := range []*jetstream.StreamConfig{&theirs, &ours} {
		for k := range c.Metadata {
			if strings.HasPrefix(k, "_nats.") {
				delete(c.Metadata, k)
			}
		}
	}
	if !reflect.DeepEqual(theirs, ours) {
		t.Errorf("KV stream config drifted from nats.go's CreateKeyValue:\n nats.go: %+v\n ours:    %+v", theirs, ours)
	}
	// The hand-built stream is a working KV bucket.
	kv, err := js.KeyValue(ctx, "probe-ours")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Create(ctx, "k", []byte("v")); err != nil {
		t.Fatalf("KV create on hand-built bucket: %v", err)
	}
}
