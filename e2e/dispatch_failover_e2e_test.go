//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/f1bonacc1/ebind/stream"
	"github.com/f1bonacc1/ebind/workflow"
)

// TestDispatchAcrossTaskLeaderKill releases a batch of steps at the moment
// the task stream's leader is killed, so the scheduler dispatches what
// depends on them while the stream has no leader. It marks a step running
// before it publishes the step's task: a publish that fails there must not
// leave the step running with no task. Every DAG must end done.
//
// The victim leads the task stream but neither the KV nor the events stream,
// so the step records are written at once and only the publishes fail.
func TestDispatchAcrossTaskLeaderKill(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	const rounds, dags, fan = 4, 12, 6
	for r := range rounds {
		gate1 = newGate()
		var ids []string
		for i := range dags {
			d := workflow.New(workflow.WithDAGID(fmt.Sprintf("dispatch-%d-%d", r, i)))
			root := d.Step("root", eGate1, i)
			for k := range fan {
				d.Step(fmt.Sprintf("s%d", k), eInc, root.Ref())
			}
			d.StepOpts("exit", eExitRecord, []workflow.StepOption{workflow.ExitHandler()},
				workflow.ExitOutcomeRef(), d.ID())
			if err := d.Submit(ctx, h.wf); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, d.ID())
		}
		waitReached(t, gate1, 60*time.Second)

		victim := h.taskOnlyLeader(t)
		t.Logf("round %d: releasing %d DAGs and killing node %d, the task stream leader", r, dags, victim)
		down := make(chan struct{})
		go func() {
			defer close(down)
			h.cluster.ShutdownNode(victim)
		}()
		gate1.Release()
		<-down

		// Room for redeliveries (AckWait), event retries and a few sweeps.
		open := ids
		for deadline := time.Now().Add(60 * time.Second); len(open) > 0 && time.Now().Before(deadline); {
			var still []string
			for _, id := range open {
				if h.dagStatus(ctx, id) != workflow.DAGStatusDone {
					still = append(still, id)
				}
			}
			open = still
			time.Sleep(200 * time.Millisecond)
		}
		if len(open) > 0 {
			t.Log(h.describeDAG(open[0]))
			t.Fatalf("round %d: %d of %d DAGs never ended", r, len(open), dags)
		}
		for _, id := range ids {
			if runs := exitRunsOf(id); len(runs) != 1 {
				t.Errorf("DAG %s: exit handler ran %d times, want 1", id, len(runs))
			}
		}
		h.restoreNode(t, victim)
		h.waitStreamLeadersSettled(t, 60*time.Second)
	}
}

// taskOnlyLeader returns the node that leads the task stream, after moving
// that leadership off any node that also leads the KV or the events stream.
func (h *harness) taskOnlyLeader(t *testing.T) int {
	t.Helper()
	leader := func(name string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s, err := h.js.Stream(ctx, name)
		if err != nil || s.CachedInfo().Cluster == nil {
			return ""
		}
		return s.CachedInfo().Cluster.Leader
	}
	victim := -1
	waitFor(t, 60*time.Second, "a node that leads only the task stream", func() bool {
		tasks, kv, events := leader(stream.TaskStream), leader("KV_ebind-dags"), leader(workflow.DAGEventsStream)
		if tasks == "" || kv == "" || events == "" {
			return false
		}
		if tasks == kv || tasks == events {
			_, _ = h.nc.Request("$JS.API.STREAM.LEADER.STEPDOWN."+stream.TaskStream, nil, 2*time.Second)
			time.Sleep(500 * time.Millisecond)
			return false
		}
		for i, n := range h.cluster.Nodes {
			if n.Server().Name() == tasks {
				victim = i
			}
		}
		return victim >= 0
	})
	return victim
}
