package worker_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/client"
	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
)

var startupRuns atomic.Int32

// startupProbe counts its runs and holds until its context ends.
func startupProbe(ctx context.Context) error {
	startupRuns.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

// TestWorker_RunStartupFailure_TakesNoTask: a Run whose startup fails must
// not have taken any task. Before the fix, Run started the general pull loop
// and then subscribed the claims one by one; when a later claim failed, Run
// returned and canceled the handlers the earlier loops had already started.
// Their tasks were Nak'ed (a retry spent, the handler killed mid-work) and
// redelivered: the nightly lease e2e saw one task run twice on one worker
// when a node kill timed out a claim subscription during Run's startup.
//
// The claim "bad" can't get a consumer: another durable already filters its
// subject, and EBIND_TASKS is a WorkQueue stream (no overlapping filters).
// Thirty good claims put it, in Run's map-order subscription, after a few
// successful subscriptions most of the time, which before the fix gave the
// general loop time to take the waiting tasks.
func TestWorker_RunStartupFailure_TakesNoTask(t *testing.T) {
	startupRuns.Store(0)
	node, err := embed.StartNode(embed.NodeConfig{ServerName: "startup-" + t.Name(), Port: -1, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Shutdown)
	nc, err := nats.Connect(node.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	ts, err := js.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.CreateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       "squatter",
		FilterSubject: stream.TargetedTaskFilter("bad"),
		AckPolicy:     jetstream.AckExplicitPolicy,
	}); err != nil {
		t.Fatal(err)
	}

	cli, err := client.New(ctx, nc, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)
	for range 8 {
		if _, err := client.Enqueue(cli, startupProbe); err != nil {
			t.Fatal(err)
		}
	}

	claims := []string{"bad"}
	for i := range 30 {
		claims = append(claims, fmt.Sprintf("good-%d", i))
	}
	reg := task.NewRegistry()
	task.MustRegister(reg, startupProbe)
	const durable = "startup-general"
	w, err := worker.New(nc, reg, worker.Options{
		Durable:       durable,
		WorkerID:      "w",
		Concurrency:   4,
		Claims:        worker.StaticClaims(claims),
		ShutdownGrace: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = w.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "claim subs") {
		t.Fatalf("Run = %v, want a claim subscription error", err)
	}
	if n := startupRuns.Load(); n != 0 {
		t.Errorf("handler ran %d times during a failed startup; want 0", n)
	}
	cons, err := ts.Consumer(ctx, durable)
	if err != nil {
		t.Fatal(err)
	}
	info, err := cons.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Delivered.Stream != 0 || info.NumRedelivered != 0 {
		t.Errorf("general durable delivered up to stream seq %d (%d redelivered) during a failed startup; want nothing delivered",
			info.Delivered.Stream, info.NumRedelivered)
	}
}
