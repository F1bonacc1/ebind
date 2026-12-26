# CLAUDE.md — guide for AI working on this codebase

This file is the minimum context an AI agent needs to work on ebind productively.

## What ebind is

A Go library that provides:
1. **Task queue** — serializable Go-function-backed tasks over NATS JetStream.
2. **DAG workflow engine** — durable multi-step workflows with dependencies, retries, and dynamic step addition.
3. **Embedded NATS** — in-process NATS JetStream (single-node or 3-node HA cluster) so a production deployment needs no external infrastructure.

**Everything runs on a single NATS dependency.** No Redis, no Postgres.

## The two load-bearing design decisions

### 1. Reflection-based function registry

Functions are not serialized. A registry maps canonical names (derived from `runtime.FuncForPC`) to `reflect.Value`s. At dispatch time, `reflect.Value.Call` invokes the function with JSON-decoded args.

**Why reflection, not generics:** Go lacks variadic generics. A function-first API like `Enqueue(c, MyFunc, a, b, c)` where `a, b, c` match `MyFunc`'s signature cannot be expressed with generics alone.

**Critical invariants:**
- Canonical name = last segment of `runtime.FuncForPC(fn).Name()` (e.g. `github.com/you/app/handlers.Foo` → `handlers.Foo`). Renaming or moving a function breaks in-flight tasks. Use `task.WithName("...")` or `task.Alias("...")` to override.
- Handler signature must be `func(context.Context, args...) (T, error)` or `func(context.Context, args...) error`. Validation happens at `Register` and at `Enqueue` (client-side, before publish).
- `reflect.Value.Call` costs ~100–500 ns — negligible vs. real handler work (I/O, disk).

See `task/registry.go::Register` and `task/registry.go::Describe`.

### 2. State lives in NATS KV; streams carry events and tasks

**KV bucket `ebind-dags`** (workflow only):
- `<dag_id>.meta` — DAG-level metadata (status, default policy, immutable Labels)
- `<dag_id>.step.<step_id>` — StepRecord (fn name, unresolved Refs in args, deps, status, retry policy, and on failure `error_kind` + `error_message`)
- `<dag_id>.result.<step_id>` — raw result bytes
- `<dag_id>.input` — the DAG's input (`WithInput`), raw JSON; written only by the Submit batch, never changed (see "The DAG input" below)
- `<dag_id>.signal.<base64url(name)>` — SignalRecord (raw name + payload + delivered_at); name is base64url-encoded ONLY in the key (arbitrary user text vs. KV charset + scan-collision safety) — never decode the key, the record carries the name
- `_ebind.exclusive.=<base64url(key)>` — ExclusiveKeyRecord (raw key + the DAG that claimed it last + claimed_at); not per-DAG, see "Exclusive keys" below

**JetStream streams:**
- `EBIND_TASKS` (WorkQueuePolicy) — task envelopes consumed by workers.
- `EBIND_RESP` (LimitsPolicy, short MaxAge) — per-client response envelopes for Future resolution.
- `EBIND_DLQ` (LimitsPolicy) — failed/dead-lettered tasks.
- `EBIND_DAG_EVENTS` (WorkQueuePolicy) — scheduler events (`DAG.<id>.completed.<step>`, `DAG.<id>.step-added.<step>`, `DAG.<id>.signal.<base64url(name)>`).

**All state mutations use CAS** (`KV.Update(key, val, expectedRevision)`). Two writers racing on the same key: one wins, the other retries. This is the foundation that lets the scheduler run in every worker without an explicit "leader" for correctness — KV CAS + JetStream queue semantics + msg-id dedupe give at-most-once effects. The `LeaderElector` is defense-in-depth for failover windows, not a correctness requirement.

## Architecture in one diagram

```
producer ─► TASKS stream ─► worker pool ─► handler fn ─► result
                                    │
                                    ├─► RESP.<client_id>.<task_id> ─► Future.Get/Await
                                    │
                                    └─(if DAG)─► StepHook ─► KV {step=Done+result | step=Failed+error_kind/msg}
                                                         │
                                                         └─► DAG events stream ─► Scheduler
                                                                                      │
                                                                                      └─► enqueue next step
```

## Package layout (and what each file does)

```
task/
  task.go                envelope + Response + TaskError types
  registry.go            Register(fn), Describe(fn), Dispatcher.Call
  retry.go               RetryPolicy.NextDelay/ShouldRetry (pure)
  retry_test.go          ~14 boundary cases

client/
  client.go              Client.New, Enqueue, EnqueueOpts, response routing
  publish.go             publishTask: same-ID publish retries (natsretry) bounded by Options.DefaultTimeout
  task_id.go             EnqueueOptions.ID: validation, resolveDuplicate (Future of a repeated enqueue), waiter registry
  future.go              Future.Get + Await[T] generic helper

worker/
  worker.go              Run loop, handle(), policy-aware retry
  pull.go                pull loops: fetch only into free slots (no prefetch), slot pool
  lease.go               heartbeat lease per delivery: confirmed +WPI, stop-before-settle, ErrLeaseLost
  middleware.go          Middleware chain builder, Recover, Log
  hook.go                StepHook interface (workflow decoupling seam)

stream/
  setup.go               EnsureStreams (TASKS, RESP, DLQ)

dlq/
  dlq.go                 DLQ.Publish — failed task entries

embed/
  node.go                StartNode (single-node embedded NATS)
  cluster.go             StartCluster (3-node HA, loopback routes, WaitReady)

workflow/
  errors.go              ErrStepFailed, ErrStepSkipped sentinels
  ref.go                 Ref type + ResolveArgs (pure substitution)
  state.go               DAGState + MarkDone/MarkFailed/MarkSkipped (pure)
  store.go               StateStore interface (GetMetaLatest, GetStepLatest: leader reads; CreateDAG: atomic DAG create; CompleteStep: atomic step+result) + DAGChange (WatchDAG stream item)
  store_mem.go           In-memory impl (tests + exported for external use)
  store_nats.go          JetStream KV impl
  store_nats_snapshot.go NatsStore.SnapshotDAG: one batch direct get (multi_last) of meta+steps+signals; watch fallback on 413/truncation; no-responders retry
  store_nats_batch.go    CreateDAG and CompleteStep as atomic batches (publishAtomicRetry); kvStreamConfig + openOrCreateBucket (create with allow_atomic)
  events.go              EventBus interface + Event types
  events_mem.go          Channel-based impl for tests
  events_nats.go         JetStream events impl
  enqueuer.go            Enqueuer + LeaderElector interfaces; ResendingEnqueuer (optional, lets the sweep repair lost tasks)
  enqueuer_nats.go       JetStream task enqueuer: same-ID publish retries (natsretry) for enqueueRetryFor
  dispatch.go            the gap between "running" and the task's publish: dispatch, putBackPending, resendPass (sweep)
  task_id.go             a step's task ID (its Nats-Msg-Id): StepRecord.TaskID, stepTaskID, ownsTask
  workflow.go            Workflow coordinator struct; SubmitHook + UseSubmitHook
  nats.go                NewFromNATS convenience constructor
  step.go                Step + StepOption
  dag.go                 DAG builder, Submit, cycle detection
  scope.go               Builder interface (sealed) + Scope/Path: build-time fragments; validateStepID (Submit's step-ID check)
  scheduler.go           handleEvent + watchLeadership + sweep; settledSteps (the read every body-ending decision uses, #62)
  breakpoint.go          per-step breakpoints: ComputeBreakpoints, ListBreakpoints, ResumeBreakpoint, ReleaseStep
  breakpoint_runtime.go  ArmBreakpoints/DisarmBreakpoints (runtime arming) + BPFence token helpers + sweep repair
  wait_breakpoint.go     WaitForBreakpoint: fold a WatchDAG stream, return the first matching stop
  matcher.go             BPMatcher (position × step|fn|label pattern, path.Match globs) + Key/Validate/Matches (pure); gate use in state.go bpArmed
  signal.go              external signals: Signal (deliver), ComputeSignals/ListSignalInfo (observability)
  exclusive.go           ExclusiveKey SubmitOption, claimExclusiveKeys (Submit's leader-read claim), LatestForKey, releaseExclusiveKeys (DeleteDAG)
  input.go               WithInput, GetInput[T]/GetInputRaw (meta's InputSize decides), ContextDAG.Input; DefaultMaxInputBytes
  exit.go                ExitHandler/ExitOutcomeRef (#45): Submit rules (validateExitSteps), resolveExitOutcome, decideExit (meta CAS running→finalizing); gates in state.go (exitBlocks), driven by scheduler.go advanceExit
  hook.go                workflow.StepHook (implements worker.StepHook); done = status+result in one commit; persists error_kind+message on failure
  context.go             FromContext — dynamic step addition
  await.go               Await[T] via KV WatchResult + DAGInfo (reads through Snapshot)
  snapshot.go            Snapshot (#44): DAGSnapshot, optional DAGSnapshotter, leader-confirmed not-found retry, WatchDAG fallback; MemStore.SnapshotDAG
  query.go               ListDAGsByLabels + MatchesLabels — query history by immutable label

internal/natsretry/
  retry.go               Do/PublishTask: retry transient JetStream failures, always under one Nats-Msg-Id

internal/testutil/
  harness.go             SingleNode helper
  proxy.go               TCP proxy that can freeze a connection (silent partition)

cmd/demo/
  main.go                Single-process e2e demo

cmd/ebctl/               operator CLI (cobra)
  main.go                entrypoint
  internal/cli/          shared Context (NATS conn, Workflow, Printer); opens the
                         workflow via OpenFromNATS (open-only, never reconfigures);
                         matcher.go: shared --before|--after + --step|--fn|--label flags
                         (dag bp ls/wait/continue/release/resume/arm/disarm)
  internal/commands/dag    dag ls/get/input/tree/step (get|result)/watch/cancel/rm
  internal/commands/dlq    dlq ls/show/watch/requeue/purge
  internal/commands/stream stream ls/info/consumer/peek/purge/rmmsg
  internal/format/         pretty/JSON Printer abstraction
```

