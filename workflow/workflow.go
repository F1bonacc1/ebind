package workflow

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Workflow bundles the three IO dependencies (store, bus, enqueuer) plus an optional
// leader elector for the scheduler loop. DAG.Submit takes one; Scheduler.Run uses one.
type Workflow struct {
	Store    StateStore
	Bus      EventBus
	Enq      Enqueuer
	Elector  LeaderElector // nil ⇒ always leader
	NakDelay time.Duration // default 1s; used by scheduler when non-leader sees an event

	// SweepCheckInterval is the cadence at which the scheduler polls IsLeader().
	// On a false→true leadership edge it runs a sweep immediately. Default 5s.
	SweepCheckInterval time.Duration
	// SweepInterval is the cadence of periodic repair sweeps while this node
	// stays leader (stranded-step enqueue, pausing→paused recovery,
	// paused finalize, orphaned-hold release). A sweep lists every DAG meta
	// and every step of each non-terminal DAG, so this bounds the steady-state
	// repair cost; keep it well above SweepCheckInterval, and well below the
	// task stream's DuplicateWindow (default 5m): a step whose scheduler died
	// before enqueueing its task is repaired only within that window. Default
	// 60s.
	SweepInterval time.Duration
	// SweepTimeout is the max wall-clock a single sweep may take. Default 60s.
	SweepTimeout time.Duration

	// MaxStepErrorBytes bounds the failed-step error message persisted into the
	// step record (and carried on completion events). 0 ⇒ DefaultMaxStepErrorBytes;
	// negative ⇒ persist no message, keeping only the error kind. The full
	// message always remains available in the DLQ entry and the response stream.
	MaxStepErrorBytes int

	// MaxSubmitBatch is the most records one Submit may commit: the meta,
	// one per step, the input (WithInput) and one per exclusive key, all in
	// a single atomic batch. A larger DAG fails with
	// ErrDAGTooLarge before anything is written. 0 ⇒ DefaultMaxSubmitBatch.
	// Raising it only helps if the NATS server's max_batch_size (JetStream
	// limits) is raised as well.
	MaxSubmitBatch int

	// MaxInputBytes bounds the JSON size of a DAG's input (WithInput). A
	// larger input fails Submit with ErrInputTooLarge before anything is
	// written. 0 ⇒ DefaultMaxInputBytes. Raising it past the NATS server's
	// max_payload (1 MiB by default) only moves the failure to the commit.
	MaxInputBytes int

	// EventRetryWindow bounds how long the scheduler redelivers an event whose
	// handling keeps failing (a store or enqueue error, typically during a
	// restart or leader change). Inside the window the event is Nak'ed and
	// handled again; after it, the event is acked and logged, and the leader
	// sweep owns the repair. Measured from Event.PublishedAt; an event with
	// no PublishedAt (a custom EventBus that does not set it) is never
	// redelivered. 0 ⇒ DefaultEventRetryWindow.
	EventRetryWindow time.Duration

	// Logger receives scheduler errors (events whose handling failed).
	// nil ⇒ slog.Default().
	Logger *slog.Logger

	hooksMu     sync.RWMutex
	submitHooks []SubmitHook
}

// DefaultEventRetryWindow is Workflow.EventRetryWindow's default.
const DefaultEventRetryWindow = 5 * time.Minute

func (wf *Workflow) eventRetryWindow() time.Duration {
	if wf.EventRetryWindow > 0 {
		return wf.EventRetryWindow
	}
	return DefaultEventRetryWindow
}

func (wf *Workflow) logger() *slog.Logger {
	if wf.Logger != nil {
		return wf.Logger
	}
	return slog.Default()
}

// DefaultMaxSubmitBatch is Workflow.MaxSubmitBatch's default: nats-server's
// default max_batch_size for atomic batch publish, so a DAG of up to 999
// steps commits in one Submit.
const DefaultMaxSubmitBatch = 1000

func (wf *Workflow) maxSubmitBatch() int {
	if wf.MaxSubmitBatch > 0 {
		return wf.MaxSubmitBatch
	}
	return DefaultMaxSubmitBatch
}

// SubmitHook adds submit options to every DAG submitted through a Workflow,
// so a decision such as "arm breakpoints on DAGs labeled debug" lives in one
// place instead of at every Submit call site. It runs inside Submit, before
// anything is persisted, and receives the DAG's provisional meta: ID, Labels,
// DefaultPolicy and CreatedAt are set; Status and the armed breakpoints are
// not, since the hook's options decide them. The meta is a copy; changing it
// has no effect.
//
// The returned options are applied after the caller's options, so a hook can
// add matchers or StartPaused but cannot remove what the caller armed.
// Returning an error fails the Submit with nothing persisted; the same *DAG
// can be submitted again. A hook may do I/O and should honor ctx.
//
// Dynamic steps (FromContext) never pass through Submit: arm them with
// matchers, which the scheduler evaluates for every step of the DAG.
type SubmitHook func(ctx context.Context, meta DAGMeta) ([]SubmitOption, error)

// UseSubmitHook registers h to run on every later Submit through this
// Workflow, after the hooks registered before it. Safe to call at any time,
// including concurrently with Submit; a Submit already running uses the hooks
// registered when it started.
func (wf *Workflow) UseSubmitHook(h SubmitHook) {
	wf.hooksMu.Lock()
	defer wf.hooksMu.Unlock()
	wf.submitHooks = append(wf.submitHooks, h)
}

func (wf *Workflow) submitHookList() []SubmitHook {
	wf.hooksMu.RLock()
	defer wf.hooksMu.RUnlock()
	return slices.Clone(wf.submitHooks)
}

// NewWorkflow constructs a Workflow with the three dependencies. Defaults:
// Elector = always-leader, NakDelay = 1s.
func NewWorkflow(store StateStore, bus EventBus, enq Enqueuer) *Workflow {
	return &Workflow{Store: store, Bus: bus, Enq: enq, Elector: alwaysLeader{}, NakDelay: time.Second}
}

// WithElector replaces the default always-leader elector.
func (wf *Workflow) WithElector(le LeaderElector) *Workflow {
	wf.Elector = le
	return wf
}

// Hook returns a worker.StepHook that persists step outcomes to the store and
// publishes completion events to the bus. Wire it into worker.Options.StepHook.
func (wf *Workflow) Hook() *StepHook {
	return &StepHook{store: wf.Store, bus: wf.Bus, maxErrBytes: wf.MaxStepErrorBytes, log: wf.logger()}
}

// RunScheduler drives the scheduler loop — subscribes to completion events,
// processes ready steps, applies state transitions. Blocks until ctx is canceled.
func (wf *Workflow) RunScheduler(ctx context.Context) error {
	s := &Scheduler{wf: wf}
	return s.Run(ctx)
}
