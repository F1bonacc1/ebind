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

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// countEnq counts enqueued tasks; this test checks what Submit commits, not
// what runs.
type countEnq struct{ n atomic.Int64 }

func (e *countEnq) Enqueue(context.Context, task.Task) error { e.n.Add(1); return nil }

// kvStreamLeader returns the index of the node leading the workflow KV
// bucket's stream, or 0 if it cannot tell.
func kvStreamLeader(c *embed.Cluster, js jetstream.JetStream) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := js.Stream(ctx, "KV_ebind-dags")
	if err != nil {
		return 0
	}
	info, err := s.Info(ctx)
	if err != nil || info.Cluster == nil {
		return 0
	}
	for i, n := range c.Nodes {
		if n.Server().Name() == info.Cluster.Leader {
			return i
		}
	}
	return 0
}

// TestAtomicSubmitSurvivesLeaderKill submits large DAGs (900 steps, one
// atomic batch each) while the KV stream leader is killed and restarted.
// Every DAG must end up either complete (meta and all 900 steps) or absent:
// never a meta with part of its steps, which is what Submit's old
// meta-then-steps writes left behind.
func TestAtomicSubmitSurvivesLeaderKill(t *testing.T) {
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

	const steps, submitters, perSubmitter = 900, 4, 12
	var (
		mu        sync.Mutex
		attempted []string
		outcomes  = map[string]int{}
	)
	record := func(id, outcome string) {
		mu.Lock()
		defer mu.Unlock()
		attempted = append(attempted, id)
		outcomes[outcome]++
	}

	killAt := make(chan struct{})
	var wg sync.WaitGroup
	for g := range submitters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perSubmitter {
				if g == 0 && i == perSubmitter/3 {
					close(killAt)
				}
				d := workflow.New(workflow.WithDAGID(fmt.Sprintf("big-%d-%d", g, i)))
				for k := range steps {
					_ = d.Step(fmt.Sprintf("s%03d", k), eInc, k)
				}
				outcome := "ok"
				// Retry the same *DAG only after an unknown outcome: that
				// retry must converge on one DAG, never two or half of one.
				for attempt := 0; ; attempt++ {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					err := d.Submit(ctx, wf)
					cancel()
					if err == nil {
						if attempt > 0 {
							outcome = "ok after uncertain"
						}
						break
					}
					if errors.Is(err, workflow.ErrSubmitUncertain) && attempt < 20 {
						time.Sleep(200 * time.Millisecond)
						continue
					}
					outcome = "error"
					if errors.Is(err, workflow.ErrSubmitUncertain) {
						outcome = "still uncertain"
					}
					t.Logf("submit %s: %v", d.ID(), err)
					break
				}
				record(d.ID(), outcome)
			}
		}()
	}

	<-killAt
	victim := kvStreamLeader(c, js)
	t.Logf("killing KV stream leader, node %d", victim)
	c.ShutdownNode(victim)
	time.Sleep(2 * time.Second)
	if err := c.RestartNode(victim); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	t.Logf("submit outcomes: %v", outcomes)

	var complete, absent int
	for _, id := range attempted {
		var meta *workflow.DAGMeta
		var got []workflow.StepRecord
		setupRetry(t, "read "+id, func(ctx context.Context) error {
			m, _, err := store.GetMetaLatest(ctx, id)
			switch {
			case errors.Is(err, workflow.ErrDAGNotFound):
				meta = nil
			case err != nil:
				return err
			default:
				meta = &m
			}
			got, err = store.ListSteps(ctx, id)
			return err
		})
		switch {
		case meta == nil && len(got) == 0:
			absent++
		case meta != nil && len(got) == steps:
			complete++
		default:
			t.Errorf("DAG %s is partial: meta present = %v, %d of %d steps", id, meta != nil, len(got), steps)
		}
	}
	t.Logf("%d DAGs complete, %d absent", complete, absent)
	if outcomes["ok"]+outcomes["ok after uncertain"] != complete {
		t.Errorf("%d Submits returned nil but %d DAGs are complete", outcomes["ok"]+outcomes["ok after uncertain"], complete)
	}
	if complete == 0 {
		t.Error("no DAG committed: the test exercised nothing")
	}
}
