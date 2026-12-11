package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Exit handlers (#45): steps that run once after the rest of the DAG has
// ended, however it ended (done, failed or canceled).
//
// Lifecycle of a DAG with exit handlers:
//
//	running ──(every other step terminal)──► finalizing, Outcome = done|failed
//	running|pausing|paused ──(Cancel)──────► finalizing, Outcome = canceled
//	finalizing ──(every exit handler terminal)──► final status
//
// Each arrow into finalizing is a meta CAS, so Cancel and the natural end race
// on one write: the first decides Outcome, which never changes after. The
// final status is Outcome, except that done becomes failed when a non-optional
// exit handler did not end done.

// exitFenceSignal is put in every exit handler's WaitSignals and is never
// delivered. It keeps workers older than exit handlers from dispatching the
// step (to them it is a dep-less step waiting on a signal). New code ignores
// it: exitBlocks is the gate. Signal refuses reserved names, so nobody can
// deliver it.
const exitFenceSignal = reservedSignalPrefix + "/exit"

// reservedSignalPrefix starts every signal name ebind keeps for itself.
const reservedSignalPrefix = "__ebind"

// isReservedSignal reports whether name is kept for ebind's own use.
func isReservedSignal(name string) bool { return strings.HasPrefix(name, reservedSignalPrefix) }

// ExitHandler marks a step as an exit handler: it runs exactly once, after
// every other step of the DAG is terminal, whatever their outcome, including
// after Cancel. Use it for clean-up, compensation, releasing an external lock
// or notifying another system.
//
// The handler can receive the DAG's outcome through an ExitOutcomeRef()
// argument:
//
//	d.StepOpts("abort-if-needed", AbortUpgrade,
//		[]workflow.StepOption{workflow.ExitHandler()}, workflow.ExitOutcomeRef(), upgradeID)
//
//	func AbortUpgrade(ctx context.Context, out workflow.ExitOutcome, id string) error {
//		if out.Status == workflow.DAGStatusDone {
//			return nil
//		}
//		...
//	}
//
// While exit handlers run the DAG is DAGStatusFinalizing, with the decided
// outcome in DAGMeta.Outcome; it then ends with that outcome. A failed exit
// handler turns a done outcome into failed, unless the handler is Optional().
//
// A DAG may have several exit handlers; they run in parallel. An exit handler
// gets the normal retry policy, OnTarget placement and BreakBefore
// breakpoints. It may take literal args, ExitOutcomeRef() and RefOrDefault()
// of other steps. Rejected at Submit: Ref() (a required ref would skip the
// clean-up when that step failed), After, AfterAny, ColocateWith,
// FollowTargetOf, WaitForSignal, SignalRef and BreakAfter, any ref to
// another exit handler, and any step that depends on an exit handler. Steps
// added in a handler (FromContext) can't be exit handlers.
//
// Pause holds no exit handler, and a finalizing DAG can't be paused: stop
// before the clean-up with a BreakBefore breakpoint instead.
//
// Every worker must run a release with exit handlers before a DAG that uses
// them is submitted: an older worker's Cancel writes canceled at once, and
// the exit handlers never run.
func ExitHandler() StepOption { return func(s *Step) { s.exit = true } }

// ExitOutcome is the argument ExitOutcomeRef() resolves to.
type ExitOutcome struct {
	// Status is the decided outcome: DAGStatusDone, DAGStatusFailed or
	// DAGStatusCanceled.
	Status DAGStatus `json:"status"`
}

const exitOutcomeMarker = "__ebind_exit_outcome__"

// ExitRef is the placeholder ExitOutcomeRef returns.
type ExitRef struct{}

// ExitOutcomeRef returns an argument placeholder that an exit handler
// receives as an ExitOutcome. Only exit handlers may use it.
func ExitOutcomeRef() ExitRef { return ExitRef{} }

// MarshalJSON stores the placeholder in the step's args.
func (ExitRef) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]bool{exitOutcomeMarker: true})
}

func isExitOutcomeRef(raw json.RawMessage) bool {
	return bytes.Contains(raw, []byte(`"`+exitOutcomeMarker+`"`))
}

// hasExitOutcomeArg reports whether args hold an ExitOutcomeRef.
func hasExitOutcomeArg(args []any) bool {
	for _, a := range args {
		if _, ok := a.(ExitRef); ok {
			return true
		}
	}
	return false
}

