package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrExclusiveKeyHeld is matched (errors.Is) by the *ExclusiveKeyHeldError
// that DAG.Submit returns when one of its ExclusiveKeys is held by a DAG
// that is not terminal.
var ErrExclusiveKeyHeld = errors.New("workflow: exclusive key held")

// ErrExclusiveKeyNotFound is returned by LatestForKey and
// StateStore.GetExclusiveKey for a key no DAG has claimed, or whose last
// holder was removed by DeleteDAG.
var ErrExclusiveKeyNotFound = errors.New("workflow: exclusive key not found")

// ErrInvalidExclusiveKey is returned (wrapped) by DAG.Submit, before anything
// is written, for an empty ExclusiveKey.
var ErrInvalidExclusiveKey = errors.New("workflow: invalid exclusive key")

// ExclusiveKeyHeldError is the error DAG.Submit returns when an exclusive
// key is held: Key is the held key and DAGID the DAG holding it, Status that
// DAG's status when Submit read it. errors.Is(err, ErrExclusiveKeyHeld)
// matches it. Nothing was written: the same *DAG can be submitted again.
type ExclusiveKeyHeldError struct {
	Key    string
	DAGID  string
	Status DAGStatus
}

func (e *ExclusiveKeyHeldError) Error() string {
	return fmt.Sprintf("workflow: exclusive key %q is held by DAG %s (%s)", e.Key, e.DAGID, e.Status)
}

func (e *ExclusiveKeyHeldError) Unwrap() error { return ErrExclusiveKeyHeld }

// ExclusiveKeyRecord is the stored record of an exclusive key: the DAG that
// claimed it last. It keeps pointing to that DAG after the DAG ends, so
// LatestForKey finds the current or most recent run in one read.
type ExclusiveKeyRecord struct {
	Key       string    `json:"key"`
	DAGID     string    `json:"dag_id"`
	ClaimedAt time.Time `json:"claimed_at"`
}

// ExclusiveClaim is one key claim in a DAGCreate: Record is written in the
// same atomic commit as the DAG, if the key's current revision is
// ExpectedRev (0: the key must be absent; a deleted key counts as absent).
type ExclusiveClaim struct {
	Record      ExclusiveKeyRecord
	ExpectedRev uint64
}

// ExclusiveKey makes the DAG exclusive on key: at most one DAG that is not
// terminal (done, failed, canceled) holds a key at a time, across every
// process of the deployment.
//
//	err := d.Submit(ctx, wf, workflow.ExclusiveKey("upgrade/cluster-eu-1"))
//	var held *workflow.ExclusiveKeyHeldError
//	if errors.As(err, &held) {
//		// held.DAGID is the run in progress
//	}
//
// Submit claims the key in the same atomic commit that creates the DAG, so
// a DAG and its claim exist together or not at all. It fails with
// ErrExclusiveKeyHeld, naming the holder, while the key's last DAG is
// running, pausing or paused (StartPaused included), and takes the key over
// when that DAG is terminal or no longer exists. Of several concurrent
// Submits with a free key, exactly one wins.
//
// A key is arbitrary non-empty text. A DAG may claim several keys (pass the
// option once per key, or add it from a submit hook, which makes a workflow
// type exclusive in one place); a Submit that finds any of them held claims
// none. Each key counts as one record toward Workflow.MaxSubmitBatch.
//
// The key keeps pointing to its last DAG after that DAG ends: LatestForKey
// returns the current or most recent run. DeleteDAG of that DAG removes the
// key record.
func ExclusiveKey(key string) SubmitOption {
	return func(o *submitOptions) { o.exclusiveKeys = append(o.exclusiveKeys, key) }
}

// exclusiveKeySet validates and deduplicates the ExclusiveKey options, in
// order.
func (o submitOptions) exclusiveKeySet() ([]string, error) {
	for _, k := range o.exclusiveKeys {
		if k == "" {
			return nil, fmt.Errorf("%w: key must be non-empty", ErrInvalidExclusiveKey)
		}
	}
	return dedupeStrings(o.exclusiveKeys), nil
}

