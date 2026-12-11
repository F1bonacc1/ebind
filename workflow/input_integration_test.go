package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/f1bonacc1/ebind/embed"
	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// #46: a DAG's input, stored at Submit, read by its steps and by DAG ID.

type inputReq struct {
	Cluster string `json:"cluster"`
	Version string `json:"version"`
}

func hInputRoot(ctx context.Context) (string, error) {
	var req inputReq
	if err := workflow.FromContext(ctx).Input(&req); err != nil {
		return "", err
	}
	if _, err := workflow.FromContext(ctx).Step("dyn", hInputDynamic); err != nil {
		return "", err
	}
	return "root:" + req.Cluster + "@" + req.Version, nil
}

func hInputDynamic(ctx context.Context) (string, error) {
	var req inputReq
	if err := workflow.FromContext(ctx).Input(&req); err != nil {
		return "", err
	}
	return "dyn:" + req.Cluster + "@" + req.Version, nil
}

func hInputNone(ctx context.Context) (string, error) {
	var req inputReq
	err := workflow.FromContext(ctx).Input(&req)
	if errors.Is(err, workflow.ErrInputNotFound) {
		return "none", nil
	}
	return "", fmt.Errorf("Input on a DAG without input: %v", err)
}

func awaitDone(t *testing.T, wf *workflow.Workflow, dagID string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		meta, _, err := workflow.DAGInfo(context.Background(), wf, dagID)
		if err == nil && meta.Status == workflow.DAGStatusDone {
			return
		}
		if err == nil && meta.Status != workflow.DAGStatusRunning {
			t.Fatalf("DAG %s ended %s", dagID, meta.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("DAG %s not done in time", dagID)
}

// A root step and a dynamic step it adds both read the input from their
// handler context.
func TestInput_StepsReadFromContext(t *testing.T) {
	h := setup(t)
	task.MustRegister(h.reg, hInputRoot)
	task.MustRegister(h.reg, hInputDynamic)
	task.MustRegister(h.reg, hInputNone)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	d := workflow.New(workflow.WithInput(inputReq{Cluster: "c1", Version: "1.2"}))
	d.Step("root", hInputRoot)
	if err := d.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	awaitDone(t, h.wf, d.ID())
	for step, want := range map[string]string{"root": "root:c1@1.2", "dyn": "dyn:c1@1.2"} {
		got, err := workflow.AwaitByID[string](ctx, h.wf, d.ID(), step)
		if err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", step, got, err, want)
		}
	}

	none := workflow.New()
	none.Step("only", hInputNone)
	if err := none.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	if got, err := workflow.AwaitByID[string](ctx, h.wf, none.ID(), "only"); err != nil || got != "none" {
		t.Errorf("DAG without input: %q, %v", got, err)
	}
}

// DeleteDAG removes the input's KV key.
func TestInput_DeleteDAGRemovesKey(t *testing.T) {
	h := setup(t)
	task.MustRegister(h.reg, hInputRoot)
	task.MustRegister(h.reg, hInputDynamic)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	d := workflow.New(workflow.WithInput(inputReq{Cluster: "c1", Version: "1.2"}))
	d.Step("root", hInputRoot)
	if err := d.Submit(ctx, h.wf); err != nil {
		t.Fatal(err)
	}
	awaitDone(t, h.wf, d.ID())
	kv, err := h.js.KeyValue(ctx, "ebind-dags")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Get(ctx, d.ID()+".input"); err != nil {
		t.Fatalf("input key before DeleteDAG: %v", err)
	}
	if err := workflow.DeleteDAG(ctx, h.wf, d.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Get(ctx, d.ID()+".input"); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("input key after DeleteDAG: got %v, want ErrKeyNotFound", err)
	}
	if _, err := workflow.GetInputRaw(ctx, h.wf, d.ID()); !errors.Is(err, workflow.ErrDAGNotFound) {
		t.Errorf("GetInputRaw after DeleteDAG: got %v, want ErrDAGNotFound", err)
	}
}

// The input is in the KV stream like every other record: it survives a
// restart of the NATS server.
func TestInput_SurvivesRestart(t *testing.T) {
	storeDir := t.TempDir()
	start := func() (*embed.Node, *nats.Conn) {
		node, err := embed.StartNode(embed.NodeConfig{ServerName: "input-restart", Port: -1, StoreDir: storeDir})
		if err != nil {
			t.Fatal(err)
		}
		nc, err := nats.Connect(node.ClientURL())
		if err != nil {
			node.Shutdown()
			t.Fatal(err)
		}
		return node, nc
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, nc := start()
	js, _ := jetstream.New(nc)
	if err := stream.EnsureStreams(ctx, js, stream.Config{Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	wf, err := workflow.NewFromNATS(ctx, nc, 1)
	if err != nil {
		t.Fatal(err)
	}
	d := workflow.New(workflow.WithInput(inputReq{Cluster: "c9", Version: "9.9"}))
	d.Step("root", hInputRoot) // no worker: the step stays queued
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	nc.Close()
	node.Shutdown()

	node, nc = start()
	defer node.Shutdown()
	defer nc.Close()
	var got inputReq
	deadline := time.Now().Add(10 * time.Second)
	for {
		// Right after the restart the stream may still be recovering.
		wf, err = workflow.OpenFromNATS(ctx, nc)
		if err == nil {
			got, err = workflow.GetInput[inputReq](ctx, wf, d.ID())
		}
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GetInput after restart: %v", err)
	}
	if got.Cluster != "c9" || got.Version != "9.9" {
		t.Errorf("GetInput after restart = %+v", got)
	}
}
