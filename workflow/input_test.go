package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

type upgradeRequest struct {
	Cluster   string   `json:"cluster"`
	Version   string   `json:"version"`
	Submitter string   `json:"submitter"`
	Nodes     []string `json:"nodes"`
}

func sampleRequest() upgradeRequest {
	return upgradeRequest{Cluster: "c1", Version: "1.2.3", Submitter: "ann", Nodes: []string{"n1", "n2"}}
}

func equalRequest(a, b upgradeRequest) bool {
	return a.Cluster == b.Cluster && a.Version == b.Version && a.Submitter == b.Submitter &&
		strings.Join(a.Nodes, ",") == strings.Join(b.Nodes, ",")
}

func TestWithInput_RoundTrip(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	req := sampleRequest()
	d := twoStepDAG(WithInput(req))
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	got, err := GetInput[upgradeRequest](ctx, wf, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !equalRequest(got, req) {
		t.Errorf("GetInput = %+v, want %+v", got, req)
	}
	raw, err := GetInputRaw(ctx, wf, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(req)
	if string(raw) != string(want) {
		t.Errorf("GetInputRaw = %s, want %s", raw, want)
	}
	meta, _, _ := wf.Store.GetMeta(ctx, d.ID())
	if meta.InputSize != len(want) {
		t.Errorf("meta.InputSize = %d, want %d", meta.InputSize, len(want))
	}
}

// The input is encoded at WithInput: changing the value later changes
// nothing.
func TestWithInput_EncodedAtNew(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	req := sampleRequest()
	d := twoStepDAG(WithInput(&req))
	req.Version = "changed"
	req.Nodes[0] = "changed"
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	got, err := GetInput[upgradeRequest](ctx, wf, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !equalRequest(got, sampleRequest()) {
		t.Errorf("GetInput = %+v, want the value at WithInput", got)
	}
}

func TestGetInput_NoInput_MissingDAG(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG()
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if _, err := GetInput[upgradeRequest](ctx, wf, d.ID()); !errors.Is(err, ErrInputNotFound) {
		t.Errorf("DAG without input: got %v, want ErrInputNotFound", err)
	}
	if _, err := GetInputRaw(ctx, wf, "missing"); !errors.Is(err, ErrDAGNotFound) {
		t.Errorf("missing DAG: got %v, want ErrDAGNotFound", err)
	}
}

func TestWithInput_EncodeError_NothingWritten(t *testing.T) {
	enq := &captureEnq{}
	wf := NewWorkflow(NewMemStore(), NewMemBus(), enq)
	ctx := context.Background()
	d := twoStepDAG(WithInput(make(chan int)))
	err := d.Submit(ctx, wf)
	if err == nil || !strings.Contains(err.Error(), "WithInput") {
		t.Fatalf("Submit = %v, want a WithInput encoding error", err)
	}
	assertAbsent(t, wf.Store, d.ID(), "a", "b")
	assertNoInput(t, wf.Store, d.ID())
	if enq.count() != 0 {
		t.Errorf("enqueued %d tasks", enq.count())
	}
}

func TestWithInput_TooLarge_NothingWritten(t *testing.T) {
	ctx := context.Background()
	t.Run("Configured", func(t *testing.T) {
		wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
		wf.MaxInputBytes = 8
		over := twoStepDAG(WithInput("1234567")) // 9 bytes with the quotes
		if err := over.Submit(ctx, wf); !errors.Is(err, ErrInputTooLarge) {
			t.Fatalf("Submit = %v, want ErrInputTooLarge", err)
		}
		assertAbsent(t, wf.Store, over.ID(), "a", "b")
		assertNoInput(t, wf.Store, over.ID())
		at := twoStepDAG(WithInput("123456")) // 8 bytes
		if err := at.Submit(ctx, wf); err != nil {
			t.Fatalf("input at the limit: %v", err)
		}
	})
	t.Run("Default", func(t *testing.T) {
		wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
		big := strings.Repeat("x", DefaultMaxInputBytes-1) // +2 quotes
		if err := twoStepDAG(WithInput(big)).Submit(ctx, wf); !errors.Is(err, ErrInputTooLarge) {
			t.Fatalf("Submit = %v, want ErrInputTooLarge", err)
		}
		if err := twoStepDAG(WithInput(big[2:])).Submit(ctx, wf); err != nil {
			t.Fatalf("input at the default limit: %v", err)
		}
	})
}

// The input is one more record of the atomic commit.
func TestWithInput_CountsTowardMaxSubmitBatch(t *testing.T) {
	ctx := context.Background()
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	wf.MaxSubmitBatch = 3 // the meta and two steps
	if err := twoStepDAG().Submit(ctx, wf); err != nil {
		t.Fatalf("without input: %v", err)
	}
	if err := twoStepDAG(WithInput(1)).Submit(ctx, wf); !errors.Is(err, ErrDAGTooLarge) {
		t.Fatalf("with input: got %v, want ErrDAGTooLarge", err)
	}
	wf.MaxSubmitBatch = 5
	if err := twoStepDAG(WithInput(1)).Submit(ctx, wf, ExclusiveKey("k1"), ExclusiveKey("k2")); !errors.Is(err, ErrDAGTooLarge) {
		t.Fatalf("with input and two keys: got %v, want ErrDAGTooLarge", err)
	}
}

// A stored input starts a new DAG as is (reruns).
func TestWithInput_RawMessage_Rerun(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	first := twoStepDAG(WithInput(sampleRequest()))
	if err := first.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	raw, err := GetInputRaw(ctx, wf, first.ID())
	if err != nil {
		t.Fatal(err)
	}
	rerun := twoStepDAG(WithInput(raw))
	if err := rerun.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	again, err := GetInputRaw(ctx, wf, rerun.ID())
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(raw) {
		t.Errorf("rerun input = %s, want %s", again, raw)
	}
}

// A lost commit reply: the retry recognizes its own commit, input included.
func TestWithInput_UncertainRetry(t *testing.T) {
	store := &createFaultStore{MemStore: NewMemStore(), uncertainNext: 1}
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG(WithDAGID("pinned"), WithInput(sampleRequest()))
	if err := d.Submit(ctx, wf); !errors.Is(err, ErrSubmitUncertain) {
		t.Fatalf("Submit = %v, want ErrSubmitUncertain", err)
	}
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatalf("retry: %v", err)
	}
	got, err := GetInput[upgradeRequest](ctx, wf, "pinned")
	if err != nil || !equalRequest(got, sampleRequest()) {
		t.Errorf("GetInput = %+v, %v", got, err)
	}
}

func TestWithInput_SubmitHookSeesInputSize(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	var seen int
	wf.UseSubmitHook(func(_ context.Context, m DAGMeta) ([]SubmitOption, error) {
		seen = m.InputSize
		return nil, nil
	})
	if err := twoStepDAG(WithInput("abc")).Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	if seen != 5 {
		t.Errorf("hook saw InputSize %d, want 5", seen)
	}
}

// The meta decides whether a DAG has an input: an input key left behind by
// an older DeleteDAG is not the input of a pinned DAG ID submitted again
// without one.
func TestGetInput_IgnoresLeftoverInputKey(t *testing.T) {
	store := NewMemStore()
	store.inputs["pinned"] = []byte(`"leftover"`)
	wf := NewWorkflow(store, NewMemBus(), &captureEnq{})
	ctx := context.Background()
	if err := twoStepDAG(WithDAGID("pinned")).Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if got, err := GetInputRaw(ctx, wf, "pinned"); !errors.Is(err, ErrInputNotFound) {
		t.Errorf("GetInputRaw = %s, %v; want ErrInputNotFound", got, err)
	}
}

func TestContextDAG_Input(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG(WithInput(sampleRequest()))
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	c := &ContextDAG{wf: wf, dagID: d.ID(), parentStep: "a"}
	var got upgradeRequest
	if err := c.Input(&got); err != nil {
		t.Fatal(err)
	}
	if !equalRequest(got, sampleRequest()) {
		t.Errorf("Input = %+v", got)
	}
	var wrong int
	if err := c.Input(&wrong); err == nil {
		t.Error("decoding an object into an int succeeded")
	}

	none := twoStepDAG()
	if err := none.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	c = &ContextDAG{wf: wf, dagID: none.ID(), parentStep: "a"}
	if err := c.Input(&got); !errors.Is(err, ErrInputNotFound) {
		t.Errorf("DAG without input: got %v, want ErrInputNotFound", err)
	}

	var outside *ContextDAG // FromContext outside a DAG handler
	if err := outside.Input(&got); !errors.Is(err, ErrNotInDAG) {
		t.Errorf("nil ContextDAG: got %v, want ErrNotInDAG", err)
	}
}

func TestDeleteDAG_RemovesInput(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG(WithInput(sampleRequest()))
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDAG(ctx, wf, d.ID()); err != nil {
		t.Fatal(err)
	}
	assertNoInput(t, wf.Store, d.ID())
	if _, err := GetInputRaw(ctx, wf, d.ID()); !errors.Is(err, ErrDAGNotFound) {
		t.Errorf("GetInputRaw after DeleteDAG: got %v, want ErrDAGNotFound", err)
	}
}

// Debug carries the input; WriteDebug shows only its size, never the
// content (it may carry personal data and debug output ends up in logs).
func TestDebug_Input(t *testing.T) {
	wf := NewWorkflow(NewMemStore(), NewMemBus(), &captureEnq{})
	ctx := context.Background()
	d := twoStepDAG(WithInput(sampleRequest()))
	if err := d.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	dbg, err := Debug(ctx, wf, d.ID())
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(sampleRequest())
	if string(dbg.Input) != string(want) {
		t.Errorf("Debug.Input = %s, want %s", dbg.Input, want)
	}
	var buf strings.Builder
	if err := WriteDebug(&buf, dbg); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "input: "+strconv.Itoa(len(want))+" bytes") {
		t.Errorf("WriteDebug has no input size line:\n%s", out)
	}
	if strings.Contains(out, "ann") {
		t.Errorf("WriteDebug printed the input's content:\n%s", out)
	}

	none := twoStepDAG()
	if err := none.Submit(ctx, wf); err != nil {
		t.Fatal(err)
	}
	if dbg, err := Debug(ctx, wf, none.ID()); err != nil || dbg.Input != nil {
		t.Errorf("Debug of a DAG without input: Input = %s, %v", dbg.Input, err)
	}
}
