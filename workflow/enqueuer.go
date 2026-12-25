package workflow

import (
	"context"
	"time"

	"github.com/f1bonacc1/ebind/task"
)

// Enqueuer is the narrow interface used by the scheduler to place a ready step
// on the TASKS stream. Keeps scheduler logic decoupled from NATS specifics —
// tests pass a capture fake, production wires to JetStream via Workflow.NewFromNATS.
type Enqueuer interface {
	Enqueue(ctx context.Context, envelope task.Task) error
}

// ResendingEnqueuer is an Enqueuer that recognizes a task it already has by
// its ID. With one, the sweep repairs a step whose scheduler died between
// marking it running and enqueueing its task: it sends the task again, which
// changes nothing if the first one arrived. An Enqueuer without it leaves
// such a step running. NatsEnqueuer implements it.
type ResendingEnqueuer interface {
	Enqueuer
	// Resend enqueues t unless a task with the same ID was enqueued within
	// the last DedupeWindow. It reports whether t was enqueued.
	Resend(ctx context.Context, t task.Task) (enqueued bool, err error)
	// DedupeWindow is how long Resend recognizes a task.
	DedupeWindow(ctx context.Context) (time.Duration, error)
}

// LeaderElector is the user-provided contract for gating scheduler processing.
// Every worker starts a scheduler loop; only the current leader drives state
// mutations to avoid races during failover. nil means "always leader."
type LeaderElector interface {
	IsLeader() bool
}

// alwaysLeader is the default elector (no gating — useful for single-node setups).
type alwaysLeader struct{}

func (alwaysLeader) IsLeader() bool { return true }
