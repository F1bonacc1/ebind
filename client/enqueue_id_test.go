package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/f1bonacc1/ebind/client"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
)

// finish does what a worker does with the only queued task: publish the
// response, then remove the task from the queue.
func (e *env) finish(t *testing.T, result string) {
	t.Helper()
	ctx := context.Background()
	tasks := e.stored(t)
	if len(tasks) != 1 {
		t.Fatalf("%d tasks queued, want 1", len(tasks))
	}
	if tasks[0].ReplyTo != "" {
		body, err := json.Marshal(task.Response{TaskID: tasks[0].ID, EnqueuedAt: tasks[0].EnqueuedAt, Result: json.RawMessage(result)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.js.Publish(ctx, tasks[0].ReplyTo, body); err != nil {
			t.Fatal(err)
		}
	}
	s, err := e.js.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
}

// newClient connects one more client, as a restarted process would.
func (e *env) newClient(t *testing.T, clientID string) *client.Client {
	t.Helper()
	nc, err := nats.Connect(e.proxy.URL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	c, err := client.New(context.Background(), nc, client.Options{ClientID: clientID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func enqueueID(t *testing.T, c *client.Client, id string) *client.Future {
	t.Helper()
	fut, err := client.EnqueueOpts(c, double, client.EnqueueOptions{ID: id}, 21)
	if err != nil {
		t.Fatalf("EnqueueOpts(ID %q): %v", id, err)
	}
	if fut.ID() != id {
		t.Fatalf("Future.ID() = %q, want %q", fut.ID(), id)
	}
	return fut
}

// await fails the test if fut hangs, rather than waiting for the result.
func await(t *testing.T, fut *client.Future) (int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := client.Await[int](ctx, fut)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the Future never resolved")
	}
	return got, err
}

func want42(t *testing.T, fut *client.Future) {
	t.Helper()
	if got, err := await(t, fut); err != nil || got != 42 {
		t.Fatalf("Await = %d, %v; want 42", got, err)
	}
}

// The call timed out, but the task was stored. Enqueuing again with the same
// ID keeps one task and gives a working Future.
func TestEnqueueID_RetryAfterTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{DefaultTimeout: 600 * time.Millisecond})
	e.proxy.DropReplies(true)
	if _, err := client.EnqueueOpts(e.cli, double, client.EnqueueOptions{ID: "order-1"}, 21); err == nil {
		t.Fatal("EnqueueOpts succeeded with every ack lost")
	}
	e.proxy.DropReplies(false)
	fut := enqueueID(t, e.cli, "order-1")
	if tasks := e.stored(t); len(tasks) != 1 || tasks[0].ID != "order-1" {
		t.Fatalf("stored %+v, want one task order-1", tasks)
	}
	e.finish(t, `42`)
	want42(t, fut)
}

// The task may finish before the retry: its response came while nobody waited
// for it, and the retry's Future must still get it.
func TestEnqueueID_RetryAfterTaskFinished(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{DefaultTimeout: 600 * time.Millisecond})
	e.proxy.DropReplies(true)
	if _, err := client.EnqueueOpts(e.cli, double, client.EnqueueOptions{ID: "order-1"}, 21); err == nil {
		t.Fatal("EnqueueOpts succeeded with every ack lost")
	}
	e.proxy.DropReplies(false)
	e.finish(t, `42`)
	time.Sleep(200 * time.Millisecond) // the client drops the response: no waiter
	want42(t, enqueueID(t, e.cli, "order-1"))
	if n := len(e.stored(t)); n != 0 {
		t.Fatalf("%d tasks queued after the retry, want 0: the task has already run", n)
	}
}

// A restarted process that keeps its ClientID gets the response, whether the
// task is still queued or has finished.
func TestEnqueueID_RetryAfterRestart(t *testing.T) {
	t.Parallel()
	for _, finished := range []bool{false, true} {
		e := newEnv(t, client.Options{ClientID: "billing"})
		enqueueID(t, e.cli, "order-1")
		e.cli.Close()
		e.nc.Close()
		if finished {
			e.finish(t, `42`)
		}
		fut := enqueueID(t, e.newClient(t, "billing"), "order-1")
		if !finished {
			e.finish(t, `42`)
		}
		want42(t, fut)
	}
}

// The response of a task that another client enqueued never comes here: the
// Future says so at once instead of hanging.
func TestEnqueueID_ResponseGoesElsewhere(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, e *env, when string) {
		fut := enqueueID(t, e.newClient(t, "other"), "order-1")
		if _, err := await(t, fut); !errors.Is(err, client.ErrResponseUnavailable) {
			t.Fatalf("%s: Await error = %v, want ErrResponseUnavailable", when, err)
		}
	}
	e := newEnv(t, client.Options{ClientID: "first"})
	fut := enqueueID(t, e.cli, "order-1")
	check(t, e, "queued")
	e.finish(t, `42`)
	check(t, e, "finished")
	want42(t, fut) // the client that enqueued it still gets the response

	// Enqueued fire-and-forget: there is no response at all.
	if _, err := client.EnqueueOpts(e.cli, double, client.EnqueueOptions{ID: "order-2", SkipResponse: true}, 21); err != nil {
		t.Fatal(err)
	}
	if _, err := await(t, enqueueID(t, e.cli, "order-2")); !errors.Is(err, client.ErrResponseUnavailable) {
		t.Fatalf("after SkipResponse: Await error = %v, want ErrResponseUnavailable", err)
	}
}

// Two calls with one ID share one task, and both Futures resolve.
func TestEnqueueID_TwoFutures(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{})
	a, b := enqueueID(t, e.cli, "order-1"), enqueueID(t, e.cli, "order-1")
	e.finish(t, `42`)
	want42(t, a)
	want42(t, b)
}

