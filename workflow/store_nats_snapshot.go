package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// SnapshotDAG implements DAGSnapshotter with one batch direct get
// (multi_last, nats-server 2.11+): the last message of the DAG's meta key,
// of every step key and of every signal key, in one request.
//
// The server reads the whole batch under the stream's isolation lock, up to
// the stream's last sequence when the request arrives, and an atomic batch
// commit takes the same lock. So the result is one cut of the bucket: what
// the bucket held at that sequence. Any replica may answer, so the cut can be
// behind the leader (Snapshot retries a missing meta against the leader).
//
// A read the server refuses for having more than 1024 subjects (meta, up to
// 999 steps, signals and the tombstones of deleted keys), or cuts short at
// its byte limit, falls back to snapshotFromWatch.
func (s *NatsStore) SnapshotDAG(ctx context.Context, dagID string) (DAGSnapshot, error) {
	filters := []string{
		kvSubjectPrefix + metaKey(dagID),
		kvSubjectPrefix + dagID + keyStepPrefix + ">",
		kvSubjectPrefix + dagID + keySignalPrefix + "*",
	}
	res, err := s.multiLastRetry(ctx, filters)
	if err != nil {
		return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: %w", dagID, err)
	}
	if res.tooMany || res.truncated {
		return s.snapshotFromWatch(ctx, dagID)
	}
	d := newSnapshotDecoder(dagID)
	for _, e := range res.entries {
		if err := d.add(e.key, e.deleted, e.value); err != nil {
			return DAGSnapshot{}, err
		}
	}
	return d.result()
}

// snapshotFromWatch reads the snapshot through an ordered KV watch on the
// same keys, stopped at the end of its initial values. The watch reads the
// stream in sequence order, so it is a consistent cut too, but it creates
// and deletes a consumer: the fallback, not the default.
func (s *NatsStore) snapshotFromWatch(ctx context.Context, dagID string) (DAGSnapshot, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	w, err := s.kv.WatchFiltered(ctx, []string{
		metaKey(dagID),
		dagID + keyStepPrefix + ">",
		dagID + keySignalPrefix + "*",
	})
	if err != nil {
		return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: watch: %w", dagID, err)
	}
	defer func() { _ = w.Stop() }()
	d := newSnapshotDecoder(dagID)
	for {
		select {
		case <-ctx.Done():
			return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: %w", dagID, ctx.Err())
		case entry, ok := <-w.Updates():
			if !ok {
				return DAGSnapshot{}, fmt.Errorf("workflow: snapshot of DAG %q: watch closed before its snapshot was complete", dagID)
			}
			if entry == nil {
				return d.result()
			}
			op := entry.Operation()
			deleted := op == jetstream.KeyValueDelete || op == jetstream.KeyValuePurge
			if err := d.add(entry.Key(), deleted, entry.Value()); err != nil {
				return DAGSnapshot{}, err
			}
		}
	}
}

// snapshotDecoder folds KV entries of one DAG, in stream order, into a
// DAGSnapshot. A record that does not decode is an error naming its key.
type snapshotDecoder struct {
	dagID      string
	meta       *DAGMeta
	steps      map[string]StepRecord   // step ID → record
	signals    map[string]SignalRecord // KV key → record
	stepPrefix string
	sigPrefix  string
}

func newSnapshotDecoder(dagID string) *snapshotDecoder {
	return &snapshotDecoder{
		dagID:      dagID,
		steps:      map[string]StepRecord{},
		signals:    map[string]SignalRecord{},
		stepPrefix: dagID + keyStepPrefix,
		sigPrefix:  dagID + keySignalPrefix,
	}
}

func (d *snapshotDecoder) add(key string, deleted bool, val []byte) error {
	decodeErr := func(err error) error {
		return fmt.Errorf("workflow: snapshot of DAG %q: decode %s: %w", d.dagID, key, err)
	}
	switch {
	case key == metaKey(d.dagID):
		if deleted {
			d.meta = nil
			return nil
		}
		var meta DAGMeta
		if err := json.Unmarshal(val, &meta); err != nil {
			return decodeErr(err)
		}
		d.meta = &meta
	case strings.HasPrefix(key, d.stepPrefix):
		stepID := strings.TrimPrefix(key, d.stepPrefix)
		if deleted {
			delete(d.steps, stepID)
			return nil
		}
		var rec StepRecord
		if err := json.Unmarshal(val, &rec); err != nil {
			return decodeErr(err)
		}
		d.steps[stepID] = rec
	case strings.HasPrefix(key, d.sigPrefix):
		if deleted {
			delete(d.signals, key)
			return nil
		}
		var rec SignalRecord
		if err := json.Unmarshal(val, &rec); err != nil {
			return decodeErr(err)
		}
		d.signals[key] = rec
	}
	return nil
}

