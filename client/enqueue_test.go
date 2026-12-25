package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/client"
	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/internal/testutil"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
)

func double(_ context.Context, x int) (int, error) { return x * 2, nil }

// env is a single node with no worker, so every stored task stays in the
// stream. The client goes through a proxy; js connects directly.
type env struct {
	proxy *testutil.Proxy
	nc    *nats.Conn // the client's connection
	cli   *client.Client
	js    jetstream.JetStream
}

func newEnv(t *testing.T, opts client.Options) *env {
	t.Helper()
	node, err := embed.StartNode(embed.NodeConfig{Port: -1, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Shutdown)
	direct, err := nats.Connect(node.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)
	e := &env{proxy: testutil.StartProxy(t, node.ClientURL())}
	if e.js, err = jetstream.New(direct); err != nil {
		t.Fatal(err)
	}
	if err := stream.EnsureStreams(context.Background(), e.js, stream.Config{}); err != nil {
		t.Fatal(err)
	}
	if e.nc, err = nats.Connect(e.proxy.URL()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.nc.Close)
	if e.cli, err = client.New(context.Background(), e.nc, opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.cli.Close)
	return e
}

// stored returns every task in the stream.
func (e *env) stored(t *testing.T) []task.Task {
	t.Helper()
	ctx := context.Background()
	s, err := e.js.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	st := s.CachedInfo().State
	var out []task.Task
	for seq := st.FirstSeq; st.Msgs > 0 && seq <= st.LastSeq; seq++ {
		m, err := s.GetMsg(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		var tk task.Task
		if err := json.Unmarshal(m.Data, &tk); err != nil {
			t.Fatal(err)
		}
		out = append(out, tk)
	}
	return out
}

// loseAcks drops the server's replies until the first copy of the task is
// stored and its ack is lost, then lets replies through again.
func (e *env) loseAcks(t *testing.T) {
	t.Helper()
	e.proxy.DropReplies(true)
	go func() {
		defer e.proxy.DropReplies(false)
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			s, err := e.js.Stream(context.Background(), stream.TaskStream)
			if err == nil && s.CachedInfo().State.Msgs > 0 {
				time.Sleep(100 * time.Millisecond) // the ack is on its way: drop it too
				return
			}
		}
	}()
}

// A task whose publish ack is lost is stored, but the caller got an error and
// no ID, and its own retry was a new task: the task ran twice. Enqueue must
// retry under the same ID, so the stream keeps one copy and the call succeeds.
func TestEnqueue_LostAck_StoresTaskOnce(t *testing.T) {
	t.Parallel()
	t.Run("Enqueue", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, client.Options{})
		e.loseAcks(t)
		fut, err := client.Enqueue(e.cli, double, 21)
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		tasks := e.stored(t)
		if len(tasks) != 1 {
			t.Fatalf("stored %d tasks, want 1", len(tasks))
		}
		// The Future belongs to the stored task: its response resolves it.
		resp, err := json.Marshal(task.Response{TaskID: tasks[0].ID, Result: json.RawMessage(`42`)})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := e.js.Publish(ctx, tasks[0].ReplyTo, resp); err != nil {
			t.Fatal(err)
		}
		if got, err := client.Await[int](ctx, fut); err != nil || got != 42 {
			t.Fatalf("Await = %d, %v; want 42", got, err)
		}
	})
	t.Run("EnqueueAsync", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, client.Options{})
		e.loseAcks(t)
		id, err := client.EnqueueAsync(e.cli, double, 21)
		if err != nil {
			t.Fatalf("EnqueueAsync: %v", err)
		}
		if tasks := e.stored(t); len(tasks) != 1 || tasks[0].ID != id {
			t.Fatalf("stored %+v, want one task with ID %s", tasks, id)
		}
	})
}

// No server answers for the stream for a moment (a leader change): Enqueue
// outlasts it.
func TestEnqueue_StreamBackBeforeTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{})
	ctx := context.Background()
	if err := e.js.DeleteStream(ctx, stream.TaskStream); err != nil {
		t.Fatal(err)
	}
	back := make(chan error, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		back <- stream.EnsureStreams(ctx, e.js, stream.Config{})
	}()
	_, err := client.EnqueueAsync(e.cli, double, 21)
	if berr := <-back; berr != nil {
		t.Fatal(berr)
	}
	if err != nil {
		t.Fatalf("EnqueueAsync: %v", err)
	}
	if n := len(e.stored(t)); n != 1 {
		t.Fatalf("stored %d tasks, want 1", n)
	}
}

// DefaultTimeout bounds the whole call, retries included, and every retry
// carried the same ID.
func TestEnqueue_DefaultTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{DefaultTimeout: 1500 * time.Millisecond})
	e.proxy.DropReplies(true)
	start := time.Now()
	_, err := client.EnqueueAsync(e.cli, double, 21)
	took := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if took < 1400*time.Millisecond || took > 3*time.Second {
		t.Errorf("EnqueueAsync took %v, want about DefaultTimeout (1.5s)", took)
	}
	if n := len(e.stored(t)); n != 1 {
		t.Fatalf("stored %d tasks, want 1", n)
	}
}

// An error that a retry cannot fix returns at once.
func TestEnqueue_ClosedConnectionFailsFast(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{})
	e.nc.Close()
	start := time.Now()
	_, err := client.Enqueue(e.cli, double, 21)
	if !errors.Is(err, nats.ErrConnectionClosed) {
		t.Fatalf("err = %v, want nats.ErrConnectionClosed", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("Enqueue took %v on a closed connection, want an immediate error", took)
	}
}

// Closing the client ends a call that is retrying.
func TestEnqueue_CloseStopsRetries(t *testing.T) {
	t.Parallel()
	e := newEnv(t, client.Options{DefaultTimeout: 30 * time.Second})
	if err := e.js.DeleteStream(context.Background(), stream.TaskStream); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(time.Second, e.cli.Close)
	start := time.Now()
	if _, err := client.EnqueueAsync(e.cli, double, 21); err == nil {
		t.Fatal("EnqueueAsync succeeded without a stream")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("EnqueueAsync returned %v after the call, want soon after Close", took)
	}
}
