package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// DefaultEnqueueTimeout is how long an enqueue keeps trying when
// Options.DefaultTimeout is not set.
const DefaultEnqueueTimeout = 10 * time.Second

const (
	// A publish waits at most this long for its ack before it is sent again:
	// long enough for a slow ack, short enough to leave time for retries.
	maxPublishAttempt = 2 * time.Second
	minPublishAttempt = 500 * time.Millisecond

	publishBackoffMin = 50 * time.Millisecond
	publishBackoffMax = 500 * time.Millisecond
)

// JetStream API error codes that a retry can outlast.
const (
	// codeUnavailable: "JetStream system temporarily unavailable".
	codeUnavailable jetstream.ErrorCode = 10008
	// codeDuplicateInProcess: "duplicate message id is in process". An
	// earlier attempt has reached the server and is not committed yet.
	codeDuplicateInProcess jetstream.ErrorCode = 10158
)

// publishTask publishes an encoded task and retries transient failures until
// the client's timeout. Every attempt carries the task's ID as Nats-Msg-Id,
// so when an earlier attempt was stored and only its ack was lost, JetStream
// drops the copy and acks it. Only this loop can retry safely: a caller who
// calls Enqueue again makes a new task with a new ID.
func (c *Client) publishTask(id, subject string, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	perAttempt := min(max(c.timeout/4, minPublishAttempt), maxPublishAttempt)
	backoff := publishBackoffMin
	maybeStored := false
	var last error
	for {
		err := c.publishOnce(ctx, perAttempt, id, subject, body)
		if err == nil {
			return nil
		}
		maybeStored = maybeStored || outcomeUnknown(err)
		if last == nil || ctx.Err() == nil {
			// Once time is up, the final attempt was cut short: the error
			// before it says more about what is wrong.
			last = err
		}
		if !retryablePublish(err) {
			break
		}
		select {
		case <-ctx.Done():
		case <-c.closed:
		case <-time.After(backoff):
			backoff = min(2*backoff, publishBackoffMax)
			continue
		}
		break
	}
	if maybeStored {
		return fmt.Errorf("%w (no ack for task %s: it may have been stored and may still run)", last, id)
	}
	return last
}

func (c *Client) publishOnce(ctx context.Context, timeout time.Duration, id, subject string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := c.js.Publish(ctx, subject, body, jetstream.WithMsgID(id))
	return err
}

// retryablePublish reports whether sending the same publish again can
// succeed. Anything not listed (a closed connection, an oversized payload, a
// stream that refuses the message) fails the same way every time.
func retryablePublish(err error) bool {
	var api *jetstream.APIError
	if errors.As(err, &api) {
		return api.ErrorCode == codeUnavailable || api.ErrorCode == codeDuplicateInProcess
	}
	return outcomeUnknown(err) ||
		errors.Is(err, jetstream.ErrNoStreamResponse) || // no server leads the stream now
		errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, nats.ErrReconnectBufExceeded)
}

// outcomeUnknown reports whether the task may have been stored despite err:
// the publish was sent and its ack did not come, or the server is still
// storing it.
func outcomeUnknown(err error) bool {
	var api *jetstream.APIError
	if errors.As(err, &api) {
		return api.ErrorCode == codeDuplicateInProcess
	}
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, nats.ErrDisconnected)
}
