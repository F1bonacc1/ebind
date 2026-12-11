package workflow_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/task"
	"github.com/f1bonacc1/ebind/workflow"
)

// #62: a chain of dynamic steps, each adding the next one and returning.
// While a step runs, the DAG has no other pending step, so a step list that
// misses the newly added step sees every step terminal. Before the fix the
// plain chain was finalized done within its first two DAGs on every test run;
// with an exit handler, a pending step was canceled as a straggler in about
// one test run of 20 DAGs in three.

const dynChainLen = 30

func hDynChainNext(ctx context.Context, n int) error {
	if n >= dynChainLen {
		return nil
	}
	_, err := workflow.FromContext(ctx).Step(fmt.Sprintf("step-%d", n+1), hDynChainNext, n+1)
	return err
}

func hDynChainExit(_ context.Context, out workflow.ExitOutcome) error {
	if out.Status != workflow.DAGStatusDone {
		return fmt.Errorf("exit handler got outcome %s, want done", out.Status)
	}
	return nil
}

func runDynamicChain(t *testing.T, withExit bool) {
	h := setup(t)
	task.MustRegister(h.reg, hDynChainNext)
	task.MustRegister(h.reg, hDynChainExit)
	ctx := context.Background()

	want := dynChainLen + 1
	if withExit {
		want++
	}
	for run := range 10 {
		d := workflow.New()
		d.Step("step-0", hDynChainNext, 0)
		if withExit {
			d.StepOpts("exit", hDynChainExit, []workflow.StepOption{workflow.ExitHandler()},
				workflow.ExitOutcomeRef())
		}
		if err := d.Submit(ctx, h.wf); err != nil {
			t.Fatal(err)
		}
		var meta workflow.DAGMeta
		var recs []workflow.StepRecord
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			meta, recs, _ = workflow.DAGInfo(ctx, h.wf, d.ID())
			if meta.Status != workflow.DAGStatusRunning && meta.Status != workflow.DAGStatusFinalizing {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		var notDone []string
		for _, r := range recs {
			if r.Status != workflow.StatusDone {
				notDone = append(notDone, fmt.Sprintf("%s=%s", r.StepID, r.Status))
			}
		}
		if meta.Status != workflow.DAGStatusDone || len(notDone) > 0 || len(recs) != want {
			t.Fatalf("run %d: DAG %s (outcome %q) with %d of %d steps, not done: %v",
				run, meta.Status, meta.Outcome, len(recs), want, notDone)
		}
	}
}

func TestDynamicChain_NotFinalizedEarly(t *testing.T) {
	runDynamicChain(t, false)
}

func TestDynamicChain_ExitHandler_NotDecidedEarly(t *testing.T) {
	runDynamicChain(t, true)
}
