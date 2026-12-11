package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Atomic batch publish (nats-server 2.12+): every message carries the batch
// ID and its 1-based position; the last one also carries the commit marker.
// The server stores nothing until the commit, then stores every message or
// none. Expected-sequence headers are checked per message inside the batch.
const (
	hdrBatchID        = "Nats-Batch-Id"
	hdrBatchSeq       = "Nats-Batch-Sequence"
	hdrBatchCommit    = "Nats-Batch-Commit"
	hdrExpLastSubjSeq = "Nats-Expected-Last-Subject-Sequence"
)

// JetStream API error codes an atomic batch can fail with.
const (
	jsErrWrongLastSeq     jetstream.ErrorCode = 10071
	jsErrAtomicDisabled   jetstream.ErrorCode = 10174
	jsErrBatchTooLarge    jetstream.ErrorCode = 10199
	jsErrBatchTooInflight jetstream.ErrorCode = 10210
)

// errBatchBusy: the stream already has its maximum of open batches (50 by
// default). Transient; nothing was stored.
var errBatchBusy = errors.New("workflow: too many atomic batches in flight")

// How long an atomic batch keeps retrying transient rejections. A disabled
// atomic flag is retried briefly too: a new process between creating the
// bucket and enabling the flag (NewNatsStore) leaves it off for a moment.
// "No responders" is retried for the same reason nats.go's
// jetstream.Publish retries it (for 500ms): right after the stream is
// created, or while its leader changes, a server may not know yet who serves
// the subject. Raw batch requests do not get that retry, and CI showed the
// window can last longer than nats.go's.
var (
	batchBusyRetryFor      = 10 * time.Second
	atomicDisabledRetryFor = 2 * time.Second
	noRespondersRetryFor   = 2 * time.Second
)

// batchMsg is one KV write of an atomic batch. expect is the key's expected
// last revision: 0 for a key with no message at all. anyRev drops the check:
// the message is a plain put, whatever the key holds.
type batchMsg struct {
	key    string
	data   []byte
	expect uint64
	anyRev bool
}

// batchAck is the reply to a batch's first message (empty on success) and to
// its commit.
type batchAck struct {
	Error *jetstream.APIError `json:"error,omitempty"`
	Seq   uint64              `json:"seq"`
	Batch string              `json:"batch"`
	Count int                 `json:"count"`
}

// CreateDAG implements StateStore with one atomic batch: the meta, then every
// step record, then the input, each create-only, then each exclusive key
// claim, expected at its claim's revision. Step revisions are derived from the commit ack: a
// batch is stored as consecutive sequences ending at the ack's seq.
func (s *NatsStore) CreateDAG(ctx context.Context, c DAGCreate) (map[string]uint64, error) {
	dagID := c.Meta.ID
	msgs := make([]batchMsg, 0, 1+len(c.Steps))
	data, err := json.Marshal(c.Meta)
	if err != nil {
		return nil, err
	}
	msgs = append(msgs, batchMsg{key: metaKey(dagID), data: data})
	for _, rec := range c.Steps {
		data, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, batchMsg{key: stepKey(dagID, rec.StepID), data: data})
	}
	if c.Input != nil {
		// After the steps, so the step revisions stay first+1..first+n.
		// Create-only like the steps: DAG IDs are not validated, so the
		// input key of DAG "p.step.q" is the key of step "q.input" of DAG
		// "p", and a plain put could overwrite that step.
		msgs = append(msgs, batchMsg{key: inputKey(dagID), data: c.Input})
	}
	for _, c := range c.Claims {
		data, err := json.Marshal(c.Record)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, batchMsg{key: exclusiveKey(c.Record.Key), data: data, expect: c.ExpectedRev})
	}

	resolved := false
	for {
		first, err := s.publishAtomicRetry(ctx, msgs)
		switch {
		case err == nil:
			revs := make(map[string]uint64, len(c.Steps))
			for i, rec := range c.Steps {
				revs[rec.StepID] = first + 1 + uint64(i)
			}
			return revs, nil
		case errors.Is(err, ErrStaleRevision) && !resolved:
			// Create-only means "no live record". A key that held a record
			// and was deleted (DeleteDAG, then a Submit that reuses the
			// pinned DAG ID) still has its tombstone as last message, which
			// an expected sequence of 0 rejects. Resolve once: a live key is
			// a real conflict, a tombstone is expected at its own sequence.
			live, rerr := s.expectTombstones(ctx, msgs)
			if rerr != nil {
				return nil, rerr
			}
			if live {
				return nil, err
			}
			resolved = true
			continue
		default:
			return nil, err
		}
	}
}

