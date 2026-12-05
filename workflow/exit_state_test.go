package workflow

import (
	"encoding/json"
	"slices"
	"testing"
)

// exitState builds a DAG state: body steps a -> b, plus exit handler x.
func exitState(meta DAGStatus) *DAGState {
	return &DAGState{
		Meta: DAGMeta{ID: "d", Status: meta, ExitHandlers: []string{"x"}},
		Steps: map[string]StepRecord{
			"a": {StepID: "a", Status: StatusPending},
			"b": {StepID: "b", Status: StatusPending, Deps: []string{"a"}},
			"x": {StepID: "x", Status: StatusPending, ExitHandler: true, WaitSignals: []string{exitFenceSignal}},
		},
	}
}

func setStatus(s *DAGState, id string, st StepStatus) {
	rec := s.Steps[id]
	rec.Status = st
	s.Steps[id] = rec
}

func TestExitState_NotReadyWhileBodyRuns(t *testing.T) {
	s := exitState(DAGStatusRunning)
	if got := s.ReadyToRun(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("ready = %v, want [a]: the exit handler is not a root", got)
	}
	setStatus(s, "a", StatusDone)
	if got := s.ReadyToRun(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("ready = %v, want [b]", got)
	}
	if _, ok := s.NeedsExitDecision(); ok {
		t.Fatal("decision due while b is pending")
	}
}

func TestExitState_DecisionAndReady(t *testing.T) {
	cases := []struct {
		name    string
		a, b    StepStatus
		optB    bool
		outcome DAGStatus
	}{
		{"success", StatusDone, StatusDone, false, DAGStatusDone},
		{"failure", StatusDone, StatusFailed, false, DAGStatusFailed},
		{"cascade skip", StatusFailed, StatusSkipped, false, DAGStatusFailed},
		{"optional failure", StatusDone, StatusFailed, true, DAGStatusDone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := exitState(DAGStatusRunning)
			setStatus(s, "a", tc.a)
			setStatus(s, "b", tc.b)
			b := s.Steps["b"]
			b.Optional = tc.optB
			s.Steps["b"] = b
			if got := s.ReadyToRun(); len(got) != 0 {
				t.Fatalf("ready before the decision = %v, want none", got)
			}
			outcome, ok := s.NeedsExitDecision()
			if !ok || outcome != tc.outcome {
				t.Fatalf("NeedsExitDecision = %q, %v; want %q, true", outcome, ok, tc.outcome)
			}
			if _, done := s.Terminal(); done {
				t.Fatal("terminal before the exit handler ran")
			}
			s.Meta.Status = DAGStatusFinalizing
			s.Meta.Outcome = outcome
			if got := s.ReadyToRun(); !slices.Equal(got, []string{"x"}) {
				t.Fatalf("ready after the decision = %v, want [x]", got)
			}
			if _, ok := s.NeedsExitDecision(); ok {
				t.Fatal("decision due twice")
			}
		})
	}
}

func TestExitState_Cancel(t *testing.T) {
	s := exitState(DAGStatusFinalizing)
	s.Meta.Outcome = DAGStatusCanceled
	setStatus(s, "a", StatusRunning)
	if got := s.ReadyToRun(); len(got) != 0 {
		t.Fatalf("ready = %v while a still runs, want none", got)
	}
	if got := s.StragglersToCancel(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("stragglers = %v, want [b]", got)
	}
	setStatus(s, "a", StatusDone)
	if got := s.ReadyToRun(); len(got) != 0 {
		t.Fatalf("ready = %v, want none: b never runs under finalizing, and x waits until b is canceled", got)
	}
	setStatus(s, "b", StatusCanceled)
	if got := s.ReadyToRun(); !slices.Equal(got, []string{"x"}) {
		t.Fatalf("ready = %v after cancel, want [x]", got)
	}
}

