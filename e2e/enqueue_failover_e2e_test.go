//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/client"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
)

// TestEnqueueAcrossLeaderKill enqueues without any retry of its own while the
// task stream's leader is killed and restarted. Every call must succeed (the
// client retries under one task ID) and every task must be stored once, also
// when the caller enqueues the same EnqueueOptions.ID again. No
// worker runs, so all stored copies stay countable.
func TestEnqueueAcrossLeaderKill(t *testing.T) {
	c := startClusterWithRetry(t)
	t.Cleanup(c.Shutdown)
	var urls []string
	for _, n := range c.Nodes {
		urls = append(urls, n.ClientURL())
	}
	nc, err := nats.Connect(strings.Join(urls, ","),
		nats.ReconnectWait(100*time.Millisecond), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	setupRetry(t, "ensure streams", func(ctx context.Context) error {
		return stream.EnsureStreams(ctx, js, stream.Config{Replicas: replicas})
	})
	var cli *client.Client
	setupRetry(t, "task client", func(ctx context.Context) error {
		var err error
		cli, err = client.New(ctx, nc, client.Options{})
		return err
	})
	t.Cleanup(cli.Close)

	const producers, kills = 8, 3
	var (
		mu      sync.Mutex
		acked   = map[string]bool{}
		failed  int
		slowest time.Duration
		wg      sync.WaitGroup
	)
	// Odd producers choose the ID and enqueue it twice, as a caller retrying
	// after an unknown outcome does.
	enqueue := func(p, i int) (string, error) {
		if p%2 == 0 {
			return client.EnqueueAsync(cli, eInc, i)
		}
		id := fmt.Sprintf("p%d-%d", p, i)
		for range 2 {
			if _, err := client.EnqueueOpts(cli, eInc, client.EnqueueOptions{ID: id}, i); err != nil {
				return "", err
			}
		}
		return id, nil
	}
	stop := make(chan struct{})
	for p := range producers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
				start := time.Now()
				id, err := enqueue(p, i)
				took := time.Since(start)
				mu.Lock()
				slowest = max(slowest, took)
				if err != nil {
					failed++
					t.Errorf("producer %d, task %d: enqueue failed after %v: %v", p, i, took, err)
				} else {
					acked[id] = true
				}
				mu.Unlock()
			}
		}()
	}

	for k := range kills {
		time.Sleep(time.Second)
		victim := -1
		waitFor(t, 30*time.Second, "task stream has a leader", func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			s, err := js.Stream(ctx, stream.TaskStream)
			if err != nil || s.CachedInfo().Cluster == nil {
				return false
			}
			for i, n := range c.Nodes {
				if s.CachedInfo().Cluster.Leader == n.Server().Name() {
					victim = i
				}
			}
			return victim >= 0
		})
		t.Logf("kill %d: task stream leader, node %d", k, victim)
		c.ShutdownNode(victim)
		time.Sleep(3 * time.Second)
		if err := c.RestartNode(victim); err != nil {
			t.Fatal(err)
		}
		if err := c.WaitNodeHealthy(victim, 60*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()

	copies := map[string]int{}
	next := uint64(0)
	setupRetry(t, "read every stored task", func(ctx context.Context) error {
		s, err := js.Stream(ctx, stream.TaskStream)
		if err != nil {
			return err
		}
		st := s.CachedInfo().State
		for next = max(next, st.FirstSeq); next <= st.LastSeq; next++ {
			m, err := s.GetMsg(ctx, next)
			if err != nil {
				return fmt.Errorf("message %d: %w", next, err)
			}
			var tk task.Task
			if err := json.Unmarshal(m.Data, &tk); err != nil {
				return err
			}
			copies[tk.ID]++
		}
		return nil
	})
	for id := range acked {
		if copies[id] != 1 {
			t.Errorf("task %s was acked and is stored %d times, want 1", id, copies[id])
		}
	}
	if failed == 0 && len(copies) != len(acked) {
		t.Errorf("%d tasks stored, %d enqueued", len(copies), len(acked))
	}
	t.Logf("%d enqueued, %d failed, slowest call %v", len(acked), failed, slowest)
}
