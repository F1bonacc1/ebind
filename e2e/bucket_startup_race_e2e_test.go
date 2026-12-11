//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/workflow"
)

// TestBucketStartupRace starts every process of a deployment at once against
// a 3-node cluster with no KV bucket yet: each calls NewNatsStore(R=3)
// concurrently, three per node. NewNatsStore is open-or-create followed by a
// read-modify-write of the stream config (replicas + allow_atomic), so the
// racers interleave; they all ask for the same config, so it must converge.
//
// Every racer must end with a store, the bucket must end at R=3 with atomic
// publish on, and every store must commit a CreateDAG right away. Racers
// retry transient errors the way a starting process would (R=3 asset
// creation can time out while raft groups are placed); first-attempt errors
// are logged so a race that errors shows up even when retries absorb it.
// Several rounds, deleting the bucket in between, so each round races a
// fresh create.
func TestBucketStartupRace(t *testing.T) {
	c := startClusterWithRetry(t)
	t.Cleanup(c.Shutdown)

	const racersPerNode, rounds = 3, 5
	var conns []*nats.Conn
	for i, n := range c.Nodes {
		for range racersPerNode {
			nc, err := nats.Connect(n.ClientURL(), nats.ReconnectWait(100*time.Millisecond), nats.MaxReconnects(-1))
			if err != nil {
				t.Fatalf("connect to node %d: %v", i, err)
			}
			t.Cleanup(nc.Close)
			conns = append(conns, nc)
		}
	}
	admin, err := jetstream.New(conns[0])
	if err != nil {
		t.Fatal(err)
	}

	for round := range rounds {
		if round > 0 {
			setupRetry(t, "delete bucket", func(ctx context.Context) error {
				err := admin.DeleteKeyValue(ctx, "ebind-dags")
				if errors.Is(err, jetstream.ErrBucketNotFound) {
					return nil
				}
				return err
			})
		}

		stores := make([]*workflow.NatsStore, len(conns))
		var (
			mu          sync.Mutex
			firstErrs   []string
			start       = make(chan struct{})
			wg          sync.WaitGroup
			retryFailed []string
		)
		for i, nc := range conns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				js, err := jetstream.New(nc)
				if err != nil {
					t.Error(err)
					return
				}
				<-start
				deadline := time.Now().Add(60 * time.Second)
				for attempt := 0; ; attempt++ {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					s, err := workflow.NewNatsStore(ctx, js, replicas)
					cancel()
					if err == nil {
						stores[i] = s
						return
					}
					mu.Lock()
					if attempt == 0 {
						firstErrs = append(firstErrs, fmt.Sprintf("racer %d: %v", i, err))
					}
					if time.Now().After(deadline) {
						retryFailed = append(retryFailed, fmt.Sprintf("racer %d: %v", i, err))
						mu.Unlock()
						return
					}
					mu.Unlock()
					time.Sleep(200 * time.Millisecond)
				}
			}()
		}
		close(start)
		wg.Wait()
		if len(firstErrs) > 0 {
			t.Logf("round %d: %d of %d racers failed their first attempt: %v", round, len(firstErrs), len(conns), firstErrs)
		}
		if len(retryFailed) > 0 {
			t.Fatalf("round %d: racers never got a store: %v", round, retryFailed)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		st, err := admin.Stream(ctx, "KV_ebind-dags")
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		cfg := st.CachedInfo().Config
		cancel()
		if cfg.Replicas != replicas || !cfg.AllowAtomicPublish {
			t.Fatalf("round %d: bucket stream replicas=%d allow_atomic=%v, want %d/true",
				round, cfg.Replicas, cfg.AllowAtomicPublish, replicas)
		}

		// Every store commits at once: no racer's config write left atomic
		// publish off behind the others.
		for i, s := range stores {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			dagID := fmt.Sprintf("race-%d-%d", round, i)
			_, err := s.CreateDAG(ctx, workflow.DAGCreate{
				Meta:  workflow.DAGMeta{ID: dagID, Status: workflow.DAGStatusRunning},
				Steps: []workflow.StepRecord{{DAGID: dagID, StepID: "a", Status: workflow.StatusPending}},
			})
			cancel()
			if err != nil {
				t.Errorf("round %d: CreateDAG through racer %d's store: %v", round, i, err)
			}
		}
	}
}