// resolveExitOutcome replaces every ExitOutcomeRef in rawArgs with the
// outcome. The outcome is DAGMeta.Outcome, fixed once decided, so every
// dispatch of a step builds the same payload.
func resolveExitOutcome(rawArgs []json.RawMessage, outcome DAGStatus) ([]json.RawMessage, error) {
	var payload json.RawMessage
	for i, raw := range rawArgs {
		if !isExitOutcomeRef(raw) {
			continue
		}
		if outcome == "" {
			return nil, fmt.Errorf("resolve args: ExitOutcomeRef before the DAG's outcome is decided")
		}
		if payload == nil {
			b, err := json.Marshal(ExitOutcome{Status: outcome})
			if err != nil {
				return nil, err
			}
			payload = b
		}
		rawArgs[i] = payload
	}
	return rawArgs, nil
}

// validateExitSteps checks the exit-handler rules of a DAG being submitted.
// Called under d.mu, after detectCycles (so every dep exists).
func (d *DAG) validateExitSteps() error {
	body := 0
	for _, s := range d.steps {
		if !s.exit {
			body++
		}
	}
	if body == 0 {
		return fmt.Errorf("workflow: DAG has only exit handlers; it needs at least one other step")
	}
	for _, s := range d.steps {
		if !s.exit {
			if hasExitOutcomeArg(s.args) {
				return fmt.Errorf("workflow: step %q: ExitOutcomeRef is only for exit handlers", s.id)
			}
			for _, dep := range s.allDeps() {
				if d.stepMap[dep].exit {
					return fmt.Errorf("workflow: step %q depends on exit handler %q; nothing may depend on an exit handler", s.id, dep)
				}
			}
			continue
		}
		if len(s.afterDeps) > 0 || len(s.afterAnyDeps) > 0 {
			return fmt.Errorf("workflow: exit handler %q: After, AfterAny, ColocateWith and FollowTargetOf are not allowed; it runs after every other step", s.id)
		}
		for _, a := range s.args {
			r, ok := a.(Ref)
			if !ok {
				continue
			}
			if r.Mode != RefModeOrDefault {
				return fmt.Errorf("workflow: exit handler %q: Ref(%q) would skip the exit handler when %q fails; use RefOrDefault", s.id, r.StepID, r.StepID)
			}
			if d.stepMap[r.StepID].exit {
				return fmt.Errorf("workflow: exit handler %q refers to exit handler %q", s.id, r.StepID)
			}
		}
		if len(s.waitSignalNames()) > 0 {
			return fmt.Errorf("workflow: exit handler %q: WaitForSignal and SignalRef are not allowed", s.id)
		}
		if s.hasBreakAfter {
			return fmt.Errorf("workflow: exit handler %q: BreakAfter is not allowed; nothing depends on an exit handler", s.id)
		}
	}
	return nil
}

// decideExit moves a running DAG with exit handlers to finalizing once every
// other step is terminal, recording the outcome. The decision is made from
// stored step records (terminal records never change), never from a
// scheduler's in-memory state, which can hold a stale cascade skip. It
// returns the meta as it now is; decided is false when the DAG is not ready
// to decide or is no longer running.
func decideExit(ctx context.Context, store StateStore, dagID string) (meta DAGMeta, decided bool, err error) {
	for attempt := 0; attempt < 5; attempt++ {
		meta, rev, err := store.GetMeta(ctx, dagID)
		if err != nil {
			return DAGMeta{}, false, err
		}
		if meta.Status != DAGStatusRunning {
			return meta, false, nil
		}
		// Settled read: a step list can miss a dynamic step added while it
		// was read, which this decision would then cancel as a straggler.
		steps, settled, err := settledSteps(ctx, store, dagID)
		if err != nil || !settled {
			return meta, false, err
		}
		fresh := &DAGState{Meta: meta, Steps: make(map[string]StepRecord, len(steps))}
		for _, rec := range steps {
			fresh.Steps[rec.StepID] = rec
		}
		outcome, ok := fresh.NeedsExitDecision()
		if !ok {
			return meta, false, nil
		}
		meta.Status = DAGStatusFinalizing
		meta.Outcome = outcome
		meta.FinalizingAt = time.Now().UTC()
		if err := store.PutMeta(ctx, dagID, meta, rev); err != nil {
			if errors.Is(err, ErrStaleRevision) {
				continue // Cancel, Pause or a breakpoint arm wrote first: look again
			}
			return meta, false, err
		}
		return meta, true, nil
	}
	return DAGMeta{}, false, fmt.Errorf("workflow: decide exit outcome of %s: %w", dagID, ErrStaleRevision)
}
