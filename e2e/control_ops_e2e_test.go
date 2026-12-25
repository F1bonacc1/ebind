//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/workflow"
)

// TestControlOpsReadTheirOwnWrites calls Pause, Resume, Cancel and Signal
// back to back at R=3, where any replica may answer a direct get. Before the
// calls read from the stream leader, Resume right after Pause returned nil
// with the DAG still paused in about 3% of tries, and Cancel or Signal right
// after Submit sometimes returned ErrDAGNotFound.
func TestControlOpsReadTheirOwnWrites(t *testing.T) {
	h := newHarness(t)
	const clients, rounds = 4, 100
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// submit adds a DAG of two steps that wait on a signal nobody else sends.
	submit := func(id string) error {
		d := workflow.New(workflow.WithDAGID(id))
		root := d.StepOpts("root", eDouble, []workflow.StepOption{workflow.WaitForSignal("go")}, 3)
		_ = d.Step("dep", eDouble, root.Ref())
		return d.Submit(ctx, h.wf)
	}
	check := func(id string, want workflow.DAGStatus) error {
		meta, _, err := h.wf.Store.GetMetaLatest(ctx, id)
		if err == nil && meta.Status != want {
			err = fmt.Errorf("stored status is %s, want %s", meta.Status, want)
		}
		return err
	}
	round := func(id string) error {
		if err := submit(id + "-a"); err != nil {
			return fmt.Errorf("submit: %w", err)
		}
		if err := workflow.Pause(ctx, h.wf, id+"-a"); err != nil {
			return fmt.Errorf("Pause after Submit: %w", err)
		}
		if err := workflow.Resume(ctx, h.wf, id+"-a"); err != nil {
			return fmt.Errorf("Resume after Pause: %w", err)
		}
		if err := check(id+"-a", workflow.DAGStatusRunning); err != nil {
			return fmt.Errorf("Resume after Pause returned nil: %w", err)
		}
		for _, step := range []string{"root", "dep"} {
			rec, _, err := h.wf.Store.GetStepLatest(ctx, id+"-a", step)
			if err != nil {
				return err
			}
			if rec.Held {
				return fmt.Errorf("Resume after Pause left step %s held", step)
			}
		}
		if err := workflow.Cancel(ctx, h.wf, id+"-a"); err != nil {
			return fmt.Errorf("Cancel after Resume: %w", err)
		}
		if err := check(id+"-a", workflow.DAGStatusCanceled); err != nil {
			return fmt.Errorf("Cancel returned nil: %w", err)
		}
		if err := submit(id + "-b"); err != nil {
			return fmt.Errorf("submit: %w", err)
		}
		if ok, err := workflow.Signal(ctx, h.wf, id+"-b", "go", nil); err != nil || !ok {
			return fmt.Errorf("Signal after Submit = %v, %v", ok, err)
		}
		if err := submit(id + "-c"); err != nil {
			return fmt.Errorf("submit: %w", err)
		}
		if err := workflow.Cancel(ctx, h.wf, id+"-c"); err != nil {
			return fmt.Errorf("Cancel after Submit: %w", err)
		}
		return nil
	}

	var wg sync.WaitGroup
	for c := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range rounds {
				id := fmt.Sprintf("ctl-%d-%d", c, r)
				if err := round(id); err != nil {
					t.Errorf("%s: %v", id, err)
				}
			}
		}()
	}
	wg.Wait()
}