## Test taxonomy

- **Pure unit tests** — no NATS, no goroutines beyond test runner:
  - `task/retry_test.go`
  - `workflow/state_test.go`, `workflow/ref_test.go`, `workflow/dag_test.go`, `workflow/matcher_test.go`
- **Unit with fakes** — MemStore + MemBus + captureEnq:
  - `workflow/scheduler_test.go`, `workflow/store_test.go`
  - `workflow/breakpoint_test.go` (pure gate-predicate tests + fakes-driven scheduler/resume tests)
  - `workflow/release_step_test.go`, `workflow/start_paused_test.go`, `workflow/wait_breakpoint_test.go`, `workflow/matcher_gate_test.go`, `workflow/submit_hook_test.go`
  - `workflow/breakpoint_runtime_test.go` (arm/disarm, fence tokens, stale-meta stores, sweep repair), `workflow/breakpoint_race_test.go` (arm vs. completion, 500 interleavings)
  - `workflow/signal_test.go` (pure gate/ResolveArgs tests + fakes-driven Signal/scheduler tests)
  - `workflow/task_id_test.go` (step task IDs: default form for a generated DAG ID, one run per Submit call of a pinned one, inherited by dynamic steps; Submit, a second scheduler, the sweep and an older release's scheduler all send one ID; the hook ignores a deleted DAG's task, also behind a lagging replica)
  - `workflow/scope_test.go` (scope prefixing/nesting, scope option order, scope-name and step-ID validation, nothing persisted on rejection)
  - `workflow/control_stale_test.go` (Pause/Resume/Cancel/Signal against a replica behind the leader: right after each other and right after Submit, meta and steps lagging separately; an unknown DAG is still `ErrDAGNotFound`)
  - `workflow/submit_atomic_test.go` (create failure, lost commit reply + retry, ctx canceled before/after commit, root enqueue failure, size limit)
  - `workflow/step_result_test.go` (a done step always has its result: failed result write leaves the step not done, duplicate success keeps the first result, replay repairs a missing result, stale commit retries)
  - `workflow/exclusive_test.go` (held while running/pausing/paused/StartPaused, takeover after done/failed/canceled or a missing holder, DeleteDAG frees, LatestForKey, several keys, submit hook, uncertain-commit retry, 50-way race)
  - `workflow/exit_state_test.go` (pure exit gate: not ready while any other step runs, decision after done/failed/cascade skip, cancel stragglers, final-status table, fence signal ignored, DAGs without exit handlers unchanged)
  - `workflow/exit_handler_test.go` (runs once after done/failed/cancel; Cancel of a paused DAG; Cancel after the decision; sweep repairs lost events and cancels stragglers; Cancel vs last completion, 200 rounds; Pause never holds it; dynamic rules; Submit validation; several handlers)
  - `workflow/terminal_guard_test.go` (late/contradictory completion reports leave terminal steps and final DAGs unchanged; finalize from stored steps; sweep finalizes a lost last completion; event Nak/Ack settlement)
  - `workflow/input_test.go` (#46: round trip, encoded at `WithInput`, encode error and oversized input write nothing, counts toward `MaxSubmitBatch`, raw rerun, uncertain-commit retry, hook sees `InputSize`, a leftover input key is ignored, `ContextDAG.Input` incl. nil receiver, `DeleteDAG`, `Debug` prints size only)
  - `workflow/snapshot_test.go` (#44: contract on Mem, Nats, the Nats watch fallback and a store without `SnapshotDAG`; undecodable meta/step/signal names its key; >1024 subjects falls back; lagging replica retries, gives up without `ErrDAGNotFound`; no-responders retry; final meta ⇒ every step terminal under concurrent writes; `DAGInfo`/`Debug` error on an undecodable step). `snapshot_bench_test.go`: `BenchmarkDAGRead` (old list path vs Snapshot vs watch)
  - `workflow/dispatch_test.go` (a running step always gets its task: publish failure puts it back and the redelivery dispatches it, also when the DAG is canceled meanwhile; stop mid-dispatch; the sweep sends a lost task in a running, pausing or finalizing DAG, once, never past the dedupe window, for an ended step or through an Enqueuer that can't dedupe)
  - `workflow/dynamic_finalize_test.go` (#62: a store whose `ListSteps` lists keys, then lets a step add a child and end, then reads values; step-added event, `maybeFinalize`, `decideExit` and the sweep's paused case never end the DAG with the child pending; `settledSteps`)
- **Integration** — real in-process NATS via `embed.StartNode`:
  - `client/enqueue_test.go` (lost ack via `testutil.Proxy.DropReplies` stores the task once and its Future resolves; stream back before the timeout; DefaultTimeout bounds the call; closed connection and Client.Close end it early)
  - `client/enqueue_id_test.go` (caller IDs: a repeat after a timeout, after the task finished and after a restart gets the first task's result; another client gets ErrResponseUnavailable; an ID reused after the window never returns the old result; 40 concurrent callers run the handler once; invalid IDs)
  - `workflow/store_create_test.go` (CreateDAG contract on Mem + Nats, input contract (round trip, rejected create writes none, recreate after delete; Nats: a leftover input key conflicts, a `p.step.q` input never overwrites step `q.input` of `p`), 1000-message cap, >50 concurrent batches, same-ID race, disabled flag, pinned ID after delete; exclusive key claims: stale claim writes nothing, takeover, CAS delete, no revision reuse after delete, takeover over a pinned ID's tombstones, key records never listed as DAGs)
  - `workflow/exclusive_nats_test.go` (Submit races on one key through NatsStore: first claim and takeover; delete + pinned resubmit)
  - `workflow/store_noresponders_test.go` (CreateDAG and CompleteStep retry `no responders` while the KV stream has no subjects, give up after `noRespondersRetryFor`, never retry an uncertain commit)
  - `workflow/resubmit_integration_test.go` (a pinned DAG deleted and resubmitted inside the dedupe window: every step runs once per submission; a task the deleted DAG left running does not complete the new DAG's step; sweeps don't run a resubmitted step twice)
  - `workflow/dynamic_finalize_integration_test.go` (#62: chains of 30 dynamic steps, each adding the next, with and without an exit handler: every DAG ends done with every step done)
  - `workflow/dispatch_integration_test.go` (scheduler dies between running and publish; task stream takes no tasks for 7s; sweeps of 3 schedulers never run a healthy step twice; lost ack through `NatsEnqueuer`)
  - `workflow/input_integration_test.go` (#46: a root and a dynamic step read the input from context, `DeleteDAG` removes the key, the input survives a server restart)
  - `workflow/exit_handler_integration_test.go` (Cancel while a step runs: the exit handler runs once after it, the DAG is finalizing meanwhile, the exclusive key is held until the DAG is final)
  - `worker/worker_test.go`, `workflow/integration_test.go`, `workflow/breakpoint_integration_test.go`, `workflow/signal_integration_test.go`, `workflow/scope_integration_test.go`
  - `workflow/store_complete_test.go` (CompleteStep contract on Mem + Nats: commits both, stale writes neither, never creates, empty result, wakes WatchResult)
  - `workflow/events_nats_settle_test.go` (NatsBus: a Nak'ed event is redelivered, every delivery carries the original `PublishedAt`)
  - `worker/maxdeliver_test.go` (worker-enforced MaxDeliver: policy above the cap, unlimited policy, completion write failing at the cap, undecided deliveries past the cap end the task without running it, durables unlimited)
  - `worker/heartbeat_test.go` (lease: long handler, dead worker, frozen connection via `testutil.Proxy`, Nak delay, drain, claim-durable AckWait)
  - `worker/startup_test.go` (a `Run` whose claim subscription fails at startup has taken no task)
- **Cluster integration** — 3-node in-process cluster:
  - `embed/cluster_test.go`
- **Cluster chaos e2e** (build tag `e2e`, excluded from `make test`) — every supported operation on a 3-node cluster at R=3, with node kill + restart injected mid-workflow:
  - `e2e/cluster_e2e_test.go`
  - `e2e/bucket_startup_race_e2e_test.go` (9 processes create the bucket at once on a fresh cluster, 5 rounds: converges to R=3 + atomic publish)
  - `e2e/atomic_submit_e2e_test.go` (900-step Submits across a KV stream-leader kill: every DAG complete or absent)
  - `e2e/exclusive_key_e2e_test.go` (a paused holder keeps its key while contenders hammer it through a leader kill; takeover race with the old leader down: one winner, no loser DAG)
  - `e2e/exit_handler_e2e_test.go` (KV stream leader killed between the last step's completion and the exit dispatch, natural end and after Cancel: the exit handler runs exactly once with the right outcome)
  - `e2e/control_ops_e2e_test.go` (back-to-back Submit/Pause/Resume/Cancel/Signal at R=3 read their own writes)
  - `e2e/snapshot_e2e_test.go` (#44 at R=3 with a follower restart: final meta ⇒ every step terminal from every node; read right after each create never `ErrDAGNotFound`; `BenchmarkSnapshotCluster`)
  - `e2e/enqueue_failover_e2e_test.go` (enqueue with no caller retry across 3 kills of the task stream's leader: no call fails, every task is stored once, also when a caller enqueues its own ID twice)
  - `e2e/dispatch_failover_e2e_test.go` (steps released while the task stream's leader is killed, 4 rounds: every DAG ends done, every exit handler runs once)
  - `e2e/lease_e2e_test.go` (heartbeat lease across a kill of the worker's node and of its consumer leader; dead-worker takeover)
  - The nightly runs them with `make test-e2e-patched`: nats-server with `e2e/patches/*.patch` applied (`e2e/patches/apply.sh` copies the module, patches it, and points an alternate go.mod at it via `-modfile`). Each patch fixes a race that is nats-server's own (nats-io/nats-server#8859: `applyStreamMsgOp` reads a map unlocked) and that `-race` would otherwise report. ebind's go.mod, `make test`, PR CI and users keep the stock server. A patch that stops applying after a nats-server bump fails the nightly on purpose: delete it if the upstream issue is fixed, else regenerate it. Never move a patch into go.mod: a `replace` there doesn't reach ebind's users.

Run patterns:
```sh
make test              # all tests with -race
make test-short        # unit-only
make test-count        # 3× runs (flake hunt)
make test-e2e          # cluster chaos e2e (~2 min, tag-gated)
make test-e2e-patched  # the same against nats-server with e2e/patches applied (what the nightly runs)
make examples          # run every example (each must exit 0 within 60s)
make cover             # HTML coverage
```

## Key invariants & gotchas

### Task envelope is immutable across redeliveries
`task.Task.Attempt` is NOT persisted into the envelope. The worker derives the true attempt count from `msg.Metadata().NumDelivered`. Never trust `t.Attempt` as a "set by the producer" value — it's set by the worker on ingestion.

### MaxDeliver is a worker-enforced cap; consumers are always unlimited
`worker.Options.MaxDeliver` defaults to -1 (no cap), so the RetryPolicy is
authoritative: per-task `RetryPolicy.MaximumAttempts` (or
`Options.DefaultRetryPolicy`, default 5 attempts) decides when a task
terminates (Term + DLQ). A positive `MaxDeliver` is an outer bound on
attempts that overrides an over-generous policy, and **the worker enforces
it, never NATS**: both the general and the claim durables are created with
`MaxDeliver: -1` (`configDrifted` moves an older finite durable to -1).
- `shouldRetry` returns false at `Attempt >= MaxDeliver`: a retryable failure
  at the cap's delivery is terminal, with the handler's own error kind.
- A delivery with `NumDelivered > MaxDeliver` (`failBeforeDispatch`) ends the
  task as failed with `task.ErrKindMaxDeliveries` without running the
  handler. That catches the deliveries no worker decided: a crash or a lost
  lease (AckWait expiry), a Nak after a failed completion write, a
  wrong-target Nak. Every delivery counts toward the cap.

Why (#54): with a consumer-level MaxDeliver, JetStream stops delivering after
the cap whatever the outcome. On the WorkQueue stream the unacked message then
stays until `TaskMaxAge`, invisible (the consumer shows nothing pending), no
failure is recorded, and its DAG step stays `running` forever. Raising the
consumer's MaxDeliver later does **not** release such a message (verified).
Never pass `Options.MaxDeliver` to a consumer config again. Rolling upgrade:
older workers reset the durable to their finite MaxDeliver on start, so the
strand stays possible until every worker runs this release.

### Workers pull only into a free slot
JetStream starts a message's AckWait clock the moment it delivers it, so the
worker never pulls a task it has no free slot for: each consumer loop
(`worker/pull.go`) acquires slots first, then fetches at most that many
messages (a no-wait batch over the free slots while a backlog drains, else a
long-poll on one slot). Never reintroduce a prefetching `Consume`, or a
`Fetch` larger than the slots held. A buffered message runs its AckWait clock through the queue wait as
well as the handler, so any backlog longer than AckWait makes JetStream
redeliver tasks that are still queued or running in the same worker
(`TestWorker_Backlog_NoDuplicateRuns`). Every worker runs at least two loops
on the shared slots (the general durable and its `worker:<id>` claim
durable). A loop long-polls only when no other loop is waiting for a slot;
otherwise it does a no-wait pull and backs off, so an empty long-poll can't
park the only slot at low Concurrency. Shutdown waits for the claim
refresher, then every loop, then handlers, so a late `wg.Add` can never race
`wg.Wait`.

### Run's startup is all-or-nothing
`Worker.Run` creates the general durable and every claim durable before it
starts any pull loop; after the first loop starts, `Run` returns only through
shutdown. Never start a loop before a setup step that can still fail: a
startup error would then cancel handlers already running (`Run`'s context is
their parent), Nak their tasks with a retry delay and redeliver them, so a
task ran twice and spent a retry. That happened in the nightly lease e2e: a
node kill timed out the second claim subscription while the first claim's
loop was running a task (`TestWorker_RunStartupFailure_TakesNoTask`). Claims
added later by the refresher still subscribe one by one, and a failure there
only leaves that claim for the next tick.

### Every delivery is held under a heartbeat lease
From just after the target check until settlement, `handle()` holds each
delivery under a lease (`worker/lease.go`) that heartbeats it every
`Options.HeartbeatInterval` (default AckWait/3), so AckWait only has to
cover a few missed heartbeats, not the slowest handler. Invariants:
- **Heartbeats are confirmed requests**, a `+WPI` sent with
  `nc.RequestWithContext` on `msg.Reply()`. Never switch to
  `msg.InProgress()`: it is a plain publish that nats.go buffers and reports
  as successful while disconnected, so a partitioned worker could never tell
  it had lost the task (`TestWorker_Heartbeat_FrozenConnectionLosesLease`).
- **Stop before settle.** Every `Ack`/`Nak`/`NakWithDelay`/`Term` goes
  through the lease, which stops the heartbeat goroutine and waits for it to
  exit first. A `+WPI` processed after `NakWithDelay` restarts the full
  AckWait and overrides the retry delay. Never settle via `msg` directly once
  the lease exists.
- **Loss is conservative and permanent.** The lease runs out at (send time of
  the last acknowledged heartbeat, or receipt) + AckWait, a lower bound for
  JetStream's redelivery. Once lost, a later reply never revives it. On loss
  the handler's context is canceled with cause `ErrLeaseLost`, and `handle()`
  skips the StepHook, the response and settlement: the redelivery owns the
  task.
- **Lease lifetime is not the run context.** Heartbeats continue while
  handlers drain after shutdown starts and end only when `Run` returns; a
  handler that outlives `ShutdownGrace` loses its lease and never settles.
- **Hung handlers keep their task forever.** A heartbeat proves the process
  is alive, not progress; bound handlers with a task `Deadline`.
- `claimConsumer` reuses an existing per-claim durable but updates it when
  its AckWait or MaxDeliver differ from `Options`, so a new AckWait reaches
  targeted tasks too.

AckWait is a consumer setting shared by every worker on a durable: in a
rolling upgrade, shorten it only after every worker heartbeats.

### Dedupe window
JetStream dedupe uses `Nats-Msg-Id`. For ad-hoc `client.Enqueue`, the ID is the task's uuid. For DAG steps, the ID is `<dag_id>:<step_id>`, or `<dag_id>:<step_id>:<run>` in a DAG with a pinned ID (next section) — this protects against duplicate-enqueues during scheduler races. The default dedupe window is **5 minutes**; long-polling tests should keep that in mind.

### A step's task ID is on its record
Every dispatch of one step must send the same ID, or the step runs twice. Two
DAGs must never share one, or JetStream drops the second one's task and its
step stays `running` forever: that happened to a DAG with a pinned ID
(`WithDAGID`) deleted and resubmitted inside the dedupe window. So Submit gives
each step of a pinned DAG a `StepRecord.TaskID` that ends in a run, a uuid per
Submit call. Invariants (`workflow/task_id.go`):
- **Dispatch the ID of the stored record** (`writeStatus` returns it), never
  one from a record read before the step became `running`, and never one
  derived from the meta. A scheduler older than the field sends the default ID
  and drops `task_id` when it marks the step running, because it rewrites the
  record without it. So the stored record names the ID in use in a mixed
  deployment too; the scheduler's own earlier read does not.
- **The run is not `DAGMeta.SubmitID`.** DAGs already in the store have a
  SubmitID and tasks sent under the default ID, so deriving the ID from it
  would send their steps a second time. It is also the same for every Submit of
  one `*DAG`: after `ErrSubmitUncertain`, `DeleteDAG` and another Submit, the
  tasks would be dropped again.
- **Generated DAG IDs keep the default form.** They can't be reused, and older
  schedulers derive the same ID.
- **A dynamic step takes the run of the task that adds it** (`taskRun`), not of
  the meta, which is a direct get.
- **The hook records only the step's own task** (`ownsTask`): a task the
  deleted DAG left behind would complete the new DAG's step with the old
  result. On a mismatch it asks the leader before it drops the outcome.
- **Rolling upgrade**: the fix works once the submitters and every worker have
  it. Until then a resubmit inside the window can still hang, and a step of a
  pinned DAG can run twice if an older scheduler finds it already marked
  running by a newer process between its own read and its write. Never release
  `resendPass` without this field (they are first released together): such a
  release would send every young running step of a pinned DAG a second time,
  under the default ID, next to a newer one.

### Enqueue retries under one task ID
A lost publish ack looks the same as a publish that never arrived, and every
`Enqueue` call makes a new uuid, so a caller's own retry stores a second task
that JetStream cannot recognize. `client.publishTask` therefore retries inside
the call (`natsretry.PublishTask`, which the scheduler's `NatsEnqueuer` shares), always with the same `Nats-Msg-Id`, until `Options.DefaultTimeout`
(default 10s). Invariants:
- **Never generate the ID inside the retry loop.**
- **`duplicate message id is in process` (10158) is retried, not returned**: it
  means our own earlier attempt is still committing.
- Only listed transient errors are retried (`natsretry.retryable`); a closed
  connection or a refused message fails at once. Client.Close ends the loop.
- An error after a lost ack says the task may have been stored. The timeout
  must stay below the stream's `DuplicateWindow`.

### Caller task IDs: a repeat's Future is settled from the stored state
`EnqueueOptions.ID` lets a caller repeat an enqueue after the timeout or a
restart. JetStream drops the repeat, so the queued task is the first one, with
the first one's `ReplyTo`; a Future that only waits could hang forever.
`resolveDuplicate` settles it. Invariants:
- **Order: register the waiter, read the queue, then read the stored
  response.** The worker publishes the response before it acks, so a task that
  has left the queue has its response stored already, if there is one. Never
  ack before `publishResponse`.
- **Another client's response is `ErrResponseUnavailable`, never a hang.** The
  same `Options.ClientID` after a restart gets the response.
- **`Response.EnqueuedAt` identifies the run.** Responses (1h) outlive the
  dedupe window (5m), so a reused ID can find the previous task's response.
- **No `:` in a caller's ID**: every DAG step's msg ID has one
  (`<dag_id>:<step_id>`, or that and `:<run>`) in the same stream, and a match
  would make JetStream drop the step.
- Several Futures may wait for one ID; `deliver` resolves all of them.

### A running step always has a task
Dispatch is two writes to two streams that nothing commits together: the step
record becomes `running` (first, because that CAS is what Cancel, Pause and
the breakpoints race against), then the task is published. A step left between
them had no task, and nothing looked at it again: the scheduler and the sweep
dispatch only pending steps. One ordinary failover of the task stream's leader
was enough to leave a DAG running, or finalizing, forever. Invariants
(`workflow/dispatch.go`):
- **A failed dispatch puts the step back to pending** (`putBackPending`, a CAS
  on the revision the running write returned), and the error reaches
  `settleEvent`, so the event is redelivered. Never return from a dispatch
  error with the step still running. It clears `StartedAt`, and cancels the
  step if the DAG was canceled meanwhile (the scheduler ignores canceled DAGs,
  so awaiters would hang).
- **Once a step is running its dispatch is finished**, on a context detached
  from the scheduler's (`detach`).
- **The sweep sends the tasks of running steps again** (`resendPass`), in
  running, pausing and finalizing DAGs: the repair for a process that died
  between the two writes. It can't tell such a step from a healthy one, so it
  relies on the msg-id dedupe (under the stored `TaskID`), and therefore (1) never sends for a step older
  than 4/5 of the task stream's `DuplicateWindow`, (2) reads the step from the
  leader first: a restarted server rebuilds its dedupe window only from
  messages still in the stream, so it no longer knows an acked task, (3) needs
  an Enqueuer that dedupes (`ResendingEnqueuer`; a plain one is never asked to
  send twice).
- **Known gap**: a crash there followed by no leader sweep for 4 minutes (every
  scheduler down, or `SweepInterval` too long) leaves the step running. So does
  a task lost later from the stream (purged, or expired by `TaskMaxAge`).

### Scheduler serialization
Within one scheduler instance, `mu` serializes event handling. Across instances, JetStream's durable consumer gives one delivery per event. The `LeaderElector` adds a third guard (non-leaders Nak) but is not required for correctness — KV CAS + dedupe suffice.

### Sweep on leader acquisition
When `IsLeader()` flips false→true, the scheduler sweeps all running DAGs and re-enqueues any stranded ready steps; it repeats every `SweepInterval` (60s) while leadership is held. It also sends the task of a running step that never got one ("A running step always has a task" above). In a running DAG it also finalizes the meta when every step is terminal (`maybeFinalize`): the repair for a lost last completion event. Defaults: 5s poll, 60s sweep timeout. Overlap-guarded.

### Terminal is final; a completion event is a wake-up, not the truth
A terminal step record (done, failed, skipped, canceled) and a final DAG meta
(done, failed, canceled) never change. Duplicate deliveries are normal, so a
late report that contradicts a stored outcome (a duplicate of a done step that
fails, #51) must change nothing. Enforced at every layer, each one enough on
its own:
- **Hook**: `casUpdateStatus` returns the status the record holds. A report
  that contradicts a stored terminal status publishes no event (and
  `OnStepDone` writes no result). A same-status replay still publishes: that
  recovers a crash between the status write and the publish.
- **Pure layer**: `MarkDone`/`MarkFailed`/`MarkSkipped` leave a step that is
  terminal with another status unchanged, and cascade nothing from it.
- **`persistStatus`** refuses any change to a terminal record, skipped
  included (a cascade from stale memory must not skip a done step).
  `persistSkipped` treats that refusal as "already ended", not an error.
- **`maybeFinalize`** writes only over a `running` meta, and decides from a
  fresh `ListSteps`, never the caller's in-memory state. A lagging read shows a
  step as not terminal yet, never as a wrong terminal status, so the worst
  case is no finalization now; the sweep finalizes later.
- **Every decision that ends a DAG's body reads through `settledSteps`**
  (`finalizeDAG`/`finalizeStored`, `maybeFinalize`, `decideExit`, the sweep's
  paused case). `ListSteps` is not a snapshot: NatsStore lists the keys, then
  gets each value, so a running step can add a dynamic step and end in
  between, and every step looks terminal (#62: DAG finalized done with the new
  step pending; with exit handlers the new step was canceled as a straggler).
  A dynamic step is stored before its parent is written done, so a second
  `ListSteps` after the first one's value reads has it; a step in the second
  read that the first lacks means "decide nothing now" (the step-added and
  completion events, or the sweep, decide later). Compare whole reads, never
  raw key lists: a deleted step key stays listed as a tombstone subject (a
  pinned DAG ID resubmitted after `DeleteDAG`). Never finalize from
  `loadState`'s state.

**Events are settled by outcome** (`settleEvent`): handled → Ack; failed →
Nak (redelivered after 1s) while the event is younger than
`Workflow.EventRetryWindow` (5m, from `Event.PublishedAt`, the JetStream
message timestamp); `ErrDAGNotFound`, an older event, or no `PublishedAt` →
Ack + log, and the sweep owns the repair. Before the #53 fix every event was acked
even when handling failed, so one store error on the leader lost it (#53).
Replay is safe because every transition an event drives is idempotent. Known
gap: the sweep re-enqueues and finalizes, but does not cascade-skip, so a
failed-step event dropped after the window leaves its pending dependents
pending.

### Breakpoints are computed gates; `Held`, BP gates and `BPFence` are independent
Per-step breakpoints are armed by matcher, at submit (`WithArmedBreakpoints`;
`WithActiveBreakpoints` labels are stored as `BeforeLabel`/`AfterLabel`
matchers in `DAGMeta.ArmedMatchers`) or at runtime (`ArmBreakpoints` /
`DisarmBreakpoints` CAS `ArmedMatchers` on meta), and gate scheduling inside the
pure layer: `ReadyToRun` refuses a pending step whose before-BP is armed,
`depsSatisfied` refuses dependents of a done step whose after-BP is armed. The
gate is computed from step identity (step ID, fn name, declared labels) ×
`ArmedMatchers` (plus the deprecated read-only `ActiveBreakpoints` of pre-v0.9.0
DAGs) × `BPFence` tokens, plus the monotonic `BPBefore`/`BPAfter = released`
flag written only by `ResumeBreakpoint`, `ReleaseMatching` and `ReleaseStep`
(all through `releaseInstance`, the one release path) — the persisted `blocked`
marks (`bp_before`/`bp_after`/`bp_blocked_at`) are advisory observability only,
never load-bearing. Resume is debugger "continue": the label stays armed; each
call releases only what is currently stopped. `ReleaseStep` releases one step
at one position and never pre-releases a step that has not reached its
breakpoint (that would silently consume a stop). Disarm never writes
`released` either, so disarm + re-arm stops a step again.

**Runtime arming: meta is the truth, `BPFence` is the dispatch guard.** Meta is
read through a direct get that may be stale, so a scheduler could miss a fresh
arm. Two rules close that, and the argument is on `ArmBreakpoints`:
(1) every dispatcher lists steps first and then reads meta from the stream
leader (`StateStore.GetMetaLatest`) before dispatching: `enqueueReady` (only
when something is ready), always in `onResumed` (disarm/release liveness) and
the sweep, and in `Submit` before the root loop; (2) arm commits meta, then
CAS-adds `b:<matcherKey>` to each matched pending step and `a:<upstream>` to the
pending dependents of a matched done step. `persistStatus` refuses
pending→running while a live token remains (a `b:` token yields to `BPBefore
released`, an `a:X` token to X's `BPAfter released`). Tokens are removed by
release (`b:` in the release CAS, `a:X` after X's release), by disarm, and by
the sweep repair `releaseOrphanedBPFences`; all three judge staleness by
reading the step first and meta from the leader second, and arm always rewrites
a token it finds (revision bump) so a concurrent prune loses its CAS. Dynamic
steps get no tokens: the leader meta read covers them.

The pause `Held` fence, the BP gates and `BPFence` are separate by design — DAG
`Resume` and the orphan-hold sweep touch only `Held`/`HeldAt`; BP releases,
arm and disarm touch only BP state and `BPFence`; they compose. Never merge
`Held` and `BPFence`. `StartPaused` uses only the pause fence: meta is created
paused and every step created `Held` (never create-then-hold, so no sweep sees
an unheld root), and Submit skips the root-enqueue loop. Workers older than
v0.10.0 ignore runtime arming: upgrade all of them first.

Breakpoint transitions are announced as **informational** `bp_hit`/`bp_resumed`
events (published best-effort by the advisory-mark CAS winner and by
`releaseInstance`; rendered live by `ebctl dag watch`). Schedulers Ack-drop
them — nothing load-bearing may ever depend on their delivery; the durable
truth is the step record (`dag bp ls`).

### Signals are the third fence; the record is the truth, the event is a wake-up
A step's `WaitSignals` (from `WaitForSignal` options ∪ `SignalRef` args, fixed
at Submit/StepOpts) gates it in the pure layer: `ReadyToRun` refuses a pending
step until every name has a durable `SignalRecord`. The gate is computed from
immutable config × the monotonic signal records — there are no advisory marks
at all. `Signal()` is CAS-first-publish-second: `kv.Create` the record (
first-wins, immutable — duplicates return `(false, nil)`), then ALWAYS publish
the `EventSignal` wake-up, even on duplicate, so a crash between write and
publish converges on retry; a lost publish is recovered by the leader sweep
(records are loaded by `loadState`, so `ReadyToRun` sees them). **First-wins
immutability is load-bearing**: duplicate step enqueues are collapsed by
msg-id dedupe, which requires every enqueue attempt to resolve the identical
payload — never add signal-overwrite semantics without redesigning that. A
`SigRef` arg is NOT a step dependency (distinct `__ebind_signal__` marker;
excluded from deps/cycles/cascade). The signal gate, the `Held` fence, the
BP gates and the `BPFence` tokens are four independent fences that compose — no
release path touches another fence's state. Terminal DAGs: `Signal` no-ops without writing;
`DeleteDAG` must delete signal records (a re-created pinned `WithDAGID` DAG
would inherit them). Roots get a signals snapshot at Submit (`dag.go`) since
they bypass the scheduler gate.

### Fragments: build-time composition; scopes namespace step IDs only
Reusable sub-graphs are plain functions over `workflow.Builder`, which `*DAG`
and the scopes from `Scope(name, opts...)` implement. They exist only while
building: a scope prefixes step IDs with `name/` and applies its options, and
everything else is the one DAG (one meta, one status, one cancel/pause, one
set of labels). There is no child-DAG lifecycle and no wire, KV or scheduler
change. Invariants:
- **Scope options apply outer, inner, then the step's own**, as plain
  StepOption calls through `addStep`. Single-value options are overridden by
  the step's own; list options accumulate. A scope's `WithStepRetry` beats the
  DAG's `WithRetry` because `addStep` applies the DAG default only when the
  policy is still nil.
- **Errors are deferred to `Submit`.** An invalid scope name or an empty local
  ID is recorded on the DAG (`buildErr`, first one wins) and returned by
  `Submit` before anything else, so fragment code has no error handling. A
  duplicate full ID still panics, like `DAG.Step`.
- **`Submit` checks every step ID before persisting anything**
  (`validateStepID`): `[-/_=.a-zA-Z0-9]`, no leading/trailing `.`, no `..`,
  not `meta`, not `*.meta`. Before v0.12.0 a bad ID failed at `PutStep`, after
  meta and earlier steps were already written. `meta`/`*.meta` collide with DAG
  meta keys in `ListDAGs` (the step key is `<dag>.step.<id>`). MemStore does no
  key validation, so this check is the only thing that makes MemStore tests
  reject bad IDs. Dynamic steps (`ContextDAG`) are not checked: an ID NATS
  rejects fails its single `PutStep` cleanly, but `meta`/`*.meta` still slip
  through there.
- **Scope names are `[A-Za-z0-9_=-]+`**: no `/` (a scope can't forge a nested
  path) and no `.` (KV key and subject token separator).
- **Signal names and breakpoint labels are not scoped.** Per-instance signals
  are explicit: `path.Join(b.Path(), name)`. Never auto-prefix them: signal
  names are an external contract (`Signal`, `ebctl dag signal`).
- **Builder is sealed** (unexported `sealedBuilder`): add methods freely. An
  in-handler builder over `ContextDAG` would record errors on its own
  concrete type; fragment code never sees errors.
- Step globs don't cross `/`; whole-scope stops use a label declared via scope
  options (`Scope(n, BreakBefore(n))`), not a new matcher kind.

### Submit order: validate, hooks, validate options, then claim
`DAG.Submit` validates structure (build errors, step IDs, cycles, per-step options) under `d.mu`, releases it, runs the `SubmitHook`s (they may do I/O; their options go after the caller's), validates the merged options, and only then re-takes the lock and sets `submitted` (re-checking it: two concurrent Submits of one `*DAG`, one wins). A hook or option error therefore persists nothing and leaves the DAG resubmittable. Hooks get a copy of the provisional meta (ID, Labels, DefaultPolicy, CreatedAt). Dynamic steps never pass through Submit; matchers armed by a hook still gate them.

### Submit is one atomic commit
`DAG.Submit` builds every record first, then commits the meta, all step
records and its exclusive key claims with one `StateStore.CreateDAG` call: on NatsStore a JetStream atomic
batch (`store_nats_batch.go`), each message create-only via
`Nats-Expected-Last-Subject-Sequence`. So no scheduler, sweep or reader ever
sees part of a DAG. Invariants:
- **Never add a pre-commit write outside the batch.** Anything a new feature
  must persist with the DAG (as the exclusive-key claims of #47 do) goes into
  `DAGCreate` and the same batch.
- **Create-only vs. tombstones.** A deleted key keeps its delete marker as last
  message, which expected sequence 0 rejects; on `wrong last sequence`
  CreateDAG reads every key from the leader once, and a live key is a real
  conflict while a tombstone is expected at its own sequence (pinned
  `WithDAGID` resubmitted after `DeleteDAG`).
- **Step revisions come from the commit ack**: a batch is stored as
  consecutive sequences ending at the ack's `seq`. Roots CAS from them, never
  a read-back.
- **Errors before the commit mean nothing was stored**: the server discards a
  batch that never commits. The commit's reply is awaited on a detached
  context; a lost reply is `ErrSubmitUncertain`, and a retry of the same
  `*DAG` recognizes its own commit through `DAGMeta.SubmitID` (uuid per
  `*DAG`, kept across retries). `submitted` is set only after a commit;
  `inFlight` guards concurrent Submits of one `*DAG`.
- **After the commit Submit returns nil.** Root dispatch runs on a detached
  context; a root whose enqueue fails goes back to pending (the scheduler and
  sweep only dispatch pending steps), and EventResumed wakes the scheduler.
- **Limits.** Server `max_batch_size` (1000 messages) caps a DAG at 999 steps (998 with an input)
  (`Workflow.MaxSubmitBatch`, checked before hooks: `ErrDAGTooLarge`). At most
  50 open batches per stream: `429 too many inflight` is retried with backoff.
- **Raw requests get no nats.go retries.** A batch is sent with core
  requests, not `jetstream.Publish`, so it misses nats.go's built-in retry of
  `no responders` (a server that does not know the stream's subject yet,
  right after the stream is created or during a leader change).
  `publishAtomicRetry` retries it for `noRespondersRetryFor` (2s), only
  before the commit (`retryNoResponders`): an error wrapped in
  `ErrSubmitUncertain` is never retried. Every transient retry lives in
  `publishAtomicRetry`, so CreateDAG and CompleteStep share them.
- **The flag.** `allow_atomic` lives on the bucket's stream, and
  `KeyValueConfig` cannot set it: anything calling `CreateOrUpdateKeyValue`
  resets it to false. `NewNatsStore` (`openOrCreateBucket`) creates the KV
  stream itself from `kvStreamConfig` with the flag already on, so processes
  starting together race only on an idempotent create and none writes the
  config (an update-after-create made every racer's `UpdateStream` time out:
  `TestBucketStartupRace`). It updates in place only for a bucket from an
  older release or a replica change, and verifies the flag stuck
  (nats-server < 2.12 drops it). `kvStreamConfig` must equal nats.go's
  CreateKeyValue config (`TestKVStreamConfig_MatchesCreateKeyValue` fails on
  drift after a nats.go upgrade). Releases before this one reset the flag on
  start: CreateDAG retries `atomic publish is disabled` briefly, then returns
  `ErrAtomicPublishDisabled`.

### Exclusive keys: claimed in the Submit batch, freed lazily
`Submit(..., ExclusiveKey(k))` (#47) adds one message per key to the
`CreateDAG` batch: the key record, expected at the revision Submit read. So a
DAG and its claims commit together or not at all, and no grace period or
release-on-failure exists or is needed. Invariants:
- **Both reads go to the leader.** `GetExclusiveKey` is a leader read, and so
  is the holder's meta (`GetMetaLatest`). A direct get could show a running
  holder as missing (take a held key) or the key at an old revision.
- **Held = holder meta not terminal** (running, pausing, paused). A terminal
  or missing holder means free; the key is taken over by CAS at its revision.
  Nothing writes the key when a DAG ends: freeing is computed, like the gates.
- **Revisions are never reused** (stream sequences on NATS; a store-wide
  counter in MemStore). A claim read before a `DeleteExclusiveKey` must fail
  against a claim made after it (ABA). Never reset a key revision to 1.
- **`expectTombstones` resolves only create-only messages** (`expect == 0`,
  not `anyRev`). A takeover message expected at a live revision is left
  alone: a mismatch there is a real conflict, never a tombstone.
- **A stale commit retries the claim only when the DAG ID is free**
  (`GetMetaLatest` → not found), up to `maxClaimAttempts`; a meta with our
  `SubmitID` is our own earlier commit (uncertain reply); any other meta is
  "DAG ID taken" (`ErrStaleRevision`). A key pointing to the submitting DAG's
  own ID is claimed without a status check so that recovery works.
- **The key's KV key must never look like a DAG key**: `_ebind.exclusive.=`
  plus base64url. The `=` keeps the last token from ever being `meta` (which
  `ListDAGs` would list as a DAG, `ExclusiveKey_NotListedAsDAG`).
- **`DeleteDAG` reads the meta's `ExclusiveKeys` first and releases the keys
  last** (after the meta, CAS, only keys still pointing to it). A crash in
  between leaves a key pointing to a missing DAG, which is free.
- Keys count toward `MaxSubmitBatch` (checked after hooks, since a hook may
  add keys).

### Exit handlers: the outcome is decided once, by a meta CAS
`ExitHandler()` steps (#45) run once after every other step ("body") is
terminal, whatever the outcome, Cancel included. Lifecycle, only for DAGs with
exit handlers (`DAGMeta.ExitHandlers`, fixed at Submit):
`running →(body terminal: scheduler/sweep decideExit) finalizing, Outcome=done|failed`;
`running|pausing|paused →(Cancel) finalizing, Outcome=canceled`;
`finalizing →(every step terminal: maybeFinalize) Outcome` (done becomes failed
if a non-optional exit handler did not end done). Invariants:
- **One decision.** Both arrows into finalizing are CAS writes on meta; the
  loser re-reads and stops. `Outcome` never changes after: every dispatch
  resolves `ExitOutcomeRef` from it, which is what keeps msg-id dedupe of the
  exit handler's enqueues valid (same reason signals are first-wins). Never
  derive the outcome at dispatch time.
- **Decide from stored records.** `decideExit` lists steps fresh (like
  `maybeFinalize`), never from a scheduler's in-memory state.
- **Pure gate** (`exitBlocks`): an exit handler is ready only under finalizing
  with every body step terminal; a body step is never ready under finalizing.
  Under finalizing the scheduler and sweep cancel pending body steps
  (`StragglersToCancel`: a step Cancel's list missed, a racing dynamic add).
  `cancelStep` returns the record it ends with: a step that started meanwhile
  must keep the exit handlers waiting.
- **Exit handlers are never Held.** `fencePendingSteps` and `StartPaused` skip
  them; Pause/Resume refuse finalizing. Holding one would strand it when a
  Pause loses its meta CAS to the decision (nothing releases holds under
  finalizing). Stop before clean-up with `BreakBefore`.
- **Old-worker fence.** Every exit handler carries `exitFenceSignal`
  (`__ebind/exit`) in WaitSignals; nothing delivers it, so a worker older than
  this feature never dispatches the step. New code skips that name in
  `signalBlocks`, `ComputeSignals` and `Debug`; `Signal` and Submit reject the
  `__ebind` prefix. A BPFence token can't do this: an older
  `pruneStaleFenceTokens` drops tokens it does not know. Older workers' Cancel
  still writes `canceled` over finalizing (exit handlers never run), so every
  worker must be upgraded before such DAGs are submitted.
- **Not terminal.** finalizing holds exclusive keys, accepts breakpoint arming,
  and refuses dynamic steps (`ErrDAGFinalizing`, or `ErrDAGCanceled` when the
  outcome is canceled). Exit handlers have no deps except `RefOrDefault` of
  body steps; nothing depends on them; dynamic steps can't be exit handlers.
- `enqueueReady` writes the running/skipped status it persists back into the
  in-memory state, so `advanceExit`'s second `enqueueReady` in the same pass
  does not dispatch a step twice.

### Operator tools open, never create-or-update
`NewFromNATS`/`NewNatsStore`/`NewNatsBus` use `CreateOrUpdate*`, which rewrites the whole bucket/stream config (replicas included) to whatever the caller passes. Only the deployment that owns the infrastructure (workers) may call them. `ebctl` and any other tool that attaches to a running deployment must use `OpenFromNATS` (`OpenNatsStore`/`OpenNatsBus`), which opens existing resources and errors if they are missing. Before v0.9 ebctl defaulted `--replicas 1` through the create path and silently scaled R=3 deployments to R=1. Regression test: `cmd/ebctl/open_only_test.go`.

### Waiting on DAG state: watch, never poll Get
`StateStore.WatchDAG` streams a DAG's meta + step records (snapshot, `Synced`, then every change). On NatsStore it is a KV `WatchFiltered` (ordered consumer), so it never sees the direct-get staleness below; a closed channel means "re-watch", and the fresh snapshot makes that restart-safe. `WaitForBreakpoint` is built on it and evaluates the computed gate (`ComputeBreakpoints`), never the advisory marks. MemStore's watch never blocks writers: a subscriber whose buffer fills is closed. `WatchDAG` is part of the `StateStore` interface and of `runStoreContract` (`runWatchDAGContract`, also run against NatsStore).

### Snapshot is for observation, never for decisions
`Snapshot` (#44, `DAGInfo` and `Debug` read through it) returns a DAG's meta,
steps and signals in one read. On NatsStore that is one batch direct get with
`multi_last`: the server reads it under the stream's `isolateMu`, up to the
last sequence, and an atomic batch commit takes the same lock, so the result is
one cut of the bucket (a final meta never comes with a step still running).
Invariants:
- **Any replica answers**, so the cut can be behind the leader. A missing meta
  is confirmed with `GetMetaLatest` and retried until a read has it
  (`snapshotCatchUpTimeout`); it is `ErrDAGNotFound` only when the leader has
  no meta either. `TestSnapshotReadAfterCreate` fails without that retry.
- **Never decide from it.** An old cut can show every step ended while the
  leader holds a new dynamic step, and the meta CAS would still succeed. Body-
  ending decisions keep reading through `settledSteps`.
- **Strict decoding**: an undecodable record is an error naming its key, never
  a missing record.
- **Fallbacks**: a read with more than 1024 subjects (413) or cut at the
  server's byte limit uses an ordered KV watch (a consumer per read, so not the
  default). `no responders` (direct-get subscriptions not up yet after a start)
  is retried for `noRespondersRetryFor`: the request is raw, so nats.go does
  not retry it.
- `DAGSnapshotter` is optional, not part of `StateStore`: other stores get the
  generic WatchDAG + ListSignals path.

### KV reads are direct-get — no read-your-writes
NATS JetStream KV `Get` is a *direct get*: hardcoded `AllowDirect: true` on the bucket stream, served by any in-sync replica via a queue group, not just the leader. A `Create`/`Update` commits at quorum (leader + 1 of 2 followers); the third replica applies a beat later. So a `Get` issued immediately after a write can be answered by a lagging replica and return a stale value — including `ErrKeyNotFound`/`ErrStepNotFound` for a key that definitely exists. The window is widest right after a node restart (the rejoined replica is back in the direct-get pool but a hair behind). **Never read-back-after-write to recover a revision** — `StateStore.PutStep`/`PutMeta` should return the new revision (as `kv.Create`/`kv.Update` do) and callers CAS from it directly. When a decision needs the latest meta (runtime
breakpoints, control calls), use `GetMetaLatest`, a leader read. Writes/CAS are strongly consistent (leader-served, quorum); only this relaxed read path needs care. See `workflow/dag.go::Submit` and the `Step_PutReturnsUsableRevision` store contract.

### Control calls decide from the leader
`Pause`, `Resume`, `Cancel` and `Signal` read meta with `GetMetaLatest`, and
the first three read each step they may write with `GetStepLatest`. A CAS only
catches a stale read that leads to a write; a stale read that leads to doing
nothing is silent. With direct gets, `Resume` right after `Pause` saw `running`,
took its idempotent branch and returned nil with the DAG still paused (~3% of
back-to-back calls at R=3), and a call right after `Submit` returned
`ErrDAGNotFound`. Invariants:
- **Never skip a step because of a listed value.** `ListSteps` takes keys from
  the leader but values from direct gets. Only a terminal record is known to be
  current; `Held` in either direction is not.
- `fencePendingSteps(trustHeld)`: `Pause` passes false. The scheduler passes
  true, since it runs on every completion of a draining DAG and one leader read
  per held step there would be costly.
- `GetStep`, `GetMeta` and `Snapshot` stay relaxed on purpose: status polling
  must not load the leader.

### A done step always has its result; the result never changes
`OnStepDone` commits the step record (`done`) and the result with one
`StateStore.CompleteStep`: on NatsStore an atomic batch of two messages, the
step CAS'd on its revision and the result a plain put (`batchMsg.anyRev`).
Before the #52 fix they were two writes, status first: a crash or a failed
result write between them left a `done` step with no result, and
`snapshotUpstream` then failed for the whole DAG. Invariants:
- **Never write a step's `done` status without its result** in the same
  commit. `PutResult` alone is only for repair.
- **A duplicate success keeps the stored result**: dependents may already have
  read it. The replay only repairs a missing result (a step completed by a
  worker older than this fix, which crashed between its two writes). That
  check is a direct-get `GetResult`, so right after another worker's commit it
  can miss the result and overwrite it with the duplicate's: rare, and only
  ever one successful result for another.
- **CompleteStep never creates a step** (expectedRev 0 is refused) and a lost
  CAS writes neither record.
- A lost commit reply is `ErrSubmitUncertain`: the hook errors, the worker
  Naks, and the redelivery finds the step done (replay) or still running
  (commits again).

### The DAG input: one more create-only record of the Submit batch
`WithInput(v)` (#46) encodes `v` at `New` and Submit commits it as
`<dag_id>.input` in the `CreateDAG` batch, after the steps (so step revisions
stay `first+1..first+n` from the commit ack) and before the exclusive key
claims. Invariants:
- **Never in the meta.** The meta is rewritten on every status change and read
  by every `ListDAGs`; only `DAGMeta.InputSize` lives there.
- **The meta decides whether a DAG has an input** (`GetInputRaw`): `InputSize
  == 0` is `ErrInputNotFound` without reading the key. An input key left by a
  `DeleteDAG` older than #46 must not become the input of a pinned ID
  resubmitted without one. `InputSize` is fixed at Submit, so a stale meta has
  it right; only a missing meta is re-read from the leader.
- **Create-only, never a plain put.** DAG IDs are not validated: the input key
  of DAG `p.step.q` is the key of step `q.input` of DAG `p`. A leftover input
  key therefore makes a pinned resubmit with an input fail (`ErrStaleRevision`).
- **`NatsStore.GetInput` re-reads a miss from the leader**: a lagging replica
  must never report a committed input as missing. The value never changes, so a
  hit is never stale.
- **`DeleteDAG` deletes the input before the meta** (meta last stays the rule).
- `Workflow.MaxInputBytes` (default 256 KiB, `ErrInputTooLarge` before
  anything is written); the input counts toward `MaxSubmitBatch`.
- `WriteDebug` prints only the size: inputs carry personal data and debug
  output ends up in logs. `DAGDebug.Input` and `ebctl dag input` carry the
  bytes.

### Failed-step error message persistence
On terminal failure the worker's `StepHook.OnStepFailed` writes both `error_kind` and `error_message` (the handler's `err.Error()`) into the step record, and carries them on the completion event so the scheduler's in-memory `MarkFailed` stays consistent. The message is truncated to `Workflow.MaxStepErrorBytes` (default `DefaultMaxStepErrorBytes` = 4096; **negative ⇒ store kind only**, the compliance opt-out). The step record is the durable, DAG-lifetime source for *why* a step failed (`ebctl dag step get`); the full untruncated `TaskError` also lives in `EBIND_DLQ` (7d) and `EBIND_RESP` (short). The hook persists the record *before* the DLQ publish, so a step showing `failed` always has its error available. Only terminal failures are recorded — mid-retry attempts write nothing (use `worker.Log` middleware to capture interim errors).

### CanonicalName instability
Do not rename or move a registered handler function in production deployments without an alias:
```go
task.MustRegister(reg, Foo, task.Alias("handlers.OldFooName"))
```
Old in-flight messages will resolve through the alias.

## Common tasks for AI agents

### Adding a new middleware
1. Implement the `worker.Middleware` signature — `func(next worker.Handler) worker.Handler`.
2. Add to a worker via `Options.Middleware` or `w.Use(...)`.
3. Write a unit test using `internal/testutil.SingleNode` — register a handler, enqueue via `client.Enqueue`, assert middleware side effects.

### Adding a new DAG feature
1. Start with pure logic in `workflow/state.go` or `workflow/ref.go` — 100% unit-testable, no NATS.
2. Wire into `workflow/scheduler.go` via `handleEvent` or a new sweep.
3. If a new envelope field: add to `task.Task` (and `client.EnqueueOptions` for producer-side plumbing).
4. Integration test in `workflow/integration_test.go` via the existing harness.

### Adding a new StateStore impl
1. Implement the full `StateStore` interface.
2. Write a test function `func TestXxxStore_Contract(t *testing.T) { runStoreContract(t, newXxxStore) }` — the existing contract in `workflow/store_test.go::runStoreContract` covers all required behaviors (CAS, list, watch).

## Changes that require careful review

- **Adding a field to `task.Task`** — wire format change; existing in-flight tasks decode with the new field zero-valued. OK for additive changes.
- **Changing `CanonicalName` derivation** — breaks all in-flight tasks. Don't.
- **Stream subject changes** — must be coordinated with consumer rebuilds.
- **KV key schema changes** — require a migration (stored records won't decode).

## Anti-patterns to avoid

- **Adding a mutex around the registry during dispatch.** Dispatch is read-only; `Registry.Get` is already `RWMutex`-protected.
- **Persisting `task.Task.Attempt`.** Don't — delivery count is authoritative from `msg.Metadata().NumDelivered`.
- **Calling `client.Enqueue` from inside a handler to enqueue the next step.** Use `workflow.FromContext(ctx).Step(...)` — it writes to KV, not directly to TASKS. The scheduler picks it up.
- **Bypassing `EnsureStreams`.** Every ebind deployment must call it once before starting workers/producers.

## When in doubt

1. Run `make test-count` — if something's racy, it'll surface.
2. Read the plan: `/home/eugene/.claude/plans/is-it-possible-in-kind-bird.md` — sections v1, v2, v2.1 explain the design decisions, not just what was built.
3. The `cmd/demo/main.go` is the minimum-viable integration of every component.