// CompleteStep implements StateStore with one atomic batch of two messages:
// the step record, CAS'd on expectedRev, then the result as a plain put. The
// server stores both or neither, so the window where a step was done without
// its result (#52) is gone. The step is the batch's first message, so its
// new revision is the first sequence of the commit.
func (s *NatsStore) CompleteStep(ctx context.Context, dagID, stepID string, rec StepRecord, expectedRev uint64, result []byte) (uint64, error) {
	if expectedRev == 0 {
		return 0, ErrStaleRevision // CompleteStep never creates a step
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return 0, err
	}
	return s.publishAtomicRetry(ctx, []batchMsg{
		{key: stepKey(dagID, stepID), data: data, expect: expectedRev},
		{key: resultKey(dagID, stepID), data: result, anyRev: true},
	})
}

// publishAtomicRetry is publishAtomic, retrying the transient rejections: a
// full in-flight table (for batchBusyRetryFor), a disabled atomic flag (for
// atomicDisabledRetryFor) and no responders before the commit (for
// noRespondersRetryFor). Each of them means nothing was stored.
func (s *NatsStore) publishAtomicRetry(ctx context.Context, msgs []batchMsg) (uint64, error) {
	start := time.Now()
	backoff := 5 * time.Millisecond
	for {
		first, err := s.publishAtomic(ctx, msgs)
		switch {
		case errors.Is(err, errBatchBusy) && time.Since(start) < batchBusyRetryFor,
			errors.Is(err, ErrAtomicPublishDisabled) && time.Since(start) < atomicDisabledRetryFor,
			retryNoResponders(err) && time.Since(start) < noRespondersRetryFor:
			if serr := sleepCtx(ctx, backoff+rand.N(backoff)); serr != nil {
				return 0, serr
			}
			backoff = min(2*backoff, 250*time.Millisecond)
		default:
			return first, err
		}
	}
}

// retryNoResponders reports whether err is "no responders" before the
// commit. No server took the batch's first message, so nothing was stored
// and the batch can be sent again. The commit's own errors are wrapped in
// ErrSubmitUncertain and are never retried: the outcome is unknown there.
func retryNoResponders(err error) bool {
	return errors.Is(err, nats.ErrNoResponders) && !errors.Is(err, ErrSubmitUncertain)
}

// expectTombstones reads the last message of each create-only key (expected
// sequence 0) from the stream leader. It reports true if any of them holds a
// live record; otherwise it sets each one's expected sequence to its key's
// tombstone (0 when the key has no message). Messages expected at a
// revision (an exclusive key takeover) or at any revision are left as they
// are: a mismatch there is a real conflict.
func (s *NatsStore) expectTombstones(ctx context.Context, msgs []batchMsg) (bool, error) {
	for i := range msgs {
		if msgs[i].anyRev || msgs[i].expect != 0 {
			continue
		}
		_, seq, live, err := s.leaderMsg(ctx, kvSubjectPrefix+msgs[i].key)
		if err != nil {
			return false, err
		}
		if live {
			return true, nil
		}
		msgs[i].expect = seq
	}
	return false, nil
}

// publishAtomic publishes msgs as one atomic batch and returns the sequence
// (KV revision) of the first message.
//
// The first message is sent as a request so a disabled flag or a full
// in-flight table fails before the rest is sent. The commit is sent last,
// and only if ctx is still live: a batch that never commits is discarded by
// the server, so every error before the commit means nothing was stored.
// After the commit is sent, its reply is awaited on a context detached from
// the caller's (bounded by the JetStream timeout), so a caller that gives up
// at that moment does not turn a definite outcome into an unknown one. A
// commit whose reply never arrives returns ErrSubmitUncertain.
func (s *NatsStore) publishAtomic(ctx context.Context, msgs []batchMsg) (uint64, error) {
	id := uuid.NewString()
	for i, m := range msgs {
		nm := nats.NewMsg(kvSubjectPrefix + m.key)
		nm.Data = m.data
		nm.Header.Set(hdrBatchID, id)
		nm.Header.Set(hdrBatchSeq, strconv.Itoa(i+1))
		if !m.anyRev {
			nm.Header.Set(hdrExpLastSubjSeq, strconv.FormatUint(m.expect, 10))
		}

		if i == len(msgs)-1 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			nm.Header.Set(hdrBatchCommit, "1")
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
			reply, err := s.nc.RequestMsgWithContext(cctx, nm)
			cancel()
			if err != nil {
				return 0, fmt.Errorf("%w: commit reply: %w", ErrSubmitUncertain, err)
			}
			var ack batchAck
			if err := json.Unmarshal(reply.Data, &ack); err != nil {
				return 0, fmt.Errorf("%w: decode commit reply: %w", ErrSubmitUncertain, err)
			}
			if ack.Error != nil {
				return 0, batchError(ack.Error)
			}
			if ack.Batch != id || ack.Count != len(msgs) || ack.Seq < uint64(len(msgs)) {
				return 0, fmt.Errorf("%w: unexpected commit reply %q", ErrSubmitUncertain, reply.Data)
			}
			return ack.Seq - uint64(len(msgs)) + 1, nil
		}

		if i == 0 {
			reply, err := s.requestMsg(ctx, nm)
			if err != nil {
				return 0, err
			}
			if len(reply.Data) > 0 {
				var ack batchAck
				if err := json.Unmarshal(reply.Data, &ack); err != nil {
					return 0, fmt.Errorf("workflow: decode batch reply: %w", err)
				}
				if ack.Error != nil {
					return 0, batchError(ack.Error)
				}
			}
			continue
		}
		if err := s.nc.PublishMsg(nm); err != nil {
			return 0, err
		}
	}
	return 0, errors.New("workflow: empty atomic batch")
}

