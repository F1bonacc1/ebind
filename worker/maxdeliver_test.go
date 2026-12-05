package worker_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/client"
	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/internal/testutil"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/worker"
)

// Tests for #54: with a finite Options.MaxDeliver, JetStream stopped
// delivering a task after MaxDeliver deliveries even when no delivery had
// ended it. The message stayed in the TASKS stream (WorkQueue: never acked),
// the consumer showed nothing pending, OnStepFailed never ran, and the DAG
// step stayed `running` forever. Raising MaxDeliver later did not release it.
//
// The fix: the worker enforces MaxDeliver itself as an attempt cap, and the
// consumers are always unlimited, so every delivery past the cap reaches a
// worker, which ends the task as failed (kind task.ErrKindMaxDeliveries).

var capAttempts atomic.Int32

func capAlwaysRetryable(context.Context) (string, error) {
	capAttempts.Add(1)
	return "", errors.New("retryable failure")
}

var capRuns atomic.Int32

func capCounted(context.Context) (string, error) {
	capRuns.Add(1)
	return "ok", nil
}

// failKindHook records every OnStepFailed error kind. OnStepDone fails while
// doneFails is set, as a completion whose store write keeps failing.
type failKindHook struct {
	doneFails atomic.Bool
	mu        sync.Mutex
	kinds     []string
}

func (h *failKindHook) OnStepDone(context.Context, *task.Task, []byte) error {
	if h.doneFails.Load() {
		return errors.New("injected: completion persist failed")
	}
	return nil
}

func (h *failKindHook) OnStepFailed(_ context.Context, _ *task.Task, te *task.TaskError) error {
	h.mu.Lock()
	h.kinds = append(h.kinds, te.Kind)
	h.mu.Unlock()
	return nil
}

func (h *failKindHook) failedKinds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.kinds...)
}

func taskErrKind(err error) string {
	var te *task.TaskError
	if errors.As(err, &te) {
		return te.Kind
	}
	return ""
}

