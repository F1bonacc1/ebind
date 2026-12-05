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

// submitExclusive submits d with the key, retrying the same *DAG on any
// error but ErrExclusiveKeyHeld (a node kill makes reads and commits time
// out, and a lost commit reply is ErrSubmitUncertain). Retrying one *DAG is
// safe whatever the error: it commits at most once.
func submitExclusive(d *workflow.DAG, wf *workflow.Workflow, key string, opts ...workflow.SubmitOption) error {
	opts = append(opts, workflow.ExclusiveKey(key))
	var err error
	for attempt := 0; attempt < 40; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = d.Submit(ctx, wf, opts...)
		cancel()
		if err == nil || errors.Is(err, workflow.ErrExclusiveKeyHeld) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

func exclusiveDAG(id string) *workflow.DAG {
	d := workflow.New(workflow.WithDAGID(id))
	a := d.Step("a", eInc, 1)
	_ = d.Step("b", eInc, a.Ref())
	return d
}

// TestExclusiveKeyHoldsAcrossLeaderKill checks the exclusive key claim on a
// 3-node R=3 cluster across kills of the KV stream leader:
//  1. a paused holder keeps the key while contenders hammer it through a
//     leader kill and restart: none of them wins, none leaves a DAG behind;
//  2. once the holder is canceled, racers take the key over while the old
//     leader is down: exactly one wins, and its claim and DAG survive the
//     node's return, with no loser DAG stored.
func TestExclusiveKeyHoldsAcrossLeaderKill(t *testing.T) {
	c := startClusterWithRetry(t)
	t.Cleanup(c.Shutdown)

	var urls []string
	for _, n := range c.Nodes {
		urls = append(urls, n.ClientURL())
	}
	nc, err := nats.Connect(strings.Join(urls, ","), nats.ReconnectWait(100*time.Millisecond), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	var store *workflow.NatsStore
	setupRetry(t, "store", func(ctx context.Context) error {
		store, err = workflow.NewNatsStore(ctx, js, replicas)
		return err
	})
	wf := workflow.NewWorkflow(store, workflow.NewMemBus(), &countEnq{})
	const key = "e2e/exclusive"

	// Without workers a running DAG would stay non-terminal too; paused
	// makes the intent explicit.
	holder := exclusiveDAG("holder")
	if err := submitExclusive(holder, wf, key, workflow.StartPaused()); err != nil {
		t.Fatalf("holder: %v", err)
	}

	// 1. Contenders through a leader kill.
	var (
		stop      = make(chan struct{})
		refusals  atomic.Int64
		mu        sync.Mutex
		contended []string
		wg        sync.WaitGroup
	)
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				d := exclusiveDAG(fmt.Sprintf("contender-%d-%d", g, i))
				mu.Lock()
				contended = append(contended, d.ID())
				mu.Unlock()
				err := submitExclusive(d, wf, key)
				var held *workflow.ExclusiveKeyHeldError
				switch {
				case err == nil:
					t.Errorf("contender %s won the key while %s holds it", d.ID(), holder.ID())
				case errors.As(err, &held):
					if held.DAGID != holder.ID() {
						t.Errorf("contender %s refused naming %s, want %s", d.ID(), held.DAGID, holder.ID())
					}
					refusals.Add(1)
				default:
					t.Logf("contender %s gave up: %v", d.ID(), err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	time.Sleep(500 * time.Millisecond)
	victim := kvStreamLeader(c, js)
	t.Logf("phase 1: killing KV stream leader, node %d", victim)
	c.ShutdownNode(victim)
	time.Sleep(3 * time.Second)
	if err := c.RestartNode(victim); err != nil {
		t.Fatal(err)
	}
	if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	close(stop)
	wg.Wait()
	t.Logf("phase 1: %d refusals over %d contenders", refusals.Load(), len(contended))
	if refusals.Load() == 0 {
		t.Fatal("no contender was refused: phase 1 exercised nothing")
	}
	assertLatestE2E(t, wf, key, holder.ID())
	for _, id := range contended {
		assertNoDAG(t, store, id)
	}

	// 2. Takeover race with the leader down.
	setupRetry(t, "cancel holder", func(ctx context.Context) error {
		return workflow.Cancel(ctx, wf, holder.ID())
	})
	victim = kvStreamLeader(c, js)
	t.Logf("phase 2: killing KV stream leader, node %d", victim)
	c.ShutdownNode(victim)

	const racers = 12
	type res struct {
		id  string
		err error
	}
	out := make(chan res, racers)
	var start sync.WaitGroup
	start.Add(1)
	for i := range racers {
		d := exclusiveDAG(fmt.Sprintf("racer-%d", i))
		go func() {
			start.Wait()
			out <- res{d.ID(), submitExclusive(d, wf, key)}
		}()
	}
	start.Done()
	var winner string
	var ids []string
	for range racers {
		r := <-out
		ids = append(ids, r.id)
		switch {
		case r.err == nil:
			if winner != "" {
				t.Fatalf("two racers won: %s and %s", winner, r.id)
			}
			winner = r.id
		case errors.Is(r.err, workflow.ErrExclusiveKeyHeld):
		default:
			t.Errorf("racer %s: %v", r.id, r.err)
		}
	}
	if winner == "" {
		t.Fatal("no racer won the key after the holder was canceled")
	}

	if err := c.RestartNode(victim); err != nil {
		t.Fatal(err)
	}
	if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	assertLatestE2E(t, wf, key, winner)
	for _, id := range ids {
		if id != winner {
			assertNoDAG(t, store, id)
		}
	}
	// The winner still holds the key after the node's return.
	err = submitExclusive(exclusiveDAG("late"), wf, key)
	var held *workflow.ExclusiveKeyHeldError
	if !errors.As(err, &held) || held.DAGID != winner {
		t.Fatalf("late Submit = %v, want the key held by %s", err, winner)
	}
}

func assertLatestE2E(t *testing.T, wf *workflow.Workflow, key, want string) {
	t.Helper()
	var got workflow.DAGMeta
	setupRetry(t, "LatestForKey", func(ctx context.Context) error {
		var err error
		got, err = workflow.LatestForKey(ctx, wf, key)
		return err
	})
	if got.ID != want {
		t.Fatalf("LatestForKey(%q) = %s, want %s", key, got.ID, want)
	}
}

func assertNoDAG(t *testing.T, store *workflow.NatsStore, id string) {
	t.Helper()
	var found bool
	setupRetry(t, "read "+id, func(ctx context.Context) error {
		_, _, err := store.GetMetaLatest(ctx, id)
		if errors.Is(err, workflow.ErrDAGNotFound) {
			found = false
			return nil
		}
		found = err == nil
		return err
	})
	if found {
		t.Errorf("DAG %s exists, but its Submit never got the key", id)
	}
}