func TestExitState_FinalStatus(t *testing.T) {
	cases := []struct {
		outcome DAGStatus
		exit    StepStatus
		opt     bool
		want    DAGStatus
	}{
		{DAGStatusDone, StatusDone, false, DAGStatusDone},
		{DAGStatusDone, StatusFailed, false, DAGStatusFailed},
		{DAGStatusDone, StatusFailed, true, DAGStatusDone},
		{DAGStatusFailed, StatusDone, false, DAGStatusFailed},
		{DAGStatusCanceled, StatusDone, false, DAGStatusCanceled},
		{DAGStatusCanceled, StatusFailed, false, DAGStatusCanceled},
	}
	for _, tc := range cases {
		s := exitState(DAGStatusFinalizing)
		s.Meta.Outcome = tc.outcome
		setStatus(s, "a", StatusDone)
		setStatus(s, "b", StatusDone)
		x := s.Steps["x"]
		x.Status = tc.exit
		x.Optional = tc.opt
		s.Steps["x"] = x
		got, done := s.Terminal()
		if !done || got != tc.want {
			t.Errorf("outcome %s, exit %s (optional %v): Terminal = %s, %v; want %s, true",
				tc.outcome, tc.exit, tc.opt, got, done, tc.want)
		}
		if d := s.DeriveFinalStatus(); d != tc.want {
			t.Errorf("outcome %s, exit %s: DeriveFinalStatus = %s, want %s", tc.outcome, tc.exit, d, tc.want)
		}
	}
}

func TestExitState_TerminalNeedsDecision(t *testing.T) {
	// Every step terminal but the meta still running (a worker older than
	// exit handlers canceled x): not final until the outcome is decided.
	s := exitState(DAGStatusRunning)
	setStatus(s, "a", StatusDone)
	setStatus(s, "b", StatusDone)
	setStatus(s, "x", StatusCanceled)
	if _, done := s.Terminal(); done {
		t.Fatal("terminal without a decision")
	}
}

func TestExitState_FenceSignalNeverBlocksNewCode(t *testing.T) {
	s := exitState(DAGStatusFinalizing)
	s.Meta.Outcome = DAGStatusDone
	setStatus(s, "a", StatusDone)
	setStatus(s, "b", StatusDone)
	if s.signalBlocks(s.Steps["x"]) {
		t.Fatal("the reserved fence signal blocks the exit handler")
	}
	if got := s.WaitingOnSignals(); len(got) != 0 {
		t.Fatalf("WaitingOnSignals = %v, want none", got)
	}
}

func TestExitState_NoExitHandlers_Unchanged(t *testing.T) {
	s := &DAGState{
		Meta: DAGMeta{ID: "d", Status: DAGStatusRunning},
		Steps: map[string]StepRecord{
			"a": {StepID: "a", Status: StatusDone},
			"b": {StepID: "b", Status: StatusFailed},
		},
	}
	if _, ok := s.NeedsExitDecision(); ok {
		t.Fatal("decision for a DAG without exit handlers")
	}
	if got, done := s.Terminal(); !done || got != DAGStatusFailed {
		t.Fatalf("Terminal = %s, %v; want failed, true", got, done)
	}
}

func TestResolveExitOutcome(t *testing.T) {
	ref, _ := json.Marshal(ExitOutcomeRef())
	raw := []json.RawMessage{ref, json.RawMessage(`"id-1"`)}
	out, err := resolveExitOutcome(raw, DAGStatusCanceled)
	if err != nil {
		t.Fatal(err)
	}
	if string(out[0]) != `{"status":"canceled"}` || string(out[1]) != `"id-1"` {
		t.Fatalf("resolved = %s, %s", out[0], out[1])
	}
	if _, err := resolveExitOutcome([]json.RawMessage{ref}, ""); err == nil {
		t.Fatal("resolved an outcome that is not decided")
	}
}

// An armed BreakBefore on an exit handler stops it only once it has arrived:
// the outcome is decided and every other step has ended.
func TestExitState_BreakBeforeArrivesAfterBody(t *testing.T) {
	s := exitState(DAGStatusRunning)
	x := s.Steps["x"]
	x.BreakBefore = []string{"cleanup"}
	s.Steps["x"] = x
	s.Meta.ArmedMatchers = []BPMatcher{BeforeLabel("cleanup")}
	if got := s.BlockedAtBefore(); len(got) != 0 {
		t.Fatalf("blocked = %v while the body runs, want none", got)
	}
	setStatus(s, "a", StatusDone)
	setStatus(s, "b", StatusDone)
	s.Meta.Status = DAGStatusFinalizing
	s.Meta.Outcome = DAGStatusDone
	if got := s.BlockedAtBefore(); !slices.Equal(got, []string{"x"}) {
		t.Fatalf("blocked = %v after the decision, want [x]", got)
	}
	if got := s.ReadyToRun(); len(got) != 0 {
		t.Fatalf("ready = %v, want none: x is stopped at its breakpoint", got)
	}
}
