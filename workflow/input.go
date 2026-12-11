package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// DefaultMaxInputBytes is Workflow.MaxInputBytes's default. The NATS server
// caps a KV value at its max_payload (1 MiB by default); the default stays
// well under it because every read of the input moves the whole value.
const DefaultMaxInputBytes = 256 << 10

// ErrNotInDAG is returned by ContextDAG.Input when called outside a
// DAG-dispatched handler (FromContext returned nil).
var ErrNotInDAG = errors.New("workflow: not in a DAG step handler")

// WithInput stores v, encoded as JSON, with the DAG: the request that
// created it (parameters, submitter, request ID). The input is committed by
// Submit in the same atomic batch as the DAG, never changes, and is removed
// by DeleteDAG. Read it with GetInput or GetInputRaw by DAG ID, and from any
// step handler, dynamic steps included, with FromContext(ctx).Input.
//
// v is encoded when WithInput is called: changing v afterwards does not
// change the input. A json.RawMessage is stored as is, so a stored input
// can start a new DAG: New(WithInput(raw)). An encoding error, or an input
// larger than Workflow.MaxInputBytes (ErrInputTooLarge), is returned by
// Submit before anything is written.
func WithInput(v any) DAGOption {
	return func(d *DAG) {
		data, err := json.Marshal(v)
		if err != nil {
			d.recordBuildErr(fmt.Errorf("workflow: WithInput: %w", err))
			return
		}
		d.input = data
	}
}

func (wf *Workflow) maxInputBytes() int {
	if wf.MaxInputBytes > 0 {
		return wf.MaxInputBytes
	}
	return DefaultMaxInputBytes
}

// GetInputRaw returns the input a DAG was submitted with (WithInput) as
// JSON. It returns ErrDAGNotFound for a missing DAG and ErrInputNotFound for
// a DAG submitted without an input.
func GetInputRaw(ctx context.Context, wf *Workflow, dagID string) (json.RawMessage, error) {
	// The meta decides whether the DAG has an input, never the input key
	// alone: a key left behind by a DeleteDAG older than WithInput must not
	// show up as the input of a pinned DAG ID submitted again without one.
	// InputSize is fixed at Submit, so any version of the meta has it right;
	// only a missing meta needs the leader's word.
	meta, _, err := wf.Store.GetMeta(ctx, dagID)
	if errors.Is(err, ErrDAGNotFound) {
		meta, _, err = wf.Store.GetMetaLatest(ctx, dagID)
	}
	if err != nil {
		return nil, err
	}
	if meta.InputSize == 0 {
		return nil, ErrInputNotFound
	}
	data, err := wf.Store.GetInput(ctx, dagID)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// GetInput returns the input a DAG was submitted with (WithInput), decoded
// into a T. It returns ErrDAGNotFound for a missing DAG and ErrInputNotFound
// for a DAG submitted without an input.
func GetInput[T any](ctx context.Context, wf *Workflow, dagID string) (T, error) {
	var v T
	raw, err := GetInputRaw(ctx, wf, dagID)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("workflow: decode input of DAG %s: %w", dagID, err)
	}
	return v, nil
}

// Input decodes the input of the running step's DAG (WithInput) into v, a
// pointer, as json.Unmarshal does. Every step of the DAG, dynamic steps
// included, reads the same input. It returns ErrInputNotFound for a DAG
// submitted without an input, and ErrNotInDAG when c is nil (FromContext
// outside a DAG-dispatched handler). The input is read once per handler
// call and kept: it never changes.
func (c *ContextDAG) Input(v any) error {
	if c == nil {
		return ErrNotInDAG
	}
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	if c.input == nil {
		raw, err := GetInputRaw(context.Background(), c.wf, c.dagID)
		if err != nil {
			return err
		}
		c.input = raw
	}
	if err := json.Unmarshal(c.input, v); err != nil {
		return fmt.Errorf("workflow: decode input of DAG %s: %w", c.dagID, err)
	}
	return nil
}