// requestMsg sends a request bounded by the JetStream default timeout when
// ctx has no deadline.
func (s *NatsStore) requestMsg(ctx context.Context, nm *nats.Msg) (*nats.Msg, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	return s.nc.RequestMsgWithContext(ctx, nm)
}

// batchError maps a batch rejection to the store's errors. Every rejection
// means nothing of the batch was stored.
func batchError(e *jetstream.APIError) error {
	switch e.ErrorCode {
	case jsErrWrongLastSeq:
		return fmt.Errorf("%w: %s", ErrStaleRevision, e.Description)
	case jsErrAtomicDisabled:
		return fmt.Errorf("%w: %s", ErrAtomicPublishDisabled, e.Description)
	case jsErrBatchTooLarge:
		return fmt.Errorf("%w: %s", ErrDAGTooLarge, e.Description)
	case jsErrBatchTooInflight:
		return fmt.Errorf("%w: %s", errBatchBusy, e.Description)
	}
	return e
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// kvStreamConfig is the stream behind a KV bucket, exactly as nats.go's
// CreateKeyValue builds it for KeyValueConfig{Bucket, Replicas} (the KV
// spec, ADR-8), plus AllowAtomicPublish, which KeyValueConfig cannot express.
// TestKVStreamConfig_MatchesCreateKeyValue fails if nats.go's version
// drifts from this one.
func kvStreamConfig(bucket string, replicas int) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:               "KV_" + bucket,
		Subjects:           []string{"$KV." + bucket + ".>"},
		MaxMsgsPerSubject:  1,
		MaxBytes:           -1,
		MaxMsgSize:         -1,
		Storage:            jetstream.FileStorage,
		Replicas:           replicas,
		AllowRollup:        true,
		DenyDelete:         true,
		Duplicates:         2 * time.Minute,
		MaxMsgs:            -1,
		MaxConsumers:       -1,
		AllowDirect:        true,
		Discard:            jetstream.DiscardNew,
		AllowAtomicPublish: true,
	}
}

// openOrCreateBucket opens the KV bucket, creating its stream with atomic
// publish already enabled if it is missing, so every process of a
// deployment can start at once: the first create wins, the others find the
// stream (an identical create also succeeds) with the config they want and
// write nothing. Only a bucket made by an older release (atomic publish off)
// or a replica-count change needs a config update, done in place rather
// than through CreateOrUpdateKeyValue, which rewrites the whole config from
// KeyValueConfig and so would switch atomic publish off on every start.
func openOrCreateBucket(ctx context.Context, js jetstream.JetStream, replicas int) (jetstream.KeyValue, error) {
	want := kvStreamConfig(kvBucketName, replicas)
	st, err := js.Stream(ctx, kvStreamName)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		st, err = js.CreateStream(ctx, want)
		if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			// Another process created it first, with a config that differs
			// from ours (e.g. another replica count): open it and reconcile.
			st, err = js.Stream(ctx, kvStreamName)
		}
	}
	if err != nil {
		return nil, err
	}
	cfg := st.CachedInfo().Config
	if cfg.Replicas != replicas || !cfg.AllowAtomicPublish {
		cfg.Replicas = replicas
		cfg.AllowAtomicPublish = true
		updated, err := js.UpdateStream(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("update stream %s: %w", kvStreamName, err)
		}
		cfg = updated.CachedInfo().Config
	}
	if !cfg.AllowAtomicPublish {
		return nil, fmt.Errorf("stream %s did not keep atomic publish enabled: ebind needs nats-server 2.12 or later", kvStreamName)
	}
	return js.KeyValue(ctx, kvBucketName)
}
