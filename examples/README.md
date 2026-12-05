# ebind examples

Each subdirectory is a self-contained runnable program. Every example starts its own embedded NATS JetStream so you can run any of them with no external setup.

```sh
go run ./examples/01-basic
go run ./examples/07-workflow-fanout
# ...
```

`make examples` runs all of them and fails if any exits non-zero or runs past its timeout (`EXAMPLE_TIMEOUT`, default 60s). Every example must terminate on its own.

## Index

### Task queue basics

| # | Example | Demonstrates |
|---|---|---|
| 01 | [`01-basic`](./01-basic) | Register a handler, enqueue a task, await the typed result |
| 02 | [`02-retry-policy`](./02-retry-policy) | Task-level `RetryPolicy` with backoff + attempt cap + non-retryable kinds |
| 03 | [`03-fire-and-forget`](./03-fire-and-forget) | `EnqueueAsync` — publish without subscribing for a response |
| 04 | [`04-cluster-ha`](./04-cluster-ha) | Start a 3-node in-process NATS cluster; survive a non-leader node loss |
| 05 | [`05-middleware`](./05-middleware) | Compose built-in (`worker.Log`) + a custom timing middleware |

### Workflow (DAG)

| # | Example | Demonstrates |
|---|---|---|
| 06 | [`06-workflow-linear`](./06-workflow-linear) | Linear A → B → C pipeline with typed data flow via `.Ref()` |
| 07 | [`07-workflow-fanout`](./07-workflow-fanout) | Parallel fan-out + fan-in — two roots run concurrently, third joins |
| 08 | [`08-workflow-optional`](./08-workflow-optional) | `Optional()` step whose failure doesn't fail DAG; downstream uses `RefOrDefault(v)` |
| 09 | [`09-workflow-dynamic`](./09-workflow-dynamic) | Handler adds per-page step dynamically via `workflow.FromContext(ctx).Step(...)` |
| 10 | [`10-workflow-temporal-deps`](./10-workflow-temporal-deps) | Time-only deps via `After()` (cascade on fail) and `AfterAny()` (always run) |
| 11 | [`11-workflow-resume`](./11-workflow-resume) | Resume `Await` from a different process using `AwaitByID[T]` with `(dagID, stepID)` |
| 12 | [`12-workflow-placement`](./12-workflow-placement) | `OnTarget`, `ColocateWith`, `FollowTargetOf`, and dynamic `ColocateHere()` across two workers |
| 13 | [`13-workflow-cancel`](./13-workflow-cancel) | Cancel a DAG durably: running work may finish, pending downstream work is canceled |
| 14 | [`14-workflow-pause-resume`](./14-workflow-pause-resume) | Pause a DAG gracefully: in-flight steps drain, pending steps are fenced; `Resume` continues where it left off; `StartPaused` submits a DAG that runs nothing until `Resume` |
| 15 | [`15-workflow-breakpoints`](./15-workflow-breakpoints) | Step breakpoints: `BreakBefore`/`BreakAfter` labels armed via `WithActiveBreakpoints`; `WaitForBreakpoint` to block until a stop is reached, inspect state, `ReleaseStep` to let one fan-out branch through, then `ResumeBreakpoint` to continue the rest |
| 16 | [`16-workflow-labels`](./16-workflow-labels) | Immutable `WithLabels` topic tags; query history by label with `ListDAGsByLabels` (AND semantics) — mirrors `ebctl dag ls --label` |
| 17 | [`17-workflow-signals`](./17-workflow-signals) | External signals: `SignalRef`/`WaitForSignal` gate a step on a human approval; `workflow.Signal` delivers a payload the handler consumes (one-shot, buffered, first-wins) |
| 18 | [`18-workflow-breakpoint-matchers`](./18-workflow-breakpoint-matchers) | Breakpoints on steps that declare none: `WithArmedBreakpoints(BeforeStep("upgrade-node-*"), AfterFn("main.Prepare"))` at submit; canary rollout with `ReleaseStep`, then `ReleaseMatching` for the rest |
| 19 | [`19-workflow-submit-hook`](./19-workflow-submit-hook) | `wf.UseSubmitHook`: one hook starts DAGs labeled `debug` paused with `BeforeFn("main.Charge")` armed, while call sites pass no options; a hook error stores nothing and the DAG can be resubmitted |
| 20 | [`20-workflow-runtime-breakpoints`](./20-workflow-runtime-breakpoints) | `ArmBreakpoints` on a DAG that is already running: the `ArmReport` shows the running step missed, dynamic steps added later still stop; `DisarmBreakpoints` lets them run, and disarm then re-arm still stops a step that had not arrived |
| 21 | [`21-workflow-fragments`](./21-workflow-fragments) | Reusable fragments: a nested sub-graph written once as a `func(workflow.Builder, ...)` and instantiated twice with `d.Scope(...)`; its structure checked without NATS (MemStore + no-op enqueuer); a scope-wide `BreakBefore` label stops every step of one instance while the other runs |
| 22 | [`22-workflow-exclusive-key`](./22-workflow-exclusive-key) | `ExclusiveKey("upgrade/eu-1")`: a second upgrade of the same cluster is refused with `ErrExclusiveKeyHeld` naming the run in progress, another cluster's key is independent, `LatestForKey` finds the run in one read, and the refused DAG goes through once the first is done |
| 23 | [`23-workflow-exit-handler`](./23-workflow-exit-handler) | `ExitHandler()` with `ExitOutcomeRef()`: a rolling upgrade whose exit handler sees `done` and does nothing, then a run canceled mid-upgrade: the DAG is `finalizing` with outcome `canceled`, the running node finishes, the next never starts, and the exit handler sends the abort |

## Reading order

If you're new to ebind, walk the examples in order — each adds one concept on top of the previous:

1. **01 → 03**: basic task queue mechanics
2. **04**: HA deployment topology
3. **05**: extending the worker pipeline
4. **06 → 23**: workflow layer, from simple linear to dynamic placement, cancellation, pause/resume, step breakpoints, querying history by label, human-in-the-loop signals, breakpoint matchers chosen at submit, submit hooks that choose them for every DAG, arming them on a DAG that is already running, composing a DAG from reusable fragments, allowing one active run per key, and an exit handler that runs once however the DAG ends

## Common shape

Every example follows the same skeleton so you can diff them to see which parts vary:

```go
// 1. Embedded NATS + connect
node, _ := embed.StartNode(...)
nc, _ := nats.Connect(node.ClientURL())

// 2. Streams
js, _ := jetstream.New(nc)
stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1})

// 3. Register handlers + start worker
reg := task.NewRegistry()
task.MustRegister(reg, MyHandler)
w, _ := worker.New(nc, reg, worker.Options{...})
go w.Run(ctx)

// 4. (workflow only) Wire workflow layer
wf, _ := workflow.NewFromNATS(ctx, nc, 1)
// + StepHook + ContextMiddleware in worker.Options
go wf.RunScheduler(ctx)

// 5. Enqueue + await
fut, _ := client.Enqueue(c, MyHandler, args...)
result, _ := client.Await[T](ctx, fut)
```

In production you wouldn't embed NATS in the producer binary — you'd point `nats.Connect` at an existing cluster. The embed package is for dev, tests, and single-binary HA deployments where the app _is_ the NATS node.
