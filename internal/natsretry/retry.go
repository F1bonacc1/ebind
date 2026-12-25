// Package natsretry repeats JetStream requests through failures that pass on
// their own, such as a stream leader change or a lost reply.
package natsretry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// A request waits at most this long for its reply before it is sent
	// again: long enough for a slow reply, short enough to leave time for
	// retries.
	maxAttempt = 2 * time.Second
	minAttempt = 500 * time.Millisecond

	backoffMin = 50 * time.Millisecond
	backoffMax = 500 * time.Millisecond
)

// JetStream API error codes that a retry can outlast.
const (
	// codeUnavailable: "JetStream system temporarily unavailable".
	codeUnavailable jetstream.ErrorCode = 10008
	// codeDuplicateInProcess: "duplicate message id is in process". An
	// earlier attempt has reached the server and is not committed yet.
	codeDuplicateInProcess jetstream.ErrorCode = 10158
)

// PublishTask publishes an encoded task and retries transient failures for up
// to timeout, or until stop is closed (nil: never). Every attempt carries the
// task's ID as Nats-Msg-Id, so when an earlier attempt was stored and only
// its ack was lost, JetStream drops the copy and acks it as a duplicate. The
// error says so when the task may have been stored all the same.
func PublishTask(ctx context.Context, js jetstream.JetStream, timeout time.Duration, stop <-chan struct{},
	id, subject string, body []byte) (*jetstream.PubAck, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var ack *jetstream.PubAck
	maybeStored, err := Do(ctx, timeout, stop, func(ctx context.Context) (err error) {
		ack, err = js.Publish(ctx, subject, body, jetstream.WithMsgID(id))
		return err
	})
	if err != nil && maybeStored {
		return nil, fmt.Errorf("%w (no ack for task %s: it may have been stored and may still run)", err, id)
	}
	return ack, err
}

// Do runs op until it succeeds, fails permanently, ctx ends or stop is
// closed. The caller bounds ctx by timeout; each attempt gets its own share
// of it. maybeDone reports whether any attempt ended with its outcome
// unknown.
func Do(ctx context.Context, timeout time.Duration, stop <-chan struct{}, op func(ctx context.Context) error) (maybeDone bool, last error) {
	perAttempt := min(max(timeout/4, minAttempt), maxAttempt)
	backoff := backoffMin
	for {
		actx, cancel := context.WithTimeout(ctx, perAttempt)
		err := op(actx)
		cancel()
		if err == nil {
			return maybeDone, nil
		}
		maybeDone = maybeDone || outcomeUnknown(err)
		if last == nil || ctx.Err() == nil {
			// Once time is up, the final attempt was cut short: the error
			// before it says more about what is wrong.
			last = err
		}
		if !retryable(err) {
			return maybeDone, last
		}
		select {
		case <-ctx.Done():
			return maybeDone, last
		case <-stop:
			return maybeDone, last
		case <-time.After(backoff):
			backoff = min(2*backoff, backoffMax)
		}
	}
}

// retryable reports whether sending the same request again can succeed.
// Anything not listed (a closed connection, an oversized payload, a stream
// that refuses the message) fails the same way every time.
func retryable(err error) bool {
	var api *jetstream.APIError
	if errors.As(err, &api) {
		return api.ErrorCode == codeUnavailable || api.ErrorCode == codeDuplicateInProcess
	}
	return outcomeUnknown(err) ||
		errors.Is(err, jetstream.ErrNoStreamResponse) || // no server leads the stream now
		errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, nats.ErrReconnectBufExceeded)
}

// outcomeUnknown reports whether the request may have taken effect despite
// err: it was sent and its reply did not come, or the server is still storing
// the message.
func outcomeUnknown(err error) bool {
	var api *jetstream.APIError
	if errors.As(err, &api) {
		return api.ErrorCode == codeDuplicateInProcess
	}
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, nats.ErrDisconnected)
}
