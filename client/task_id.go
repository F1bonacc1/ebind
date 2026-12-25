package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
)

var (
	// ErrInvalidTaskID is returned for an EnqueueOptions.ID that is too long
	// or has a character outside [-/_=a-zA-Z0-9].
	ErrInvalidTaskID = errors.New("ebind: invalid task ID")

	// ErrResponseUnavailable is what a Future returns when its task was
	// already enqueued under the same EnqueueOptions.ID and the response does
	// not come to this client: the task was enqueued by a client with another
	// Options.ClientID or with SkipResponse, or the response has expired. The
	// task itself is not affected: it runs, or ran, once.
	ErrResponseUnavailable = errors.New("ebind: task was already enqueued and its response is not available to this client")
)

const maxTaskIDLen = 256

// validateTaskID checks a caller's task ID. The ID becomes one token of the
// response subject, hence no '.', '*', '>' or space. ':' is refused because
// every DAG step's task ID has one ("<dag_id>:<step_id>", or that and
// ":<run>") and goes to the same stream: a caller's task with such an ID would
// make JetStream drop the step.
func validateTaskID(id string) error {
	if len(id) > maxTaskIDLen {
		return fmt.Errorf("%w: %d bytes, at most %d allowed", ErrInvalidTaskID, len(id), maxTaskIDLen)
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '/', c == '_', c == '=':
		default:
			return fmt.Errorf("%w: %q: character %q not allowed (want [-/_=a-zA-Z0-9])", ErrInvalidTaskID, id, c)
		}
	}
	return nil
}

// resolveDuplicate settles the Future of an enqueue that JetStream recognized
// as a copy of an earlier one. The earlier task's response may have arrived
// already, or go to the subject of another client.
//
// The order matters: fut is registered, then the queue is read, then the
// stored response. A worker publishes the response before it acks the task, so
// when the task has left the queue its response is already stored, if there is
// one; when it is still queued, a response not found here reaches fut through
// the consumer. Both reads go to the stream leader (no AllowDirect).
func (c *Client) resolveDuplicate(ctx context.Context, fut *Future, replyTo string, seq uint64) error {
	_, err := c.retry(ctx, func(ctx context.Context) error {
		queued, err := c.queuedTask(ctx, seq)
		if err != nil {
			return err
		}
		if queued == nil || queued.ReplyTo == replyTo {
			resp, err := c.storedResponse(ctx, replyTo)
			if err != nil {
				return err
			}
			if resp != nil && !fromEarlierRun(resp, queued) {
				c.deliver(resp)
				return nil
			}
			if queued != nil {
				return nil // its response is still to come
			}
		}
		c.dropWaiter(fut)
		fut.err = ErrResponseUnavailable
		return nil
	})
	if err != nil {
		return fmt.Errorf("task %s is stored, but looking up its response failed (enqueue again with the same ID): %w", fut.id, err)
	}
	return nil
}

// fromEarlierRun reports whether resp answers an older task than the queued
// one: responses outlive the dedupe window, after which an ID can be reused.
// Workers older than Response.EnqueuedAt leave it zero, which can't be told.
func fromEarlierRun(resp *task.Response, queued *task.Task) bool {
	return queued != nil && !resp.EnqueuedAt.IsZero() && !resp.EnqueuedAt.Equal(queued.EnqueuedAt)
}

// storedResponse returns the last response stored on replyTo, or nil.
func (c *Client) storedResponse(ctx context.Context, replyTo string) (*task.Response, error) {
	s, err := c.js.Stream(ctx, stream.ResponseStream)
	if err != nil {
		return nil, err
	}
	m, err := s.GetLastMsgForSubject(ctx, replyTo)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var resp task.Response
	if err := json.Unmarshal(m.Data, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &resp, nil
}

// queuedTask returns the task stored at seq, or nil once it has left the queue.
func (c *Client) queuedTask(ctx context.Context, seq uint64) (*task.Task, error) {
	s, err := c.js.Stream(ctx, stream.TaskStream)
	if err != nil {
		return nil, err
	}
	m, err := s.GetMsg(ctx, seq)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t task.Task
	if err := json.Unmarshal(m.Data, &t); err != nil {
		return nil, fmt.Errorf("decode task: %w", err)
	}
	return &t, nil
}

// newFuture registers a Future for a task ID. Several can wait for one ID.
func (c *Client) newFuture(id string) *Future {
	f := &Future{id: id, ch: make(chan *task.Response, 1)}
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if c.waiters == nil {
		c.waiters = map[string][]*Future{}
	}
	c.waiters[id] = append(c.waiters[id], f)
	return f
}

// dropWaiter unregisters f only, not other Futures for the same ID.
func (c *Client) dropWaiter(f *Future) {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	fs := c.waiters[f.id]
	for i := range fs {
		if fs[i] == f {
			fs = append(fs[:i:i], fs[i+1:]...)
			break
		}
	}
	if len(fs) == 0 {
		delete(c.waiters, f.id)
	} else {
		c.waiters[f.id] = fs
	}
}

// deliver resolves every Future waiting for the response's task. Each leaves
// the registry with it, so its one-slot channel gets at most one response.
func (c *Client) deliver(resp *task.Response) {
	c.waitersMu.Lock()
	fs := c.waiters[resp.TaskID]
	delete(c.waiters, resp.TaskID)
	c.waitersMu.Unlock()
	for _, f := range fs {
		f.ch <- resp
	}
}