// Responses outlive the dedupe window. When an ID is reused after it, a repeat
// must wait for the new task, not return the old one's result.
func TestEnqueueID_ReusedAfterWindow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{})
	if err := stream.EnsureStreams(context.Background(), e.js, stream.Config{Replicas: 1, DuplicateWindow: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	enqueueID(t, e.cli, "order-1")
	e.finish(t, `42`)
	deadline := time.Now().Add(15 * time.Second)
	for len(e.stored(t)) == 0 { // the server forgets the ID after the window
		if time.Now().After(deadline) {
			t.Fatal("the ID was never accepted again")
		}
		time.Sleep(100 * time.Millisecond)
		enqueueID(t, e.cli, "order-1")
	}
	fut := enqueueID(t, e.cli, "order-1")
	if n := len(e.stored(t)); n != 1 {
		t.Fatalf("%d tasks queued, want 1", n)
	}
	e.finish(t, `43`)
	if got, err := await(t, fut); err != nil || got != 43 {
		t.Fatalf("Await = %d, %v; want 43, the result of the new task", got, err)
	}
}

func TestEnqueueID_Invalid(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{})
	for _, id := range []string{
		"my-dag:step", // the form of a DAG step's ID: it would suppress that step
		"a.b", "a b", "*", ">", "a\r\nX: y", "é", strings.Repeat("x", 257),
	} {
		_, err := client.EnqueueOpts(e.cli, double, client.EnqueueOptions{ID: id}, 21)
		if !errors.Is(err, client.ErrInvalidTaskID) {
			t.Errorf("ID %q: err = %v, want ErrInvalidTaskID", id, err)
		}
	}
	if n := len(e.stored(t)); n != 0 {
		t.Errorf("%d tasks stored, want 0", n)
	}
}

// Many callers with one ID, against a real worker: the handler runs once.
func TestEnqueueID_ConcurrentCallersRunOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{ClientID: "shared"})
	var runs atomic.Int32
	reg := task.NewRegistry()
	task.MustRegister(reg, func(_ context.Context, x int) (int, error) {
		runs.Add(1)
		return x * 2, nil
	}, task.WithName("client_test.double"))
	w, err := worker.New(e.nc, reg, worker.Options{Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fut, err := client.EnqueueOpts(e.cli, double, client.EnqueueOptions{ID: "order-1"}, 21)
			if err != nil {
				t.Errorf("EnqueueOpts: %v", err)
				return
			}
			actx, acancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer acancel()
			if got, err := client.Await[int](actx, fut); err != nil || got != 42 {
				t.Errorf("Await = %d, %v; want 42", got, err)
			}
		}()
	}
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Errorf("handler ran %d times, want 1", n)
	}
	s, err := e.js.Stream(ctx, stream.ResponseStream)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.GetLastMsgForSubject(ctx, stream.ResponseSubjectPrefix+"shared.order-1")
	if err != nil {
		t.Fatal(err)
	}
	var resp task.Response
	if err := json.Unmarshal(m.Data, &resp); err != nil || resp.EnqueuedAt.IsZero() {
		t.Errorf("response EnqueuedAt = %v, %v; want the task's", resp.EnqueuedAt, err)
	}
}
