// Example 23: exit handlers — a "finally" step that runs exactly once after
// the rest of the DAG has ended, however it ended: done, failed or canceled.
//
// A rolling upgrade puts the system it upgrades into upgrade mode. If the run
// stops early, that system must get an abort command, or it refuses the next
// upgrade until someone recovers it by hand. The abort is an exit handler:
//
//	d.StepOpts("abort-if-needed", AbortUpgrade,
//		[]workflow.StepOption{workflow.ExitHandler()}, workflow.ExitOutcomeRef(), cluster)
//
// The scheduler dispatches it once every other step is terminal, with the
// decided outcome as its first argument. While it runs the DAG is
// "finalizing" (the outcome is in DAGMeta.Outcome); it then ends with that
// outcome. Cancel decides the outcome "canceled", cancels the pending steps
// and leaves the exit handler to run after the steps that were running end.
//
// Run 1 upgrades every node: the exit handler sees "done" and has nothing to
// undo. Run 2 is canceled while node-2 upgrades: node-2 finishes, node-3
// never starts, and the exit handler sends the abort.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
	"github.com/f1bonacc1/ebind/workflow"
)

// inNode2 is closed when node-2's upgrade starts; release lets it finish.
var (
	mu      sync.Mutex
	inNode2 chan struct{}
	release chan struct{}
)

func EnterUpgradeMode(_ context.Context, cluster string) error {
	log.Printf("  %s: upgrade mode on", cluster)
	return nil
}

func UpgradeNode(ctx context.Context, node string) (string, error) {
	if node == "node-2" {
		mu.Lock()
		started, wait := inNode2, release
		mu.Unlock()
		close(started)
		select {
		case <-wait:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	log.Printf("  %s upgraded", node)
	return node, nil
}

func LeaveUpgradeMode(_ context.Context, cluster string) error {
	log.Printf("  %s: upgrade mode off", cluster)
	return nil
}

// AbortUpgrade is the exit handler. out.Status is done, failed or canceled.
func AbortUpgrade(_ context.Context, out workflow.ExitOutcome, cluster string) (string, error) {
	if out.Status == workflow.DAGStatusDone {
		log.Printf("  exit handler: outcome %s, nothing to undo on %s", out.Status, cluster)
		return "noop", nil
	}
	log.Printf("  exit handler: outcome %s, sending abort to %s", out.Status, cluster)
	return "aborted", nil
}

func upgradeDAG(cluster string) *workflow.DAG {
	d := workflow.New()
	on := d.Step("enter", EnterUpgradeMode, cluster)
	prev := on
	for _, n := range []string{"node-1", "node-2", "node-3"} {
		prev = d.StepOpts("upgrade-"+n, UpgradeNode, []workflow.StepOption{workflow.After(prev)}, n)
	}
	d.StepOpts("leave", LeaveUpgradeMode, []workflow.StepOption{workflow.After(prev)}, cluster)
	d.StepOpts("abort-if-needed", AbortUpgrade, []workflow.StepOption{workflow.ExitHandler()},
		workflow.ExitOutcomeRef(), cluster)
	return d
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	storeDir, _ := os.MkdirTemp("", "ebind-exit-*")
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
	task.MustRegister(reg, EnterUpgradeMode)
	task.MustRegister(reg, UpgradeNode)
	task.MustRegister(reg, LeaveUpgradeMode)
	task.MustRegister(reg, AbortUpgrade)

	w, err := worker.New(nc, reg, worker.Options{
		Concurrency: 4,
		StepHook:    wf.Hook(),
		Middleware:  []worker.Middleware{wf.ContextMiddleware()},
	})
	check(err)
	go func() { _ = w.Run(ctx) }()
	go func() { _ = wf.RunScheduler(ctx) }()
	time.Sleep(300 * time.Millisecond)

	// Run 1: every node upgrades.
	reset()
	close(release)
	log.Println("run 1: full upgrade")
	d1 := upgradeDAG("eu-1")
	check(d1.Submit(ctx, wf))
	report(ctx, wf, d1.ID(), waitFinal(ctx, wf, d1.ID()))

	// Run 2: canceled while node-2 upgrades.
	reset()
	log.Println("run 2: cancel during node-2")
	d2 := upgradeDAG("eu-2")
	check(d2.Submit(ctx, wf))
	<-inNode2
	check(workflow.Cancel(ctx, wf, d2.ID()))
	meta, _, err := wf.Store.GetMeta(ctx, d2.ID())
	check(err)
	log.Printf("  after Cancel: status=%s outcome=%s (node-2 still running)", meta.Status, meta.Outcome)
	close(release)
	report(ctx, wf, d2.ID(), waitFinal(ctx, wf, d2.ID()))
}

func reset() {
	mu.Lock()
	inNode2, release = make(chan struct{}), make(chan struct{})
	mu.Unlock()
}

func waitFinal(ctx context.Context, wf *workflow.Workflow, dagID string) workflow.DAGStatus {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		meta, _, err := wf.Store.GetMeta(ctx, dagID)
		check(err)
		switch meta.Status {
		case workflow.DAGStatusDone, workflow.DAGStatusFailed, workflow.DAGStatusCanceled:
			return meta.Status
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.Fatalf("DAG %s did not end", dagID)
	return ""
}

func report(ctx context.Context, wf *workflow.Workflow, dagID string, final workflow.DAGStatus) {
	out, err := workflow.AwaitByID[string](ctx, wf, dagID, "abort-if-needed")
	check(err)
	_, steps, err := workflow.DAGInfo(ctx, wf, dagID)
	check(err)
	byID := map[string]workflow.StepStatus{}
	for _, s := range steps {
		byID[s.StepID] = s.Status
	}
	fmt.Printf("  final=%s exit-handler=%q node-2=%s node-3=%s leave=%s\n",
		final, out, byID["upgrade-node-2"], byID["upgrade-node-3"], byID["leave"])
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