func (d *snapshotDecoder) result() (DAGSnapshot, error) {
	if d.meta == nil {
		return DAGSnapshot{}, ErrDAGNotFound
	}
	snap := DAGSnapshot{
		Meta:    *d.meta,
		Steps:   make([]StepRecord, 0, len(d.steps)),
		Signals: make([]SignalRecord, 0, len(d.signals)),
	}
	for _, rec := range d.steps {
		snap.Steps = append(snap.Steps, rec)
	}
	for _, rec := range d.signals {
		snap.Signals = append(snap.Signals, rec)
	}
	return snap, nil
}

// multiLastResult is the outcome of one batch direct get.
type multiLastResult struct {
	entries []multiLastEntry
	// tooMany: the server refused the read, more subjects matched than it
	// returns in one batch (413).
	tooMany bool
	// truncated: the server stopped at its byte limit with messages left.
	truncated bool
}

type multiLastEntry struct {
	key     string // KV key (subject without the bucket prefix)
	deleted bool   // a delete or purge marker
	value   []byte
}

// multiLastRetry is multiLast, retrying "no responders" for
// noRespondersRetryFor: no server serves direct gets on the stream yet, as
// right after the stream is created or a node starts. nats.go retries that
// for its own requests; this one is raw. A read stores nothing, so a retry is
// always safe.
func (s *NatsStore) multiLastRetry(ctx context.Context, filters []string) (multiLastResult, error) {
	start := time.Now()
	backoff := 5 * time.Millisecond
	for {
		res, err := s.multiLast(ctx, filters)
		if !errors.Is(err, nats.ErrNoResponders) || time.Since(start) >= noRespondersRetryFor {
			return res, err
		}
		if serr := sleepCtx(ctx, backoff+rand.N(backoff)); serr != nil {
			return multiLastResult{}, serr
		}
		backoff = min(2*backoff, 250*time.Millisecond)
	}
}

func (s *NatsStore) multiLast(ctx context.Context, filters []string) (multiLastResult, error) {
	if s.multiLastHook != nil {
		return s.multiLastHook(ctx, filters)
	}
	return s.directMultiLast(ctx, filters)
}

// directMultiLast sends one DIRECT.GET request with multi_last filters (full
// subjects) and collects the replies up to the end-of-batch status. No
// matching subject at all is an empty result, not an error.
func (s *NatsStore) directMultiLast(ctx context.Context, filters []string) (multiLastResult, error) {
	body, err := json.Marshal(struct {
		MultiLast []string `json:"multi_last"`
	}{filters})
	if err != nil {
		return multiLastResult{}, err
	}
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	inbox := s.nc.NewInbox()
	sub, err := s.nc.SubscribeSync(inbox)
	if err != nil {
		return multiLastResult{}, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := s.nc.PublishRequest(s.apiPrefix+"DIRECT.GET."+kvStreamName, inbox, body); err != nil {
		return multiLastResult{}, err
	}
	var res multiLastResult
	for {
		msg, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			return multiLastResult{}, fmt.Errorf("direct get: %w", err)
		}
		switch status := msg.Header.Get("Status"); status {
		case "":
			subj := msg.Header.Get(jetstream.SubjectHeader)
			if !strings.HasPrefix(subj, kvSubjectPrefix) {
				return multiLastResult{}, fmt.Errorf("direct get: reply for unexpected subject %q", subj)
			}
			op := msg.Header.Get("KV-Operation")
			res.entries = append(res.entries, multiLastEntry{
				key:     strings.TrimPrefix(subj, kvSubjectPrefix),
				deleted: op == "DEL" || op == "PURGE",
				value:   msg.Data,
			})
		case "204": // end of batch
			pending, err := strconv.ParseUint(msg.Header.Get("Nats-Num-Pending"), 10, 64)
			if err != nil {
				return multiLastResult{}, fmt.Errorf("direct get: bad end-of-batch pending count: %w", err)
			}
			res.truncated = pending > 0
			return res, nil
		case "404":
			// "No Results" ends an empty read. After messages it means one
			// failed to load: the result would be partial.
			if len(res.entries) > 0 {
				return multiLastResult{}, fmt.Errorf("direct get: 404 %s after %d messages", msg.Header.Get("Description"), len(res.entries))
			}
			return res, nil
		case "413":
			return multiLastResult{tooMany: true}, nil
		case "503":
			return multiLastResult{}, nats.ErrNoResponders
		default:
			return multiLastResult{}, fmt.Errorf("direct get: %s %s", status, msg.Header.Get("Description"))
		}
	}
}

// withTimeout bounds ctx by the JetStream default timeout when it has no
// deadline.
func (s *NatsStore) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, s.timeout)
}

var _ DAGSnapshotter = (*NatsStore)(nil)
var _ DAGSnapshotter = (*MemStore)(nil)
