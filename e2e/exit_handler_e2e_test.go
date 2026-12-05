//go:build e2e

package e2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/workflow"
)

// TestExitHandlerSurvivesLeaderKill checks that an exit handler runs exactly
// once, with the right outcome, when the KV stream leader is killed between
// the last step's completion and the exit handler's dispatch. The last step
// is held on a gate; the test releases it and kills the leader at once, so
// the step's completion write, the outcome decision (meta CAS to finalizing)
// and the exit dispatch all happen across the leader change.
//  1. X1: the DAG ends on its own (outcome done).
//  2. X2: Cancel while the last step runs (outcome canceled).
func TestExitHandlerSurvivesLeaderKill(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	ok := true
	phase := func(name string, fn func(t *testing.T)) {
		if !ok {
			t.Logf("skipping phase %s: an earlier phase failed", name)
			return
		}
		ok = t.Run(name, fn)
	}

	run := func(t *testing.T, dagID string, cancelFirst bool, want workflow.DAGStatus) {
		gateExit = newGate()
		d := workflow.New(workflow.WithDAGID(dagID))
		a := d.Step("a", eInc, 1)
		d.Step("last", eGateExit, a.Ref())
		d.StepOpts("exit", eExitRecord, []workflow.StepOption{workflow.ExitHandler()},
			workflow.ExitOutcomeRef(), dagID)
		pctx, pcancel := context.WithTimeout(ctx, 3*time.Minute)
		defer pcancel()
		if err := d.Submit(pctx, h.wf); err != nil {
			t.Fatal(err)
		}
		waitReached(t, gateExit, 60*time.Second)
		if cancelFirst {
			if err := workflow.Cancel(pctx, h.wf, dagID); err != nil {
				t.Fatal(err)
			}
			if got := h.dagStatus(pctx, dagID); got != workflow.DAGStatusFinalizing {
				t.Fatalf("status after Cancel = %s, want finalizing", got)
			}
		}

		victim := kvStreamLeader(h.cluster, h.js)
		t.Logf("releasing the last step and killing node %d, the KV stream leader", victim)
		gateExit.Release()
		h.cluster.ShutdownNode(victim)

		waitFor(t, 2*time.Minute, "DAG "+dagID+" ends "+string(want), func() bool {
			return h.dagStatus(pctx, dagID) == want
		})
		time.Sleep(3 * time.Second) // room for a duplicate run to show up
		if runs := exitRunsOf(dagID); !slices.Equal(runs, []workflow.DAGStatus{want}) {
			t.Fatalf("exit handler runs = %v, want exactly [%s]", runs, want)
		}
		if got := h.stepStatus(pctx, dagID, "last"); got != workflow.StatusDone {
			t.Fatalf("last = %s, want done (it was running when Cancel came)", got)
		}
		h.restoreNode(t, victim)
		h.waitStreamLeadersSettled(t, 60*time.Second)
	}

	phase("X1_NaturalEnd", func(t *testing.T) {
		run(t, "exit-natural", false, workflow.DAGStatusDone)
	})
	phase("X2_CancelThenKill", func(t *testing.T) {
		run(t, "exit-cancel", true, workflow.DAGStatusCanceled)
	})
}