// claimExclusiveKeys reads each key and builds its claim for dagID. A key
// whose DAG is not terminal fails with *ExclusiveKeyHeldError. A key that
// is absent, points to a terminal DAG or to a DAG that no longer exists is
// claimed at its current revision, so a concurrent claimer makes the commit
// fail instead of both winning.
//
// Both reads go to the stream leader: a lagging replica could show a holder
// as missing or as still running, or the key at an old revision.
//
// A key that points to dagID itself is claimed at its revision without a
// status check: the DAG's create-only meta decides. Either it is this
// *DAG's own earlier commit (a retry after ErrSubmitUncertain, recognized by
// SubmitID) or the DAG ID is taken (ErrStaleRevision), or the ID was deleted
// and the claim is free again.
func claimExclusiveKeys(ctx context.Context, store StateStore, dagID string, keys []string, now time.Time) ([]ExclusiveClaim, error) {
	claims := make([]ExclusiveClaim, 0, len(keys))
	for _, key := range keys {
		rec, rev, err := store.GetExclusiveKey(ctx, key)
		switch {
		case errors.Is(err, ErrExclusiveKeyNotFound):
			rev = 0
		case err != nil:
			return nil, fmt.Errorf("workflow: read exclusive key %q: %w", key, err)
		case rec.DAGID != dagID:
			holder, _, err := store.GetMetaLatest(ctx, rec.DAGID)
			switch {
			case errors.Is(err, ErrDAGNotFound):
				// The holder is gone (DeleteDAG stopped after its meta):
				// the key is free.
			case err != nil:
				return nil, fmt.Errorf("workflow: read holder %s of exclusive key %q: %w", rec.DAGID, key, err)
			case !metaTerminal(holder.Status):
				return nil, &ExclusiveKeyHeldError{Key: key, DAGID: rec.DAGID, Status: holder.Status}
			}
		}
		claims = append(claims, ExclusiveClaim{
			Record:      ExclusiveKeyRecord{Key: key, DAGID: dagID, ClaimedAt: now},
			ExpectedRev: rev,
		})
	}
	return claims, nil
}

// maxClaimAttempts bounds how often Submit claims its keys again after the
// commit lost a race on a key (the key changed between the read and the
// commit). Each retry re-reads the key, so a key a racer now holds ends the
// loop with ErrExclusiveKeyHeld; only a key that keeps changing hands
// between terminal holders, or is deleted again and again, exhausts it.
const maxClaimAttempts = 5

// LatestForKey returns the meta of the DAG an exclusive key points to: the
// DAG holding it, or, if that DAG has ended, the most recent one that
// claimed it. It returns ErrExclusiveKeyNotFound if no DAG has claimed the
// key or DeleteDAG removed its last holder, and ErrDAGNotFound if the key
// points to a DAG whose meta is gone (a DeleteDAG that stopped part way).
// Both reads go to the stream leader.
func LatestForKey(ctx context.Context, wf *Workflow, key string) (DAGMeta, error) {
	rec, _, err := wf.Store.GetExclusiveKey(ctx, key)
	if err != nil {
		return DAGMeta{}, err
	}
	meta, _, err := wf.Store.GetMetaLatest(ctx, rec.DAGID)
	if err != nil {
		return DAGMeta{}, err
	}
	return meta, nil
}

// releaseExclusiveKeys removes the key records that still point to dagID,
// each by CAS on the revision read, so a key another DAG has claimed since
// is left alone. Called by DeleteDAG after the meta is gone: if it stops
// part way, a key left pointing to a DAG with no meta is free anyway.
func releaseExclusiveKeys(ctx context.Context, store StateStore, dagID string, keys []string) error {
	for _, key := range keys {
		rec, rev, err := store.GetExclusiveKey(ctx, key)
		if errors.Is(err, ErrExclusiveKeyNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("workflow: read exclusive key %q: %w", key, err)
		}
		if rec.DAGID != dagID {
			continue
		}
		if err := store.DeleteExclusiveKey(ctx, key, rev); err != nil && !errors.Is(err, ErrStaleRevision) {
			return fmt.Errorf("workflow: delete exclusive key %q: %w", key, err)
		}
	}
	return nil
}
