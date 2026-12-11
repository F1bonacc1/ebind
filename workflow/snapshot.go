package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// DAGSnapshot is one DAG's meta, step records and delivered signals, read in
// one pass (see Snapshot).
type DAGSnapshot struct {
	Meta DAGMeta
	// Steps holds every step record, sorted by step ID.
	Steps []StepRecord
	// Signals holds every delivered signal, sorted by name.
	Signals []SignalRecord
}

// DAGSnapshotter is a StateStore that can read a DAG's meta, steps and
// signals in one pass. It is optional: Snapshot falls back to WatchDAG and
// ListSignals for a store without it.
//
// SnapshotDAG returns ErrDAGNotFound when its read has no meta for the DAG,
// and an error naming the key for a record it cannot decode, never a partial
// result. Its meta and steps must be one consistent cut: a write that is in
// the result has every write committed before it in the result too, so a
// final meta never comes with a step that the meta's writer saw end still
// shown as running. The cut may be older than the latest commit.
type DAGSnapshotter interface {
	SnapshotDAG(ctx context.Context, dagID string) (DAGSnapshot, error)
}

// Bounds of Snapshot's retry when a store answers "not found" for a DAG the
// stream leader has (a replica that has not caught up). Variables so tests
// can shorten them.
var (
	snapshotCatchUpTimeout = 2 * time.Second
	snapshotRetryMin       = 5 * time.Millisecond
	snapshotRetryMax       = 100 * time.Millisecond
)

// Snapshot reads a DAG's meta, every step record and every delivered signal
// in one pass, for status views and debugging.
//
// On NatsStore it is one request (a batch direct get) instead of DAGInfo's
// former 2 + one per step, and the records are one consistent cut of the
// bucket: a snapshot whose meta is final has every step final. Any replica
// may answer, so the cut can be slightly older than the latest commit.
// Signals are part of the same cut on NatsStore and MemStore; on other
// stores they are read just after the steps.
//
// Snapshot is for observation. Never decide a DAG's fate from it: a
// slightly old cut can show every step ended while the leader already holds
// a new dynamic step (see settledSteps).
//
// It returns ErrDAGNotFound when the DAG does not exist on the stream
// leader. A replica that has not caught up with a just-submitted DAG makes
// it retry, not report the DAG missing. A record that does not decode is an
// error that names its key.
func Snapshot(ctx context.Context, wf *Workflow, dagID string) (DAGSnapshot, error) {
	return snapshotStore(ctx, wf.Store, dagID)
}

func snapshotStore(ctx context.Context, s StateStore, dagID string) (DAGSnapshot, error) {
	snap, err := snapshotOnce(ctx, s, dagID)
	if !errors.Is(err, ErrDAGNotFound) {
		return snap, err
	}
	// The read had no meta: confirm with the stream leader before saying so.
	if _, _, err := s.GetMetaLatest(ctx, dagID); err != nil {
		return DAGSnapshot{}, err
	}
	// The leader has the DAG and the read came from a replica behind it.
	retryCtx, cancel := context.WithTimeout(ctx, snapshotCatchUpTimeout)
	defer cancel()
	backoff := snapshotRetryMin
	for {
		select {
		case <-retryCtx.Done():
			if ctx.Err() != nil {
				return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: %w", dagID, ctx.Err())
			}
			// The DAG may have been deleted meanwhile.
			if _, _, err := s.GetMetaLatest(ctx, dagID); err != nil {
				return DAGSnapshot{}, err
			}
			return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: no read caught up with the stream leader within %v", dagID, snapshotCatchUpTimeout)
		case <-time.After(backoff):
		}
		snap, err = snapshotOnce(retryCtx, s, dagID)
		if !errors.Is(err, ErrDAGNotFound) {
			if err != nil && ctx.Err() == nil && retryCtx.Err() != nil {
				continue // our own retry bound cut the read short
			}
			return snap, err
		}
		backoff = min(2*backoff, snapshotRetryMax)
	}
}

func snapshotOnce(ctx context.Context, s StateStore, dagID string) (DAGSnapshot, error) {
	var snap DAGSnapshot
	var err error
	if ss, ok := s.(DAGSnapshotter); ok {
		snap, err = ss.SnapshotDAG(ctx, dagID)
	} else {
		snap, err = snapshotFromWatch(ctx, s, dagID)
	}
	if err != nil {
		return DAGSnapshot{}, err
	}
	slices.SortFunc(snap.Steps, func(a, b StepRecord) int { return cmp.Compare(a.StepID, b.StepID) })
	slices.SortFunc(snap.Signals, func(a, b SignalRecord) int { return cmp.Compare(a.Name, b.Name) })
	return snap, nil
}

// snapshotFromWatch is Snapshot for a store without SnapshotDAG: the
// WatchDAG snapshot up to Synced, then ListSignals.
func snapshotFromWatch(ctx context.Context, s StateStore, dagID string) (DAGSnapshot, error) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := s.WatchDAG(wctx, dagID)
	if err != nil {
		return DAGSnapshot{}, err
	}
	var meta *DAGMeta
	steps := map[string]StepRecord{}
	for synced := false; !synced; {
		c, ok := <-ch
		if !ok {
			if err := ctx.Err(); err != nil {
				return DAGSnapshot{}, err
			}
			return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: watch closed before its snapshot was complete", dagID)
		}
		switch {
		case c.Synced:
			synced = true
		case c.Meta != nil:
			meta = c.Meta
		case c.Step != nil:
			steps[c.Step.StepID] = *c.Step
		case c.Deleted == DeletedMeta:
			meta = nil
		case c.Deleted != "":
			delete(steps, c.Deleted)
		}
	}
	if meta == nil {
		return DAGSnapshot{}, ErrDAGNotFound
	}
	sigs, err := s.ListSignals(ctx, dagID)
	if err != nil {
		return DAGSnapshot{}, err
	}
	snap := DAGSnapshot{Meta: *meta, Signals: sigs, Steps: make([]StepRecord, 0, len(steps))}
	for _, rec := range steps {
		snap.Steps = append(snap.Steps, rec)
	}
	return snap, nil
}

// SnapshotDAG implements DAGSnapshotter: everything is read under the store
// lock.
func (s *MemStore) SnapshotDAG(_ context.Context, dagID string) (DAGSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.metas[dagID]
	if !ok {
		return DAGSnapshot{}, ErrDAGNotFound
	}
	snap := DAGSnapshot{Meta: e.meta}
	for _, se := range s.steps[dagID] {
		snap.Steps = append(snap.Steps, se.rec)
	}
	for _, rec := range s.signals[dagID] {
		snap.Signals = append(snap.Signals, rec)
	}
	return snap, nil
}
