// Example 22: at most one active run per key.
//
// Some workflows must never run twice at the same time: an upgrade of the
// same cluster, a provisioning run, a data import. Submit with
// workflow.ExclusiveKey(key) and ebind claims the key in the same atomic
// commit that creates the DAG. While that DAG is running, pausing or paused,
// every other Submit with the key fails with ErrExclusiveKeyHeld naming the
// holder, on every node of the deployment. Once the holder is done, failed or
// canceled, the next Submit takes the key over.
//
// The key keeps pointing to its last DAG, so LatestForKey finds the current
// or most recent run in one read: no listing, no "active run" ID kept in
// memory on one node. DAG IDs stay UUIDs.
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
	"github.com/f1bonacc1/ebind/workflow"
)

var release = make(chan struct{})

// Upgrade stands in for a long cluster upgrade: it runs until released.
func Upgrade(_ context.Context, cluster string) (string, error) {
	<-release
	return cluster + " upgraded", nil
}

func Quick(_ context.Context, cluster string) (string, error) {
	return cluster + " upgraded", nil
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	storeDir, _ := os.MkdirTemp("", "ebind-exclusive-*")
	defer os.RemoveAll(storeDir)

	node, err := embed.StartNode(embed.NodeConfig{Port: -1, StoreDir: storeDir})
	check(err)
	defer node.Shutdown()

	nc, err := nats.Connect(node.ClientURL())
	check(err)
	defer nc.Close()

	js, _ := jetstream.New(nc)
	check(stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1}))

	wf, err := workflow.NewFromNATS(ctx, nc, 1)
	check(err)

	reg := task.NewRegistry()
	task.MustRegister(reg, Upgrade)
	task.MustRegister(reg, Quick)

	w, err := worker.New(nc, reg, worker.Options{
		Concurrency: 4,
		StepHook:    wf.Hook(),
		Middleware:  []worker.Middleware{wf.ContextMiddleware()},
	})
	check(err)
	go func() { _ = w.Run(ctx) }()
	go func() { _ = wf.RunScheduler(ctx) }()

	// 1. The first upgrade of eu-1 claims the key and runs.
	first := workflow.New()
	firstStep := first.Step("upgrade", Upgrade, "eu-1")
	check(first.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/eu-1")))
	log.Printf("upgrade %s holds key upgrade/eu-1", first.ID())

	// 2. A second upgrade of eu-1 is refused while the first is active.
	second := workflow.New()
	second.Step("upgrade", Quick, "eu-1")
	err = second.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/eu-1"))
	var held *workflow.ExclusiveKeyHeldError
	if !errors.As(err, &held) {
		log.Fatalf("second upgrade of eu-1: got %v, want ErrExclusiveKeyHeld", err)
	}
	log.Printf("second upgrade refused: key %q held by %s (%s)", held.Key, held.DAGID, held.Status)

	// Another key is independent: us-2 upgrades at the same time.
	other := workflow.New()
	otherStep := other.Step("upgrade", Quick, "us-2")
	check(other.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/us-2")))
	waitCtx, waitCancel := context.WithTimeout(ctx, 20*time.Second)
	defer waitCancel()
	out, err := workflow.Await[string](waitCtx, wf, other.ID(), otherStep)
	check(err)
	log.Printf("meanwhile on another key: %s", out)

	// 3. LatestForKey finds the run in progress in one read.
	meta, err := workflow.LatestForKey(ctx, wf, "upgrade/eu-1")
	check(err)
	log.Printf("LatestForKey(upgrade/eu-1) = %s, status %s", meta.ID, meta.Status)

	// 4. Once the first upgrade is done, the same *DAG that was refused can
	// be submitted again: a refused Submit stores nothing.
	close(release)
	out, err = workflow.Await[string](waitCtx, wf, first.ID(), firstStep)
	check(err)
	waitForStatus(ctx, wf, first.ID(), workflow.DAGStatusDone)
	log.Printf("first upgrade: %s", out)

	check(second.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/eu-1")))
	meta, err = workflow.LatestForKey(ctx, wf, "upgrade/eu-1")
	check(err)
	log.Printf("second upgrade took the key over: LatestForKey = %s (was %s)", meta.ID, first.ID())
	if meta.ID != second.ID() {
		log.Fatalf("LatestForKey = %s, want %s", meta.ID, second.ID())
	}
}

func waitForStatus(ctx context.Context, wf *workflow.Workflow, dagID string, want workflow.DAGStatus) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		meta, _, err := workflow.DAGInfo(ctx, wf, dagID)
		if err == nil && meta.Status == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.Fatalf("DAG did not reach status %s in time", want)
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
