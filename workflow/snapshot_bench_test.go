package workflow

import (
	"context"
	"fmt"
	"testing"
)

// BenchmarkDAGRead compares the ways to read a 49-step DAG on one node:
//   - ListPath: DAGInfo before #44, GetMeta + ListSteps (STREAM.INFO + one
//     direct get per step) + ListSignals, as Debug read it;
//   - Snapshot: one batch direct get;
//   - Watch: the fallback, an ordered consumer created and deleted per read.
//
// The 3-node numbers are BenchmarkSnapshotCluster in e2e/.
func BenchmarkDAGRead(b *testing.B) {
	s := newTestNatsStore(b)
	ctx := context.Background()
	ids := make([]string, 49)
	for i := range ids {
		ids[i] = fmt.Sprintf("s%02d", i)
	}
	if _, err := s.CreateDAG(ctx, createFixture("bench", ids...)); err != nil {
		b.Fatal(err)
	}
	b.Run("ListPath", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := s.GetMeta(ctx, "bench"); err != nil {
				b.Fatal(err)
			}
			if steps, err := s.ListSteps(ctx, "bench"); err != nil || len(steps) != 49 {
				b.Fatal(len(steps), err)
			}
			if _, err := s.ListSignals(ctx, "bench"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Snapshot", func(b *testing.B) {
		for b.Loop() {
			if snap, err := snapshotStore(ctx, s, "bench"); err != nil || len(snap.Steps) != 49 {
				b.Fatal(len(snap.Steps), err)
			}
		}
	})
	b.Run("Watch", func(b *testing.B) {
		for b.Loop() {
			if snap, err := s.snapshotFromWatch(ctx, "bench"); err != nil || len(snap.Steps) != 49 {
				b.Fatal(len(snap.Steps), err)
			}
		}
	})
}
