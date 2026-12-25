package client

import (
	"context"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/internal/natsretry"
)

// DefaultEnqueueTimeout is how long an enqueue keeps trying when
// Options.DefaultTimeout is not set.
const DefaultEnqueueTimeout = 10 * time.Second

// publishTask publishes an encoded task and retries transient failures until
// the client's timeout, always under the task's one ID. Without
// EnqueueOptions.ID only this retry is safe: calling Enqueue again makes a
// new task with a new ID.
func (c *Client) publishTask(ctx context.Context, id, subject string, body []byte) (*jetstream.PubAck, error) {
	return natsretry.PublishTask(ctx, c.js, c.timeout, c.closed, id, subject, body)
}

// retry runs op until it succeeds, fails permanently, ctx ends or the client
// is closed. Each attempt gets its own share of the client's timeout.
func (c *Client) retry(ctx context.Context, op func(ctx context.Context) error) error {
	_, err := natsretry.Do(ctx, c.timeout, c.closed, op)
	return err
}
