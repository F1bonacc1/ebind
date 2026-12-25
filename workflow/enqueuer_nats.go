package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/internal/natsretry"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
)

// enqueueRetryFor bounds one Enqueue, retries included. Long enough for the
// task stream to elect a new leader; short, because the scheduler handles no
// other event meanwhile.
const enqueueRetryFor = 5 * time.Second

// NatsEnqueuer publishes a task.Task envelope to the TASKS stream.
// The envelope is marshaled and sent with Nats-Msg-Id = task.ID for dedupe.
type NatsEnqueuer struct {
	js jetstream.JetStream
}

func NewNatsEnqueuer(js jetstream.JetStream) *NatsEnqueuer { return &NatsEnqueuer{js: js} }

var _ ResendingEnqueuer = (*NatsEnqueuer)(nil)

// Enqueue publishes t, retrying transient failures for a few seconds under
// the task's one ID: a lost ack then ends as a duplicate, not as an error.
func (e *NatsEnqueuer) Enqueue(ctx context.Context, t task.Task) error {
	_, err := e.publish(ctx, t)
	return err
}

// Resend implements ResendingEnqueuer.
func (e *NatsEnqueuer) Resend(ctx context.Context, t task.Task) (bool, error) {
	ack, err := e.publish(ctx, t)
	if err != nil {
		return false, err
	}
	return !ack.Duplicate, nil
}

// DedupeWindow implements ResendingEnqueuer: the task stream's duplicate
// window (stream.Config.DuplicateWindow).
func (e *NatsEnqueuer) DedupeWindow(ctx context.Context) (time.Duration, error) {
	s, err := e.js.Stream(ctx, stream.TaskStream)
	if err != nil {
		return 0, fmt.Errorf("workflow: task stream: %w", err)
	}
	return s.CachedInfo().Config.Duplicates, nil
}

func (e *NatsEnqueuer) publish(ctx context.Context, t task.Task) (*jetstream.PubAck, error) {
	body, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("workflow: marshal task: %w", err)
	}
	return natsretry.PublishTask(ctx, e.js, enqueueRetryFor, nil, t.ID, stream.TaskPublishSubject(t.Name, t.Target), body)
}
