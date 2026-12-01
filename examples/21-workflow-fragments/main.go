// Example 21: fragments, reusable sub-graphs composed at build time.
//
// A fragment is a plain Go function that takes a workflow.Builder, adds its
// steps with fragment-local IDs, and returns the step callers depend on. Pass
// it d.Scope("name") and every step it adds is prefixed "name/"; scopes nest,
// so a fragment can call other fragments. The result is still one DAG: one
// status, one cancel, one pause, one set of labels.
//
// This example:
//  1. tests the fragment's structure without NATS (MemStore + a no-op
//     enqueuer), the way you would in a unit test;
//  2. runs two instances of it on embedded NATS. node-b's scope declares a
//     breakpoint label, armed at submit, so every step of node-b (nested
//     scope included) stops while node-a runs through; each stop is then
//     continued in turn.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
	"github.com/f1bonacc1/ebind/workflow"
)

// --- Handlers: plain functions, registered once on the workers. ---

func PickRegion(context.Context) (string, error) { return "eu-west", nil }

func Allocate(_ context.Context, region, host string) (string, error) {
	return host + "." + region, nil
}

func Install(_ context.Context, vm, pkg string) (string, error) {
	return pkg + " on " + vm, nil
}

func Check(_ context.Context, vm string) (string, error) { return vm + " packages ok", nil }

func Boot(_ context.Context, vm string) (string, error) { return vm + " up", nil }

func Report(_ context.Context, a, b string) (string, error) { return a + "; " + b, nil }

// --- Fragments: reusable sub-graphs. ---

// Provision allocates a VM, installs packages on it (a nested fragment), and
// boots it. It returns the boot step, which callers depend on.
func Provision(b workflow.Builder, region workflow.Ref, host string) *workflow.Step {
	vm := b.Step("alloc", Allocate, region, host)
	pkgs := InstallPackages(b.Scope("pkgs"), vm.Ref())
	return b.StepOpts("boot", Boot, []workflow.StepOption{workflow.After(pkgs)}, vm.Ref())
}

// InstallPackages runs two installs in parallel, then a check.
func InstallPackages(b workflow.Builder, vm workflow.Ref) *workflow.Step {
	base := b.Step("base", Install, vm, "base")
	agent := b.Step("agent", Install, vm, "monitoring-agent")
	return b.StepOpts("check", Check, []workflow.StepOption{workflow.After(base, agent)}, vm)
}

// buildDAG composes the workflow. A DAG submits once, so the example builds
// it twice: once to inspect, once to run.
func buildDAG() (*workflow.DAG, *workflow.Step) {
	d := workflow.New()
	region := d.Step("pick-region", PickRegion)
	a := Provision(d.Scope("node-a"), region.Ref(), "node-a")
	// Scope options apply to every step in the scope, nested ones included,
	// before each step's own. Here: one breakpoint label for all of node-b,
	// and a scope-wide retry policy.
	nodeB := d.Scope("node-b",
		workflow.BreakBefore("node-b"),
		workflow.WithStepRetry(task.RetryPolicy{MaximumAttempts: 3}))
	b := Provision(nodeB, region.Ref(), "node-b")
	report := d.Step("report", Report, a.Ref(), b.Ref())
	return d, report
}

// nopEnqueuer lets Submit run without NATS: it records nothing and runs
// nothing, which is all a structure test needs.
type nopEnqueuer struct{}

func (nopEnqueuer) Enqueue(context.Context, task.Task) error { return nil }

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Test the composition without NATS.
	d, _ := buildDAG()
	twf := workflow.NewWorkflow(workflow.NewMemStore(), workflow.NewMemBus(), nopEnqueuer{})
	check(d.Submit(ctx, twf))
	steps, err := twf.Store.ListSteps(ctx, d.ID())
	check(err)
	sort.Slice(steps, func(i, j int) bool { return steps[i].StepID < steps[j].StepID })
	log.Printf("composed %d steps:", len(steps))
	for _, s := range steps {
		bp := ""
		if len(s.BreakBefore) > 0 {
			bp = "  [break before: " + strings.Join(s.BreakBefore, ",") + "]"
		}
		log.Printf("  %-20s <- %v%s", s.StepID, s.Deps, bp)
	}

	// 2. Run it on embedded NATS.
	storeDir, _ := os.MkdirTemp("", "ebind-frag-*")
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
	for _, fn := range []any{PickRegion, Allocate, Install, Check, Boot, Report} {
		task.MustRegister(reg, fn)
	}
	w, err := worker.New(nc, reg, worker.Options{
		Concurrency: 4,
		StepHook:    wf.Hook(),
		Middleware:  []worker.Middleware{wf.ContextMiddleware()},
	})
	check(err)
	go func() { _ = w.Run(ctx) }()
	go func() { _ = wf.RunScheduler(ctx) }()
	time.Sleep(300 * time.Millisecond)

	d, report := buildDAG()
	check(d.Submit(ctx, wf, workflow.WithActiveBreakpoints("node-b")))
	log.Printf("submitted DAG %s with the node-b label armed", d.ID())

	// node-a is not gated: it runs to completion on its own.
	up, err := workflow.AwaitByID[string](ctx, wf, d.ID(), "node-a/boot")
	check(err)
	log.Printf("node-a/boot: %q", up)

	// Every node-b step declares the label, so each one stops before it runs.
	// Continuing releases what is stopped now; the label stays armed, so the
	// next node-b step stops in turn. A real operator would inspect state
	// between stops (or run `ebctl dag bp continue <dag-id> --before --label node-b`).
	for {
		bp, err := workflow.WaitForBreakpoint(ctx, wf, d.ID(), workflow.BeforeLabel("node-b"))
		if errors.Is(err, workflow.ErrDAGTerminal) {
			break
		}
		check(err)
		n, err := workflow.ResumeBreakpoint(ctx, wf, d.ID(), "node-b")
		check(err)
		log.Printf("stopped before %-18s continued %d step(s)", bp.StepID, n)
	}

	result, err := workflow.Await[string](ctx, wf, d.ID(), report)
	check(err)
	log.Printf("report: %q", result)
	fmt.Println("done")
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
