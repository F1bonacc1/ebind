# ebind

[![CI](https://github.com/F1bonacc1/ebind/actions/workflows/ci.yml/badge.svg)](https://github.com/F1bonacc1/ebind/actions/workflows/ci.yml)
[![CodeQL](https://github.com/F1bonacc1/ebind/actions/workflows/codeql.yml/badge.svg)](https://github.com/F1bonacc1/ebind/actions/workflows/codeql.yml)
[![Coverage](https://codecov.io/gh/F1bonacc1/ebind/branch/main/graph/badge.svg)](https://codecov.io/gh/F1bonacc1/ebind)
[![Go Reference](https://pkg.go.dev/badge/github.com/f1bonacc1/ebind.svg)](https://pkg.go.dev/github.com/f1bonacc1/ebind)
[![Latest release](https://img.shields.io/github/v/release/F1bonacc1/ebind?include_prereleases&sort=semver)](https://github.com/F1bonacc1/ebind/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A Go task queue + DAG workflow engine built on NATS JetStream.

Function-first ergonomics (`Register(reg, MyFunc)`, `Enqueue(c, MyFunc, args...)`, `Await[T](ctx, fut)`) on top of a persistent queue with retries, dead-lettering, and optional DAG orchestration - all driven by a single NATS dependency that can run as an embedded in-process server (including 3-node HA cluster) or against an external JetStream deployment.

> **Pre-1.0.** The API may still change between minor releases. Delivery is at-least-once, so handlers must be idempotent. DAG workflows on an external NATS deployment need nats-server 2.12+ (the embedded server already is). See [Status](#status) for what is done and what is not.

## Why ebind

- **NATS-native.** No Redis, no Postgres. If you already run NATS you already have ebind's dependencies.
- **Single-binary HA.** The `embed` package boots a 3-node JetStream cluster inside your process. One binary per machine, cluster.routes wired automatically.
- **Function-first API.** Pass your function reference, not a string name and a JSON schema. Reflection introspects the signature; runtime arg-type validation happens before publish.
- **Typed responses.** `Await[Profile](ctx, fut)` returns a typed value, not `interface{}`.
- **Durable DAG workflows.** Declare dependencies between steps; state lives in a NATS KV bucket so workflows survive producer restarts. Mandatory/optional steps, per-step retry policies, dynamic step addition from within handlers, step placement across workers, pause/resume/cancel, step breakpoints, human-in-the-loop signals, and exclusive keys (at most one active run per key).

## Install

```sh
go get github.com/f1bonacc1/ebind
```

Requires Go 1.26+. The `embed` package bundles its own NATS server; running against an external deployment requires NATS Server 2.9+ with JetStream enabled.

## Quickstart - standalone task queue

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/nats-io/nats.go"
    "github.com/nats-io/nats.go/jetstream"

    "github.com/f1bonacc1/ebind/client"
    "github.com/f1bonacc1/ebind/embed"
    "github.com/f1bonacc1/ebind/stream"
    "github.com/f1bonacc1/ebind/task"
    "github.com/f1bonacc1/ebind/worker"
)

// Any Go function with (context.Context, ...args) (T, error) or (context.Context, ...args) error.
func SendEmail(ctx context.Context, to, subject, body string) (string, error) {
    // ... actually send ...
    return "msg-id-42", nil
}

func main() {
    ctx := context.Background()

    // 1. Start an embedded NATS JetStream (dev). In prod, point at an external cluster
    //    or use embed.StartCluster(embed.ClusterConfig{Size: 3, ...}) for in-process HA.
    node, _ := embed.StartNode(embed.NodeConfig{Port: -1, StoreDir: "/tmp/ebind-demo"})
    defer node.Shutdown()
    nc, _ := nats.Connect(node.ClientURL())

    // 2. Create the ebind streams (TASKS, RESP, DLQ).
    js, _ := jetstream.New(nc)
    _ = stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1})

    // 3. Register handlers + start worker.
    reg := task.NewRegistry()
    task.MustRegister(reg, SendEmail)

    w, _ := worker.New(nc, reg, worker.Options{Concurrency: 16})
    go w.Run(ctx)

    // 4. Enqueue from anywhere in the cluster - producer and worker can be different binaries.
    c, _ := client.New(ctx, nc, client.Options{})
    defer c.Close()

    fut, _ := client.Enqueue(c, SendEmail, "alice@example.com", "hello", "world")
    msgID, err := client.Await[string](ctx, fut)
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println("sent:", msgID)
}
```

Don't need the result? `client.EnqueueAsync(c, SendEmail, ...)` is fire-and-forget: it publishes the task and returns just the task ID, with no response consumer involved.

Run the bundled end-to-end demo:

```sh
make demo
```

## Quickstart - DAG workflow

```go
import (
    "github.com/f1bonacc1/ebind/task"
    "github.com/f1bonacc1/ebind/workflow"
)

// Handlers are plain functions.
func FetchUser(ctx context.Context, id string) (User, error)        { /* ... */ }
func Enrich(ctx context.Context, id string) (Enriched, error)       { /* ... */ }
func Combine(ctx context.Context, u User, e Enriched) (Profile, error)

// In main(): after EnsureStreams + worker started, wire the workflow layer.
wf, _ := workflow.NewFromNATS(ctx, nc, 1 /* replicas */)
task.MustRegister(reg, FetchUser)
task.MustRegister(reg, Enrich)
task.MustRegister(reg, Combine)

// Attach the hook + middleware so the worker talks to the workflow layer.
w, _ := worker.New(nc, reg, worker.Options{
    StepHook:   wf.Hook(),
    Middleware: []worker.Middleware{wf.ContextMiddleware()},
})
go w.Run(ctx)
go wf.RunScheduler(ctx)

// Build + submit a DAG.
dag := workflow.New()
a := dag.Step("fetch",    FetchUser, userID)
b := dag.StepOpts("enrich", Enrich, []workflow.StepOption{workflow.Optional()}, userID)
c := dag.Step("combine",  Combine, a.Ref(), b.RefOrDefault(Enriched{}))

_ = dag.Submit(ctx, wf)
profile, err := workflow.Await[Profile](ctx, wf, dag.ID(), c)
```

Key behaviors:

- `a.Ref()` - `combine` runs only if `fetch` succeeds; cascade-skips otherwise.
- `b.RefOrDefault(v)` - `combine` runs with `v` substituted if `enrich` fails or is skipped.
- `workflow.After(steps...)` / `workflow.AfterAny(steps...)` - temporal-only ordering when the handler doesn't consume upstream output: `After` cascade-skips on upstream failure, `AfterAny` runs regardless (best-effort/cleanup steps).
- `workflow.Optional()` - `enrich`'s failure does not fail the DAG.
- `workflow.WithRetry(policy)` - per-DAG default retry, also applied to steps added dynamically via `FromContext`; `workflow.WithStepRetry(policy)` overrides per-step. Steps with neither use the worker's `DefaultRetryPolicy`.
- `workflow.WithLabels("billing", "nightly")` - immutable topic tags for querying workflow history (see below).
- `workflow.WithInput(req)` - store the request that created the DAG with it, immutable, readable by DAG ID and from every step (see below).
- From inside a handler, `workflow.FromContext(ctx).Step(...)` adds more steps dynamically.
- `workflow.Pause` / `workflow.Resume` - graceful whole-DAG pause: in-flight steps drain, pending steps are fenced.
- Status reads can lag on a replicated cluster: `Store.GetStep`, `Store.GetMeta` and `workflow.DAGInfo` may be answered by a replica a few milliseconds behind, even right after your own write or an `Await`. Use `Store.GetStepLatest` / `Store.GetMetaLatest` when you must see the latest record. `Pause`, `Resume`, `Cancel` and `Signal` already do. A custom `StateStore` must implement `GetStepLatest`; if its reads are always current, return `GetStep`.
- `dag.Submit(ctx, wf, workflow.StartPaused())` - submit a DAG paused, every step held, so nothing runs until `Resume` (or `ebctl dag resume`). Unlike `Pause` right after `Submit`, which races the already-enqueued roots, nothing can start in between.
- `wf.UseSubmitHook(func(ctx, meta workflow.DAGMeta) ([]workflow.SubmitOption, error))` - decide submit options for every DAG in one place, e.g. start DAGs labeled `debug` paused with breakpoints armed, without touching each `Submit` call site. The hook sees the DAG's ID and labels before anything is persisted; its options are added after the caller's; an error fails the `Submit` with nothing stored, and the same DAG can be submitted again.
- `dag.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/eu-1"))` - at most one active DAG per key, across every node (see below).
- `workflow.Cancel` - durable cancel (also `ebctl dag cancel`): pending steps flip to canceled immediately; running steps may finish but schedule no follow-on work. A DAG with exit handlers stays `finalizing` until they have run.
- `workflow.ExitHandler()` - a "finally" step that runs exactly once after the rest of the DAG ends, however it ended, including after `Cancel` (see below).
- `workflow.OnTarget("gpu")` and friends - pin steps to specific workers (see below).
- `workflow.SignalRef("approval")` / `workflow.WaitForSignal(...)` - gate a step on an external event; `workflow.Signal` delivers it with a payload (see below).
- `workflow.BreakBefore("label")` / `workflow.BreakAfter("label")` - per-step breakpoints (see below).
- `d.Scope("node-a")` - compose a DAG from reusable sub-graphs (fragments) at build time (see below).
- Step IDs are checked by `Submit` before anything is stored: `[-/_=.a-zA-Z0-9]`, no leading, trailing or doubled `.`, and not `meta` or ending in `.meta` (`ErrInvalidStepID`).

### Exclusive keys - one active run per key

Some workflows must never run twice at once: an upgrade of the same cluster, a provisioning run, a data import. Pass `ExclusiveKey` to `Submit`:

```go
err := dag.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/eu-1"))
var held *workflow.ExclusiveKeyHeldError // errors.Is(err, workflow.ErrExclusiveKeyHeld)
if errors.As(err, &held) {
    log.Printf("upgrade already running: %s (%s)", held.DAGID, held.Status)
}

meta, err := workflow.LatestForKey(ctx, wf, "upgrade/eu-1") // current or most recent run
```

- **Atomic.** The key is claimed in the same atomic commit that creates the DAG (a CAS on a key record in the workflow bucket), so a DAG and its claim exist together or not at all, and of several concurrent `Submit`s exactly one wins, on any node.
- **Held while active.** A `Submit` fails with `ErrExclusiveKeyHeld`, naming the holder, while the key's DAG is running, pausing or paused (`StartPaused` included). It takes the key over once that DAG is done, failed or canceled, or no longer exists. Nothing is stored on refusal: the same `*DAG` can be submitted again later.
- **`LatestForKey`** returns the run holding the key, or the last one that did: the key keeps pointing to its last DAG. `DeleteDAG` of that DAG removes the key record.
- Keys are arbitrary non-empty text. A DAG may claim several; a `Submit` that finds any of them held claims none. Add the option from a submit hook to make a workflow type exclusive in one place, or share a key (`exclusive-cluster-op`) across workflow types for "one of these at a time".

See [`examples/22-workflow-exclusive-key`](./examples/22-workflow-exclusive-key).

### Exit handlers - a crash-safe "finally"

Clean-up, compensation, releasing an external lock or notifying another system must happen once when a DAG ends, whether it ended done, failed or canceled. Mark that step `ExitHandler()`; it can take the outcome as an argument:

```go
d.StepOpts("abort-if-needed", AbortUpgrade,
    []workflow.StepOption{workflow.ExitHandler()}, workflow.ExitOutcomeRef(), cluster)

func AbortUpgrade(ctx context.Context, out workflow.ExitOutcome, cluster string) error {
    if out.Status == workflow.DAGStatusDone {
        return nil
    }
    return sendAbort(ctx, cluster) // out.Status is failed or canceled
}
```

- **When.** Once every other step is terminal, the scheduler decides the outcome (`done` or `failed`) and moves the DAG to `finalizing`; `Cancel` decides `canceled` instead, cancels the pending steps, and the exit handlers run once the steps that were running have ended. The decision is one CAS on the DAG meta, so a `Cancel` racing the last completion yields exactly one outcome, and a `Cancel` after the decision changes nothing.
- **Final status.** The outcome, except that a failed exit handler turns `done` into `failed` (not if it is `Optional()`). While exit handlers run, `DAGMeta.Status` is `finalizing` and `DAGMeta.Outcome` holds the outcome. Exclusive keys stay held until the DAG is final.
- **Crash-safe.** Dispatch uses the same CAS and `Nats-Msg-Id` dedupe as every step, and the sweep repairs a lost decision, dispatch or finalization.
- **Rules.** A DAG may have several exit handlers; they run in parallel. They get retries, `OnTarget` placement and `BreakBefore` breakpoints, and may take literals, `ExitOutcomeRef()` and `RefOrDefault()` of other steps. `Ref()`, `After`, `AfterAny`, `ColocateWith`, `FollowTargetOf`, signals and `BreakAfter` are rejected at `Submit`, as is any step depending on an exit handler. Steps added from a handler (`FromContext`) cannot be exit handlers, and no step can be added once the DAG is `finalizing`. `Pause` never holds an exit handler and refuses a `finalizing` DAG: use a `BreakBefore` breakpoint to stop before the clean-up.
- **Upgrade.** Every worker must run this release before you submit a DAG with exit handlers: an older worker's `Cancel` writes `canceled` at once and the exit handlers never run. Older workers never start an exit handler early.

See [`examples/23-workflow-exit-handler`](./examples/23-workflow-exit-handler).

### Reusable fragments

Compose a DAG from reusable sub-graphs at build time. A fragment is a plain function that takes a `workflow.Builder` (which `*DAG` implements), adds steps with fragment-local IDs, and returns the step callers depend on. `d.Scope("name")` prefixes every step added through it with `name/`:

```go
func Provision(b workflow.Builder, region workflow.Ref) *workflow.Step {
    vm := b.Step("alloc", Allocate, region)
    return b.Step("boot", Boot, vm.Ref())
}

d := workflow.New()
region := d.Step("pick-region", PickRegion)
a := Provision(d.Scope("node-a"), region.Ref())                               // node-a/alloc, node-a/boot
b := Provision(d.Scope("node-b", workflow.OnTarget("rack-2")), region.Ref())  // option for every node-b step
d.Step("report", Report, a.Ref(), b.Ref())
```

- **Still one DAG.** A fragment's steps share the DAG's status, cancel, pause and labels; there is no separate child-workflow lifecycle.
- **Scopes nest** (`node-a/pkgs/base`), so fragments can call fragments. Scope options apply outer scope first, then inner, then the step's own: single-value options (`WithStepRetry`, `Optional`, placement) are overridden by the step's own, list options (`After`, `AfterAny`, `WaitForSignal`, `BreakBefore`/`BreakAfter`) accumulate. A scope's `WithStepRetry` overrides the DAG's `WithRetry`.
- Scope names are `[A-Za-z0-9_=-]+`; an invalid one fails `Submit` with `ErrInvalidScopeName`, and nothing is stored. A duplicate full step ID panics, as with `DAG.Step`.
- A fragment with several outputs returns them all; callers order on them with `After(outs...)`.
- **Scopes namespace step IDs only.** Signal names and breakpoint labels stay DAG-wide: two instances waiting on `approved` are both released by one `Signal`. For one signal per instance use the scope's path: `WaitForSignal(path.Join(b.Path(), "approved"))` (`Path()` is `""` on the DAG itself).
- **Breakpoints:** `BeforeStep("node-a/*")` matches one level, because `*` does not cross `/`. To stop every step of a scope at any depth, declare a label on it and arm that: `d.Scope("node-a", workflow.BreakBefore("node-a"))` with `WithActiveBreakpoints("node-a")`. Each step stops in turn; `ResumeBreakpoint` continues what is stopped now.
- **A scope-wide `Optional` does not make a fragment safely optional:** a failure inside it skips the fragment's output, and a step outside that takes the output with `Ref` is then skipped too, which fails the DAG unless it is itself optional. Consume an optional fragment's output with `RefOrDefault` or `AfterAny`.
- **Test a fragment without NATS:** submit to `workflow.NewWorkflow(workflow.NewMemStore(), workflow.NewMemBus(), enq)` with a no-op `Enqueuer`, then check `wf.Store.ListSteps(ctx, d.ID())`. `Submit` runs the same validation as in production.

See [`examples/21-workflow-fragments`](./examples/21-workflow-fragments): a nested fragment instantiated twice, a structure test without NATS, and a scope-wide breakpoint.

### Signals - human-in-the-loop & external events

A step can wait for a named external event - a human approval, a webhook, another DAG - and consume the event's payload as a typed handler argument:

```go
type Approval struct{ Approver string }

// Deploy waits for "approval" (implied by the SignalRef arg) and receives its payload.
func Deploy(ctx context.Context, ap Approval, artifact string) (string, error) { /* ... */ }

dag := workflow.New()
build  := dag.Step("build", Build)
deploy := dag.Step("deploy", Deploy, workflow.SignalRef("approval"), build.Ref())
_ = dag.Submit(ctx, wf)

// ...build runs; deploy waits. Any process on the cluster can approve:
delivered, _ := workflow.Signal(ctx, wf, dag.ID(), "approval", Approval{Approver: "eugene"})
```

- `workflow.SignalRef(name)` as an argument = wait for the signal AND receive its payload. `workflow.WaitForSignal(names...)` as a `StepOption` = wait only (ALL names must arrive, like deps).
- **One-shot, buffered, first-wins.** A signal is delivered at most once per (DAG, name): the first payload is immutable, duplicates are idempotent no-ops (`delivered=false`). A signal sent before any step waits on it - including steps added dynamically later - is kept for the DAG's lifetime.
- Waiting is durable (NATS KV) and composes with everything else: independent branches keep running, pause/resume and breakpoints are separate gates, and a waiting DAG survives restarts of every process involved.
- Deliver and inspect from the CLI:

```sh
ebctl dag signal ls <dag-id>                          # NAME | DELIVERED | AT | WAITING | PAYLOAD
ebctl dag signal <dag-id> approval '{"approver":"e"}' # deliver with a JSON payload
ebctl dag ls --sig-waiting                            # only DAGs awaiting a signal (⚑N marker)
ebctl dag watch                                       # live feed includes ⚑ signal events
```

See [`examples/17-workflow-signals`](./examples/17-workflow-signals) for a runnable approval-flow walkthrough.

### Step placement

Workers advertise logical targets ("claims"); steps can bind to a claim or to wherever another step ran. Useful when a step needs a GPU box, a host with a warm local cache, or the exact worker holding an open resource:

```go
// Worker side: claim logical targets. Claims can change at runtime
// (worker.ClaimsFunc); every worker also always claims its own WorkerID.
w, _ := worker.New(nc, reg, worker.Options{
    WorkerID: "gpu-box-1",
    Claims:   worker.StaticClaims{"gpu"},
})

// DAG side: bind steps to targets.
train  := dag.StepOpts("train",  Train,  []workflow.StepOption{workflow.OnTarget("gpu")}, data.Ref())
report := dag.StepOpts("report", Report, []workflow.StepOption{workflow.ColocateWith(train)}, train.Ref())
```

- `OnTarget(target)` - run on any worker currently claiming `target` (a logical name or a concrete `WorkerID`).
- `ColocateWith(step)` - run on the *concrete worker* that executed `step` (adds an implicit dependency on it).
- `FollowTargetOf(step)` - reuse `step`'s logical target expression, re-resolved at execution time - lands wherever that claim lives *now*.
- `ColocateHere()` - for dynamic steps added via `FromContext`: pin the child step to the worker executing the current handler.

See [`examples/12-workflow-placement`](./examples/12-workflow-placement) for all four modes across two workers with moving claims.

### Step breakpoints

Stop a DAG line at a specific step to inspect intermediate state, then continue - debugger semantics for workflows:

```go
// Breakpoint labels are part of the DAG's structure...
dag := workflow.New()
parse  := dag.Step("parse", Parse, download.Ref())
upload := dag.StepOpts("upload", Upload,
    []workflow.StepOption{workflow.BreakBefore("BeforeUpload")}, parse.Ref())

// ...but which ones are ARMED is decided when you run it.
_ = dag.Submit(ctx, wf, workflow.WithActiveBreakpoints("BeforeUpload"))

// The line stops with `upload` pending (never dispatched); parallel branches keep running.
// Inspect whatever you need, then continue:
n, _ := workflow.ResumeBreakpoint(ctx, wf, dag.ID(), "BeforeUpload")
```

- `BreakBefore(labels...)` stops before the step executes (it stays `pending`); `BreakAfter(labels...)` lets the step complete - result persisted - but holds its direct dependents.
- Breakpoints are **inactive by default**. `WithActiveBreakpoints(labels...)` is a `Submit` option, so a statically defined DAG decides at run time which breakpoints to arm; a breakpoint with several labels is armed (and resumable) by any one of them.
- `ResumeBreakpoint` is "continue", not "disable": the label stays armed, so a later step (including dynamically added ones) carrying it stops again.
- **Matchers arm steps that declare no breakpoint at all**, chosen at submit: `WithArmedBreakpoints(workflow.BeforeStep("upgrade-node-*"), workflow.AfterFn("deploy.Prepare"))`. They select by step-ID glob, canonical function name glob, or declared label (`path.Match` globs: `*` does not cross `/`), and they apply to dynamically added steps too. `WithActiveBreakpoints("X")` is stored as `BeforeLabel("X")` + `AfterLabel("X")`. `ReleaseMatching(ctx, wf, dagID, m)` continues every stop `m` selects; `ResumeBreakpoint` is that for a label.
- **Upgrading a cluster:** a worker older than v0.9.0 ignores matchers, including the ones `WithActiveBreakpoints` now writes, and would run straight through those breakpoints. Upgrade every worker before submitting DAGs with armed breakpoints.
- `WaitForBreakpoint(ctx, wf, dagID, workflow.BeforeStep("upload-*"))` blocks until a matching step is stopped and returns it - no polling: it follows the DAG's KV records through a watch, and survives worker, scheduler and node restarts. It returns `ErrDAGTerminal` if the DAG finishes first. Matchers select by step-ID glob (`BeforeStep`/`AfterStep`), function name (`BeforeFn`/`AfterFn`) or label (`BeforeLabel`/`AfterLabel`).
- **Arm and disarm at runtime**, on a DAG that is already running or paused: `ArmBreakpoints(ctx, wf, dagID, workflow.BeforeStep("deploy"))` returns an `ArmReport` with the instances it `Stopped` and the ones it `Missed` because they were already past the point (arming never interrupts a running step). Steps added dynamically later stop too. `DisarmBreakpoints(ctx, wf, dagID, m)` removes the matcher and lets what it alone stopped continue; unlike a release it never marks a step released, so re-arming stops that step again. **Upgrade every worker to v0.10.0 before arming at runtime**: an older scheduler ignores runtime breakpoints.
- `ReleaseStep(ctx, wf, dagID, stepID, pos)` releases one step instead of everything on a label - e.g. let one branch of a fan-out through while the others stay stopped. It returns `false` for a step that has not reached its breakpoint yet; it never pre-releases one.
- Blocked state lives in NATS KV - it survives restarts, and any process (or `ebctl`) can list and resume:

```sh
ebctl dag bp ls <dag-id>              # armed only; --all adds declared-but-unarmed, --blocked only stopped
ebctl dag bp resume <dag-id> <label>  # release the blocked line(s); label stays armed
ebctl dag bp continue <dag-id> --before --step 'upgrade-node-*'  # release every stop a matcher selects
ebctl dag bp release <dag-id> <step-id> --position before|after  # release one step only
ebctl dag bp wait <dag-id> --before --step 'upload-*' --wait-timeout 1m  # block until one stops
ebctl dag bp arm <dag-id> --before --fn main.Deploy     # arm on a running DAG; prints stopped/missed
ebctl dag bp disarm <dag-id> --before --fn main.Deploy  # remove it; what it alone stopped continues
ebctl dag watch                       # live feed includes bp_hit / bp_resumed events
```

See [`examples/15-workflow-breakpoints`](./examples/15-workflow-breakpoints) for a runnable walkthrough: two stops, and a fan-out where one branch is released alone. [`examples/18-workflow-breakpoint-matchers`](./examples/18-workflow-breakpoint-matchers) arms a canary rollout by matcher, with no breakpoint declared on any step.

### Resuming `Await` from another instance

DAG state + step results live in NATS KV. Workers keep running independently of whoever called `Await`. If the waiting process dies, the DAG continues; results land in KV and stay there. A different process (same NATS cluster) can resume the wait with only the DAG and step IDs:

```go
// Instance A - submitter. Persist these two strings somewhere (DB, Redis, file).
dagID  := dag.ID()
stepID := c.ID()            // the *Step you'd pass to Await
_ = dag.Submit(ctx, wf)
// ... instance A may exit now ...

// Instance B - resumer. No *Step handle needed.
wfB, _  := workflow.NewFromNATS(ctx, nc, 1)
result, err := workflow.AwaitByID[Profile](ctx, wfB, dagID, stepID)
```

`AwaitByID` uses NATS KV `IncludeHistory()` under the hood, so late subscribers still receive results that were written before they started watching. See [`examples/11-workflow-resume`](./examples/11-workflow-resume) for a runnable two-invocation demo.

### The DAG's input - what it was started with

Store the request that created a DAG (its parameters, submitter, request ID) with the DAG instead of encoding it in labels, copying it into every step's arguments, or keeping a run record of your own:

```go
dag := workflow.New(workflow.WithInput(UpgradeRequest{Cluster: "eu-1", Version: "1.30", Submitter: "ann"}))
dag.Step("drain", Drain)
_ = dag.Submit(ctx, wf)

// By DAG ID, from any process:
req, err := workflow.GetInput[UpgradeRequest](ctx, wf, dagID)

// In any step handler of the DAG, dynamic steps included:
func Drain(ctx context.Context) error {
    var req UpgradeRequest
    if err := workflow.FromContext(ctx).Input(&req); err != nil {
        return err
    }
    // ...
}

// Rerun a failed or canceled DAG with the same input:
raw, _ := workflow.GetInputRaw(ctx, wf, oldID)
rerun := workflow.New(workflow.WithInput(raw))
```

- The input is encoded as JSON at `WithInput` and committed by `Submit` in the same atomic batch as the DAG: there is never a DAG without its input or the reverse. It never changes, and `DeleteDAG` removes it.
- It lives under its own KV key (`<dag_id>.input`), not in the meta, so status changes and `ListDAGs` never carry it. `DAGMeta.InputSize` records its size.
- `Workflow.MaxInputBytes` (default 256 KiB) bounds it: a larger input fails `Submit` with `ErrInputTooLarge` before anything is written. The input counts as one record toward `MaxSubmitBatch`.
- `GetInput` returns `ErrInputNotFound` for a DAG submitted without an input and `ErrDAGNotFound` for a missing DAG.
- `Debug` returns the input; `WriteDebug` (and `ebctl dag get`) prints only its size, since an input often carries personal data and debug output ends up in logs. `ebctl dag input <dag-id>` prints the input itself.
- Delete DAGs that have an input with this release's `DeleteDAG` (and `ebctl`): an older one leaves the input key behind, and a DAG resubmitted with the same `WithDAGID` and an input then fails with `ErrStaleRevision`.

### Labeling & querying workflow history

Attach immutable string tags at creation to group workflows by topic, then retrieve only the relevant ones from the history:

```go
// Labels are fixed at New and persisted at Submit - immutable for the DAG's lifetime.
dag := workflow.New(workflow.WithLabels("billing", "nightly"))
// ... add steps ...
_ = dag.Submit(ctx, wf)

// Query the history by label (AND semantics: a DAG must carry all given labels),
// newest-first. No labels returns every DAG.
billing, _ := workflow.ListDAGsByLabels(ctx, wf, "billing")            // every "billing" workflow
both, _    := workflow.ListDAGsByLabels(ctx, wf, "billing", "nightly") // only those carrying both
```

- Labels are plain string tags - a workflow carries a set of them; a label is shared across many workflows.
- `ListDAGsByLabels` is a client-side filter over the full DAG history (the same scan `ebctl dag ls` performs), so it needs no secondary index and survives in NATS KV for the DAG's lifetime.
- `ebctl` exposes the same query and surfaces labels in listings:

```sh
ebctl dag ls --label billing               # only workflows tagged "billing"
ebctl dag ls --label billing --label nightly   # AND: carry both labels
ebctl dag ls                               # LABELS column shown for every DAG
ebctl dag get <dag-id>                      # includes a `labels:` line
```

See [`examples/16-workflow-labels`](./examples/16-workflow-labels) for a runnable submit-then-query walkthrough.

## Inspecting failures

When a task or DAG step fails terminally (retries exhausted or a non-retryable error), ebind records the failure in three places:

- **The DAG step record** (NATS KV, lives for the DAG's lifetime): the step status flips to `failed` and the record stores both `error_kind` (a category — e.g. `handler`, `deadline`, `panic`) and `error_msg` (the handler's error text). This is written by the same hook that fails the step, so it's available as soon as the step shows `failed` — no DLQ round-trip needed.
- **The DLQ** (`EBIND_DLQ` stream, default 7-day retention): the full `dlq.Entry` with the complete `TaskError`, attempt count, and timestamp.
- **The response stream** (`EBIND_RESP`, short retention): the `TaskError` surfaces through `Await` / `Future.Get` as a Go error.

Inspect either with the `ebctl` operator CLI:

```sh
# DAG step — durable error kind + message straight from the step record
ebctl dag get <dag-id>                 # every step: status + error kind
ebctl dag step get <dag-id> <step-id>  # one step: error_kind + error_msg

# DLQ — terminally failed tasks with the full error message
ebctl dlq ls                           # table: SEQ, FN, ERROR, ATTEMPT, AGE
ebctl dlq show <seq>                   # full entry incl. error_message + payload
```

The error text persisted into the step record is bounded by `Workflow.MaxStepErrorBytes` (default 4096; set negative to keep only the error kind — useful when error text may contain sensitive data). The full, untruncated message is always available in the DLQ entry. Note that only *terminal* failures are recorded; an attempt that will still be retried writes nothing to the step record — use the `worker.Log` middleware to capture per-attempt errors.

## Architecture

```mermaid
flowchart LR
    Producer["<b>Producer</b><br/>client.Enqueue"]
    Tasks["<b>NATS JetStream</b><br/>TASKS stream"]
    Worker["<b>Worker(s)</b><br/>• reflect.Call<br/>• middleware chain<br/>• StepHook"]
    Future["Future.Get() /<br/>Await[T]"]
    Scheduler["<b>Scheduler</b><br/>(every worker, leader-gated)<br/>• state in NATS KV<br/>• resync on acquire"]

    Producer -- "publish TASKS.&lt;name&gt;" --> Tasks
    Tasks -- "pull" --> Worker
    Worker -- "RESP.&lt;client_id&gt;.&gt;" --> Future
    Worker -- "DAG events" --> Scheduler
```

- **`task.Registry`** - name → reflect.Value map; `Register(fn)` introspects signature.
- **`client.Client`** - one response-consumer per client; routes responses to typed Futures.
- **`worker.Worker`** - pull consumer + middleware chain (`Recover`, `Log`, user) + per-task retry policy.
- **`embed.StartCluster(3)`** - in-process 3-node JetStream cluster with loopback routes.
- **`workflow`** - DAG builder + persistent state (KV bucket `ebind-dags`) + event-driven scheduler with leader-elector-gated sweep for stranded recovery.

See [CLAUDE.md](./CLAUDE.md) for the full architectural walk-through.

## Production concerns

| Concern | Handled by |
|---|---|
| Safe enqueue across failover | `Enqueue` retries a lost ack or a leader change under one task ID, so the task is stored once; `client.Options.DefaultTimeout` (default 10s) bounds the call. An error after a lost ack says the task may have been stored: enqueuing again then makes a second task, unless you set `client.EnqueueOptions.ID` |
| Safe retry by the caller | `client.EnqueueOpts` with your own `EnqueueOptions.ID` (an order number, say): a repeat within the 5-min dedupe window adds no task and returns the first one's result. After a restart, reuse `client.Options.ClientID` to receive it |
| At-least-once delivery | JetStream `AckExplicitPolicy`, unlimited redelivery; the worker ends every task |
| Exactly-one enqueue on retries | JetStream `Nats-Msg-Id` dedupe with 5-min window |
| Rerun under the same DAG ID | `workflow.DeleteDAG`, then `Submit` with the same `WithDAGID`, at any time: each submission runs its own tasks, and a task the deleted DAG left running can't complete the new one's steps. Needs this release in the submitter and in every worker |
| State consistency | NATS KV `Update(key, val, expectedRev)` CAS |
| All-or-nothing `Submit` | Meta and every step record commit in one JetStream atomic batch: nil means the whole DAG exists, an error means none of it does (`ErrSubmitUncertain`: retry the same `*DAG`, which converges). Up to 999 steps per DAG (`ErrDAGTooLarge`, `Workflow.MaxSubmitBatch`); needs nats-server 2.12+ |
| Handler panics | `worker.Recover` middleware → `TaskError{Kind: "panic"}` |
| Retry control | `task.RetryPolicy` on envelope (per-task), `worker.Options.DefaultRetryPolicy` fallback, optional `MaxDeliver` hard cap (worker-enforced) |
| Non-retryable errors | `RetryPolicy.NonRetryableErrorKinds` OR `TaskError{Retryable: false}` |
| Dead-lettering | `dlq.Publish` auto-called on final failure → `EBIND_DLQ` stream |
| Failure visibility | Failed step record carries `error_kind` + `error_msg` (durable in KV, via `ebctl dag step get`); full `TaskError` in `EBIND_DLQ`; cap with `Workflow.MaxStepErrorBytes` |
| Long-running handlers | The worker heartbeats every task it holds (`worker.Options.HeartbeatInterval`, default `AckWait/3`), so `AckWait` only has to cover a few missed heartbeats, not the slowest handler |
| Crashed or partitioned workers | A task whose worker stops heartbeating is redelivered within about `AckWait`; a worker cut off from NATS cancels the handler (`context.Cause` = `worker.ErrLeaseLost`) and leaves the task to the redelivery |
| Hung handlers | Not covered by heartbeats (the process is alive); bound them with a task `Deadline` |
| Graceful shutdown | `worker.Run(ctx)` drains in-flight on ctx-cancel (configurable grace) |
| HA | 3-node embedded cluster with `Replicas: 3` streams & KV |
| Stranded DAG recovery | `Scheduler` sweep on `LeaderElector` false→true edge and every `Workflow.SweepInterval` (default 60 s). A step whose scheduler died before publishing its task is recovered if a sweep runs within 4 min of the crash (4/5 of `stream.Config.DuplicateWindow`) |

**Shortening `AckWait`.** `AckWait` is a setting of the shared consumer, so a
worker that starts with a new value changes it for every worker on that
consumer. During a rolling upgrade, shorten it only after every worker runs a
version that heartbeats; until then an older worker's long task is redelivered
while it still runs.

**Atomic `Submit` and upgrades.** `NewFromNATS` (and `NewNatsStore`) enables
atomic batch publish on the `ebind-dags` bucket. A process running an older
ebind release rewrites the bucket config when it starts and turns it off
again; `Submit` then fails with `ErrAtomicPublishDisabled` until a process of
this release restarts. Upgrade every process that calls `NewFromNATS` before
relying on `Submit`. `Submit` no longer depends on its context once the commit
is sent, so a request-scoped context is safe.

## Package layout

```
task/         envelope + registry + RetryPolicy
client/       Enqueue + Future + Await[T]
worker/       consume loop + middleware + StepHook
stream/       JetStream stream setup
dlq/          dead-letter publishing
embed/        in-process NATS server (single + cluster)
workflow/     DAG builder + scheduler + KV-backed state
internal/testutil/  harness for integration tests
cmd/demo/     single-process end-to-end demo
cmd/ebctl/    operator CLI: inspect DAGs/steps/results, DLQ, streams
```

## Examples

[`examples/`](./examples) holds 23 self-contained runnable programs, each starting its own embedded NATS - from basic enqueue/await through retries, middleware, and cluster HA to every workflow feature (fan-out, optional steps, dynamic steps, temporal deps, placement, cancel, pause/resume, breakpoints, breakpoint matchers and runtime arming, submit hooks, label queries, signals, reusable fragments, exclusive keys, exit handlers). Start with the [index](./examples/README.md).

## Development

```sh
make help          # list all targets
make build         # compile everything
make test          # run all tests with -race
make test-count    # 3× runs, catch flakes
make examples      # run every example, fail on error or timeout
make lint          # golangci-lint
make cover         # HTML coverage report
make demo          # run cmd/demo end-to-end
```

## Status

Pre-1.0: the API may still change between minor releases (see the [release notes](https://github.com/F1bonacc1/ebind/releases)).

Done:

- **Task queue** - retries, DLQ, middleware, heartbeat leases for long-running handlers, embedded single-node and 3-node HA cluster.
- **DAG workflows** - optional steps, per-step retry policies, dynamic steps, all-or-nothing `Submit`, pause/resume/cancel, stranded-DAG recovery sweep.
- **Coordination** - signals (human-in-the-loop), exclusive keys, exit handlers, reusable fragments, the DAG's input.
- **Debugging and visibility** - step breakpoints (armed at submit or at runtime), label queries, consistent DAG snapshots, `ebctl`.
- **Testing** - a cluster chaos suite that kills and restarts nodes mid-workflow on a 3-node cluster.

Not yet: phantom-Running detection, saga/compensation, durable timers.

## License

MIT
