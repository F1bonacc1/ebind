//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/workflow"
)

// openPinnedStores opens a writer store on every node's URL and one reader
// store per node, pinned to that node: a reader's direct gets are answered by
// its own node's replica first, so a lagging replica answers them.
func openPinnedStores(t testing.TB, urls []string) (*workflow.NatsStore, []*workflow.NatsStore) {
	open := func(desc, url string) *workflow.NatsStore {
		nc, err := nats.Connect(url, nats.ReconnectWait(100*time.Millisecond), nats.MaxReconnects(-1))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		var s *workflow.NatsStore
		deadline := time.Now().Add(60 * time.Second)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			js, err := jetstream.New(nc)
			if err == nil {
				s, err = workflow.NewNatsStore(ctx, js, replicas)
			}
			cancel()
			if err == nil {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v", desc, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	writer := open("writer store", strings.Join(urls, ","))
	readers := make([]*workflow.NatsStore, len(urls))
	for i, u := range urls {
		readers[i] = open(fmt.Sprintf("reader store on node %d", i), u)
	}
	return writer, readers
}

// TestSnapshotConsistentUnderReplicaLag checks the acceptance property of
// #44 at R=3: while steps end and the meta is finalized after them, no
// Snapshot from any node shows a final meta with a step not yet terminal,
// misses a step, or reports a DAG the writer already committed as missing
// (a lagging replica must make it retry, not say ErrDAGNotFound).
// Background writes widen follower lag, and a mid-run follower restart opens
// the widest window. Snapshots may fail with an error around the restart.
func TestSnapshotConsistentUnderReplicaLag(t *testing.T) {
	c := startClusterWithRetry(t)
	t.Cleanup(c.Shutdown)
	var urls []string
	for _, n := range c.Nodes {
		urls = append(urls, n.ClientURL())
	}
	writer, readers := openPinnedStores(t, urls)

	loadCtx, stopLoad := context.WithCancel(context.Background())
	var load sync.WaitGroup
	for g := range 4 {
		load.Add(1)
		go func() {
			defer load.Done()
			payload := []byte(strings.Repeat("x", 512))
			for n := 0; loadCtx.Err() == nil; n++ {
				_ = writer.PutResult(loadCtx, "load", fmt.Sprintf("g%d-%d", g, n%64), payload)
			}
		}()
	}
	defer func() { stopLoad(); load.Wait() }()

	const iterations, stepsPerDAG, victim = 150, 8, 1
	var snaps, failed, finals atomic.Int64
	var violations atomic.Int64
	violate := func(format string, args ...any) {
		if violations.Add(1) <= 10 {
			t.Errorf(format, args...)
		}
	}
	for i := range iterations {
		if i == iterations/2 {
			c.ShutdownNode(victim)
			if err := c.RestartNode(victim); err != nil {
				t.Fatal(err)
			}
			if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		dagID := fmt.Sprintf("snap-%d", i)
		ids := make([]string, stepsPerDAG)
		for k := range ids {
			ids[k] = fmt.Sprintf("s%d", k)
		}
		var revs map[string]uint64
		createWithRetry(t, dagID, func(ctx context.Context) error {
			c := workflow.DAGCreate{Meta: workflow.DAGMeta{ID: dagID, Status: workflow.DAGStatusRunning, CreatedAt: time.Now().UTC()}}
			for _, id := range ids {
				c.Steps = append(c.Steps, workflow.StepRecord{DAGID: dagID, StepID: id, FnName: "f", Status: workflow.StatusPending})
			}
			var err error
			revs, err = writer.CreateDAG(ctx, c)
			return err
		})
		if revs == nil {
			t.Fatalf("%s: create landed on a retry; its revisions are unknown", dagID)
		}

		stop := make(chan struct{})
		var readersWG sync.WaitGroup
		for r, rs := range readers {
			readersWG.Add(1)
			go func() {
				defer readersWG.Done()
				wf := &workflow.Workflow{Store: rs}
				for last := false; !last; {
					select {
					case <-stop:
						last = true // one more read after the meta is final
					default:
					}
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					snap, err := workflow.Snapshot(ctx, wf, dagID)
					cancel()
					snaps.Add(1)
					switch {
					case errors.Is(err, workflow.ErrDAGNotFound):
						violate("%s, reader on node %d: ErrDAGNotFound for a committed DAG", dagID, r)
						continue
					case err != nil:
						if failed.Add(1) <= 5 {
							t.Logf("%s, reader on node %d: %v", dagID, r, err)
						}
						continue
					case len(snap.Steps) != stepsPerDAG:
						violate("%s, reader on node %d: %d of %d steps with a nil error", dagID, r, len(snap.Steps), stepsPerDAG)
					}
					if snap.Meta.Status == workflow.DAGStatusDone {
						finals.Add(1)
						for _, st := range snap.Steps {
							if !st.IsTerminal() {
								violate("%s, reader on node %d: meta done with step %s %s", dagID, r, st.StepID, st.Status)
							}
						}
					}
				}
			}()
		}

		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := workflow.StepRecord{DAGID: dagID, StepID: id, FnName: "f", Status: workflow.StatusRunning}
				rev := writeStep(t, writer, dagID, id, workflow.StatusRunning, func(ctx context.Context) (uint64, error) {
					return writer.PutStep(ctx, dagID, id, rec, revs[id])
				})
				rec.Status = workflow.StatusDone
				writeStep(t, writer, dagID, id, workflow.StatusDone, func(ctx context.Context) (uint64, error) {
					return writer.CompleteStep(ctx, dagID, id, rec, rev, []byte(`1`))
				})
			}()
		}
		wg.Wait()
		writeStep(t, writer, dagID, "", workflow.StatusDone, func(ctx context.Context) (uint64, error) {
			_, rev, err := writer.GetMetaLatest(ctx, dagID)
			if err != nil {
				return 0, err
			}
			return 0, writer.PutMeta(ctx, dagID, workflow.DAGMeta{ID: dagID, Status: workflow.DAGStatusDone}, rev)
		})
		close(stop)
		readersWG.Wait()
	}
	t.Logf("%d snapshots, %d failed with an error, %d saw the final meta, %d violations",
		snaps.Load(), failed.Load(), finals.Load(), violations.Load())
	if failed.Load() > snaps.Load()/10 {
		t.Errorf("%d of %d snapshots failed with an error", failed.Load(), snaps.Load())
	}
	if finals.Load() == 0 {
		t.Error("no snapshot saw a final meta: the consistency check never ran")
	}
}

// writeStep runs one CAS write until it lands, through failover windows.
// stepID "" is the meta write, which re-reads its revision on every attempt.
// A step write that gets ErrStaleRevision after an attempt whose reply was
// lost checks from the store whether that attempt landed.
func writeStep(t *testing.T, s *workflow.NatsStore, dagID, stepID string, want workflow.StepStatus, write func(ctx context.Context) (uint64, error)) uint64 {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	retried := false
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		rev, err := write(ctx)
		cancel()
		switch {
		case err == nil:
			return rev
		case stepID != "" && retried && errors.Is(err, workflow.ErrStaleRevision):
			for time.Now().Before(deadline) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				rec, rev, gerr := s.GetStep(ctx, dagID, stepID)
				cancel()
				if gerr == nil && rec.Status == want {
					return rev
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("%s/%s: stale revision and the step never reached %s", dagID, stepID, want)
		case time.Now().After(deadline):
			t.Fatalf("%s/%s: %v", dagID, stepID, err)
		}
		retried = true
		time.Sleep(100 * time.Millisecond)
	}
}

// watchOnly hides NatsStore's SnapshotDAG, so Snapshot reads through
// WatchDAG + ListSignals: the issue's watch-based design.
type watchOnly struct{ workflow.StateStore }

// BenchmarkSnapshotCluster compares the reads of a 49-step DAG at R=3:
// ListPath (DAGInfo + ListSignals before #44), Snapshot (one batch direct
// get) and Watch (an ordered consumer per read).
func BenchmarkSnapshotCluster(b *testing.B) {
	c := startClusterWithRetry(b)
	b.Cleanup(c.Shutdown)
	var urls []string
	for _, n := range c.Nodes {
		urls = append(urls, n.ClientURL())
	}
	writer, _ := openPinnedStores(b, urls)
	ctx := context.Background()
	create := workflow.DAGCreate{Meta: workflow.DAGMeta{ID: "bench", Status: workflow.DAGStatusRunning}}
	for i := range 49 {
		create.Steps = append(create.Steps, workflow.StepRecord{DAGID: "bench", StepID: fmt.Sprintf("s%02d", i), Status: workflow.StatusPending})
	}
	if _, err := writer.CreateDAG(ctx, create); err != nil {
		b.Fatal(err)
	}
	b.Run("ListPath", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := writer.GetMeta(ctx, "bench"); err != nil {
				b.Fatal(err)
			}
			if steps, err := writer.ListSteps(ctx, "bench"); err != nil || len(steps) != 49 {
				b.Fatal(len(steps), err)
			}
			if _, err := writer.ListSignals(ctx, "bench"); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, v := range []struct {
		name  string
		store workflow.StateStore
	}{{"Snapshot", writer}, {"Watch", watchOnly{writer}}} {
		b.Run(v.name, func(b *testing.B) {
			wf := &workflow.Workflow{Store: v.store}
			for b.Loop() {
				if snap, err := workflow.Snapshot(ctx, wf, "bench"); err != nil || len(snap.Steps) != 49 {
					b.Fatal(len(snap.Steps), err)
				}
			}
		})
	}
}

// TestSnapshotReadAfterCreate reads a DAG from every node the moment its
// create commits, under heavy background writes and a follower restart, so
// a reader's local replica is often behind the commit. Snapshot must never
// report such a DAG as missing: it confirms with the stream leader and
// retries until a replica has the DAG.
func TestSnapshotReadAfterCreate(t *testing.T) {
	c := startClusterWithRetry(t)
	t.Cleanup(c.Shutdown)
	var urls []string
	for _, n := range c.Nodes {
		urls = append(urls, n.ClientURL())
	}
	writer, readers := openPinnedStores(t, urls)

	loadCtx, stopLoad := context.WithCancel(context.Background())
	var load sync.WaitGroup
	for g := range 16 {
		load.Add(1)
		go func() {
			defer load.Done()
			payload := []byte(strings.Repeat("x", 16<<10))
			for n := 0; loadCtx.Err() == nil; n++ {
				_ = writer.PutResult(loadCtx, "load", fmt.Sprintf("g%d-%d", g, n%64), payload)
			}
		}()
	}
	defer func() { stopLoad(); load.Wait() }()

	const iterations, victim = 1500, 1
	var reads, failed, notFound atomic.Int64
	for i := range iterations {
		if i == iterations/2 {
			c.ShutdownNode(victim)
			if err := c.RestartNode(victim); err != nil {
				t.Fatal(err)
			}
			if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		dagID := fmt.Sprintf("rac-%d", i)
		createWithRetry(t, dagID, func(ctx context.Context) error {
			_, err := writer.CreateDAG(ctx, workflow.DAGCreate{
				Meta:  workflow.DAGMeta{ID: dagID, Status: workflow.DAGStatusRunning},
				Steps: []workflow.StepRecord{{DAGID: dagID, StepID: "a", Status: workflow.StatusPending}},
			})
			return err
		})
		var wg sync.WaitGroup
		for r, rs := range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				snap, err := workflow.Snapshot(ctx, &workflow.Workflow{Store: rs}, dagID)
				reads.Add(1)
				switch {
				case errors.Is(err, workflow.ErrDAGNotFound):
					if notFound.Add(1) <= 10 {
						t.Errorf("%s, reader on node %d: ErrDAGNotFound right after the create committed", dagID, r)
					}
				case err != nil:
					if failed.Add(1) <= 5 {
						t.Logf("%s, reader on node %d: %v", dagID, r, err)
					}
				case len(snap.Steps) != 1:
					t.Errorf("%s, reader on node %d: %d steps, want 1", dagID, r, len(snap.Steps))
				}
			}()
		}
		wg.Wait()
	}
	t.Logf("%d reads: %d failed with an error, %d ErrDAGNotFound", reads.Load(), failed.Load(), notFound.Load())
	if failed.Load() > reads.Load()/10 {
		t.Errorf("%d of %d reads failed with an error", failed.Load(), reads.Load())
	}
}