func dlqCount(t *testing.T, js jetstream.JetStream) uint64 {
	t.Helper()
	ctx := context.Background()
	st, err := js.Stream(ctx, stream.DLQStream)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		info, _ := st.Info(ctx)
		if info.State.Msgs > 0 || time.Now().After(deadline) {
			return info.State.Msgs
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The retry policy allows more attempts than MaxDeliver: the task ends failed
// after MaxDeliver attempts, through the hook and the DLQ.
func TestMaxDeliver_PolicyAllowsMore_TaskFailsAtCap(t *testing.T) {
	capAttempts.Store(0)
	hook := &failKindHook{}
	h := testutil.SingleNode(t, worker.Options{
		Concurrency: 1,
		MaxDeliver:  3,
		AckWait:     time.Second,
		StepHook:    hook,
	})
	task.MustRegister(h.Reg, capAlwaysRetryable)

	policy := task.RetryPolicy{
		InitialInterval:    20 * time.Millisecond,
		BackoffCoefficient: 1.0,
		MaximumInterval:    20 * time.Millisecond,
		MaximumAttempts:    10,
	}
	fut, err := client.EnqueueOpts(h.Client, capAlwaysRetryable, client.EnqueueOptions{RetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = fut.Get(ctx, nil)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("task never ended (err=%v): stuck after MaxDeliver deliveries", err)
	}
	if got := capAttempts.Load(); got != 3 {
		t.Errorf("handler attempts=%d, want 3 (MaxDeliver caps a more generous policy)", got)
	}
	if kinds := hook.failedKinds(); len(kinds) != 1 {
		t.Errorf("OnStepFailed calls=%v, want exactly one", kinds)
	}
	if n := dlqCount(t, h.JS); n == 0 {
		t.Error("DLQ empty after the cap ended the task")
	}
}

// Unlimited policy (MaximumAttempts 0) with a finite MaxDeliver: the cap
// still ends the task.
func TestMaxDeliver_UnlimitedPolicy_TaskFailsAtCap(t *testing.T) {
	capAttempts.Store(0)
	h := testutil.SingleNode(t, worker.Options{Concurrency: 1, MaxDeliver: 2, AckWait: time.Second})
	task.MustRegister(h.Reg, capAlwaysRetryable)

	policy := task.RetryPolicy{InitialInterval: 20 * time.Millisecond, BackoffCoefficient: 1.0, MaximumInterval: 20 * time.Millisecond}
	fut, err := client.EnqueueOpts(h.Client, capAlwaysRetryable, client.EnqueueOptions{RetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := fut.Get(ctx, nil); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("task never ended (err=%v)", err)
	}
	if got := capAttempts.Load(); got != 2 {
		t.Errorf("handler attempts=%d, want 2", got)
	}
}

// The handler succeeds but the completion cannot be stored on any delivery
// up to the cap, so every delivery Naks. The first delivery past the cap ends
// the task as failed with kind max_deliveries, without running the handler.
func TestMaxDeliver_HookFailsAtCap_NextDeliveryFails(t *testing.T) {
	capRuns.Store(0)
	hook := &failKindHook{}
	hook.doneFails.Store(true)
	h := testutil.SingleNode(t, worker.Options{Concurrency: 1, MaxDeliver: 2, AckWait: time.Second, StepHook: hook})
	task.MustRegister(h.Reg, capCounted)

	policy := task.RetryPolicy{InitialInterval: 20 * time.Millisecond, BackoffCoefficient: 1.0, MaximumInterval: 20 * time.Millisecond}
	fut, err := client.EnqueueOpts(h.Client, capCounted, client.EnqueueOptions{RetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = fut.Get(ctx, nil)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("task never ended (err=%v): stuck after the last delivery Nak'ed", err)
	}
	if kind := taskErrKind(err); kind != task.ErrKindMaxDeliveries {
		t.Errorf("error kind=%q, want %q", kind, task.ErrKindMaxDeliveries)
	}
	if got := capRuns.Load(); got != 2 {
		t.Errorf("handler runs=%d, want 2 (none past the cap)", got)
	}
	if kinds := hook.failedKinds(); len(kinds) != 1 || kinds[0] != task.ErrKindMaxDeliveries {
		t.Errorf("OnStepFailed kinds=%v, want [%s]", kinds, task.ErrKindMaxDeliveries)
	}
}

// Deliveries that ended with no decision from any worker (a crash, a lost
// lease: the message was delivered and never settled) count toward the cap.
// A worker that starts after the cap was passed ends the task at once, and
// the existing durable is moved to an unlimited MaxDeliver.
func TestMaxDeliver_UndecidedDeliveries_PastCapFailsWithoutRunning(t *testing.T) {
	node, err := embed.StartNode(embed.NodeConfig{ServerName: "cap-" + t.Name(), Port: -1, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Shutdown)
	nc, err := nats.Connect(node.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, _ := jetstream.New(nc)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1}); err != nil {
		t.Fatal(err)
	}

	// The worker's general durable, as an older deployment left it: a finite
	// MaxDeliver.
	ts, err := js.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	cons, err := ts.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       "ebind-worker",
		FilterSubject: stream.TaskSubjectPrefix + ">",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       time.Second,
		MaxDeliver:    10,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := client.New(ctx, nc, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	reg := task.NewRegistry()
	task.MustRegister(reg, capCounted)
	capRuns.Store(0)
	fut, err := client.Enqueue(c, capCounted)
	if err != nil {
		t.Fatal(err)
	}

	// Three deliveries that no worker settled.
	for i := 0; i < 3; i++ {
		b, err := cons.Fetch(1, jetstream.FetchMaxWait(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		for m := range b.Messages() {
			_ = m.Nak()
			got++
		}
		if got != 1 {
			t.Fatalf("raw delivery %d: got %d messages", i+1, got)
		}
	}

	hook := &failKindHook{}
	w, err := worker.New(nc, reg, worker.Options{Concurrency: 1, MaxDeliver: 2, AckWait: time.Second, StepHook: hook})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = w.Run(runCtx) }()

	err = fut.Get(ctx, nil)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("task never ended (err=%v): stuck past the cap", err)
	}
	if kind := taskErrKind(err); kind != task.ErrKindMaxDeliveries {
		t.Errorf("error kind=%q, want %q", kind, task.ErrKindMaxDeliveries)
	}
	if got := capRuns.Load(); got != 0 {
		t.Errorf("handler runs=%d, want 0 (past the cap the handler never runs)", got)
	}
	if kinds := hook.failedKinds(); len(kinds) != 1 || kinds[0] != task.ErrKindMaxDeliveries {
		t.Errorf("OnStepFailed kinds=%v, want [%s]", kinds, task.ErrKindMaxDeliveries)
	}
	info, err := ts.Consumer(ctx, "ebind-worker")
	if err != nil {
		t.Fatal(err)
	}
	if md := info.CachedInfo().Config.MaxDeliver; md != -1 {
		t.Errorf("general durable MaxDeliver=%d, want -1 (the worker enforces the cap)", md)
	}
}

// Claim (targeted) durables are unlimited too.
func TestMaxDeliver_ClaimDurableUnlimited(t *testing.T) {
	h := testutil.SingleNode(t, worker.Options{
		Concurrency: 1,
		MaxDeliver:  3,
		Claims:      worker.ClaimsFunc(func(context.Context) ([]string, error) { return []string{"gpu"}, nil }),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ts, err := h.JS.Stream(ctx, stream.TaskStream)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		lister := ts.ListConsumers(ctx)
		var claimMax []int
		for ci := range lister.Info() {
			if ci.Config.Durable != "ebind-worker" {
				claimMax = append(claimMax, ci.Config.MaxDeliver)
			}
		}
		if len(claimMax) > 0 {
			for _, md := range claimMax {
				if md != -1 {
					t.Fatalf("claim durable MaxDeliver=%d, want -1", md)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no claim durable was created")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
