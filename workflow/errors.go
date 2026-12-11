package workflow

import "errors"

// ErrStepFailed is returned by Await when the target step (or an upstream mandatory
// step whose failure cascaded) ended in a failed status.
var ErrStepFailed = errors.New("workflow: step failed")

// ErrStepSkipped is returned by Await when the target step was skipped because an
// upstream step this step depended on (via Ref, not RefOrDefault) failed or was skipped.
var ErrStepSkipped = errors.New("workflow: step skipped")

// ErrStepCanceled is returned by Await when the target step was canceled before it started.
var ErrStepCanceled = errors.New("workflow: step canceled")

// ErrDAGNotFound is returned when a DAG ID has no meta record in the store.
var ErrDAGNotFound = errors.New("workflow: DAG not found")

// ErrDAGCanceled is returned when a DAG no longer accepts new work because it was canceled.
var ErrDAGCanceled = errors.New("workflow: DAG canceled")

// ErrDAGFinalizing is returned when a DAG no longer accepts new steps because
// its outcome is decided and only its exit handlers run (DAGStatusFinalizing).
var ErrDAGFinalizing = errors.New("workflow: DAG finalizing")

// ErrStepNotFound is returned when a step ID is not registered in the DAG.
var ErrStepNotFound = errors.New("workflow: step not found")

// ErrSignalNotFound is returned by GetSignal when the named signal has not
// been delivered to the DAG.
var ErrSignalNotFound = errors.New("workflow: signal not found")

// ErrCycle is returned by DAG.Submit if the graph contains a cycle.
var ErrCycle = errors.New("workflow: cycle detected")

// ErrDuplicateStep is returned by DAGState.AddStep when the step ID is already
// used. DAG.Step and DAG.StepOpts panic on a duplicate ID instead.
var ErrDuplicateStep = errors.New("workflow: duplicate step ID")

// ErrInvalidStepID is returned (wrapped) by DAG.Submit, before anything is
// persisted, for a step ID the store cannot hold: empty, a character outside
// [-/_=.a-zA-Z0-9], a leading or trailing '.', "..", or "meta" / a ".meta"
// suffix (which collides with DAG meta keys).
var ErrInvalidStepID = errors.New("workflow: invalid step ID")

// ErrInvalidScopeName is returned (wrapped) by DAG.Submit when Builder.Scope
// was called with a name that is not [A-Za-z0-9_=-]+.
var ErrInvalidScopeName = errors.New("workflow: invalid scope name")

// ErrInputNotFound is returned by GetInput, GetInputRaw and ContextDAG.Input
// for a DAG submitted without WithInput.
var ErrInputNotFound = errors.New("workflow: DAG has no input")

// ErrInputTooLarge is returned (wrapped) by DAG.Submit, before anything is
// written, when the WithInput value exceeds Workflow.MaxInputBytes.
var ErrInputTooLarge = errors.New("workflow: DAG input too large")

// ErrStaleRevision is returned by stores when a CAS operation finds a newer revision.
var ErrStaleRevision = errors.New("workflow: stale revision")

// ErrDAGTooLarge is returned (wrapped) by DAG.Submit, before anything is
// written, when the DAG has more records (its meta plus one per step) than
// one atomic commit can hold: Workflow.MaxSubmitBatch, or the NATS server's
// max_batch_size if that is lower. Raise the server limit and
// Workflow.MaxSubmitBatch together, or split the work into several DAGs.
var ErrDAGTooLarge = errors.New("workflow: DAG too large for one atomic submit")

// ErrSubmitUncertain is returned (wrapped) by DAG.Submit when the commit was
// sent but its reply never arrived, so the DAG may or may not exist. Call
// Submit again on the same *DAG: it either commits now or recognizes its own
// earlier commit and returns nil. It never creates the DAG twice.
var ErrSubmitUncertain = errors.New("workflow: submit outcome unknown")

// ErrAtomicPublishDisabled is returned (wrapped) by NatsStore.CreateDAG when
// the KV bucket's stream does not allow atomic batch publish. NewNatsStore
// (and NewFromNATS) enables it; a process running an ebind release older
// than this one turns it off again when it starts, because it rewrites the
// bucket config. Upgrade every process that calls NewFromNATS or
// NewNatsStore.
var ErrAtomicPublishDisabled = errors.New("workflow: atomic publish disabled on the KV bucket")

// errStepNotEnqueueable is an internal sentinel returned by persistStatus when
// the step record in the store cannot transition to the requested status:
// either it is already terminal (e.g. canceled by a concurrent Cancel call) or
// it is held by a concurrent Pause (held→running is refused — the step-level
// pause fence). Callers handling newly-ready steps must not proceed to enqueue.
var errStepNotEnqueueable = errors.New("workflow: step not enqueueable")

// ErrDAGNotRunning is returned by Pause when the DAG is not in running status.
var ErrDAGNotRunning = errors.New("workflow: DAG not running")

// ErrDAGNotPaused is returned by Resume when the DAG is not in paused status.
var ErrDAGNotPaused = errors.New("workflow: DAG not paused")

// ErrInvalidMatcher is returned (wrapped) by BPMatcher.Validate and by every API
// that accepts a breakpoint matcher, for an unknown position or kind, an empty
// pattern, or a malformed glob.
var ErrInvalidMatcher = errors.New("workflow: invalid breakpoint matcher")

// ErrDAGTerminal is returned by WaitForBreakpoint when the DAG reaches (or is
// already in) a terminal status (done, failed, canceled), so nothing can stop
// at a breakpoint anymore.
var ErrDAGTerminal = errors.New("workflow: DAG is terminal")
