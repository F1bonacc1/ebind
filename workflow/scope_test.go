package workflow

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/f1bonacc1/ebind/task"
)

// Builder / Scope tests (MemStore/MemBus/captureEnq fakes).

// incDbl is a two-step fragment: in+1, then doubled.
func incDbl(b Builder, in Ref) *Step {
	inc := b.Step("inc", noopA, in)
	return b.Step("dbl", noopA, inc.Ref())
}

func stepRecords(t *testing.T, wf *Workflow, dagID string) map[string]StepRecord {
	t.Helper()
	recs, err := wf.Store.ListSteps(context.Background(), dagID)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]StepRecord, len(recs))
	for _, r := range recs {
		out[r.StepID] = r
	}
	return out
}

func TestScope_PrefixesNestsAndWires(t *testing.T) {
	wf, d, enq := setupDAG(t)
	src := d.Step("src", noopA, 1)
	a := incDbl(d.Scope("node-a"), src.Ref())
	nested := d.Scope("node-b").Scope("inner")
	b := incDbl(nested, src.Ref())
	top := incDbl(d, a.Ref()) // a *DAG is a Builder too: unprefixed IDs
	d.Step("sum", noopC, b.Ref(), top.Ref())

	if a.ID() != "node-a/dbl" || b.ID() != "node-b/inner/dbl" || top.ID() != "dbl" {
		t.Fatalf("ids: a=%q b=%q top=%q", a.ID(), b.ID(), top.ID())
	}
	if d.Path() != "" || nested.Path() != "node-b/inner" {
		t.Fatalf("paths: dag=%q nested=%q", d.Path(), nested.Path())
	}
	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	recs := stepRecords(t, wf, d.ID())
	want := map[string][]string{
		"src":              nil,
		"node-a/inc":       {"src"},
		"node-a/dbl":       {"node-a/inc"},
		"node-b/inner/inc": {"src"},
		"node-b/inner/dbl": {"node-b/inner/inc"},
		"inc":              {"node-a/dbl"},
		"dbl":              {"inc"},
		"sum":              {"node-b/inner/dbl", "dbl"},
	}
	if len(recs) != len(want) {
		t.Fatalf("got %d steps, want %d: %v", len(recs), len(want), recs)
	}
	for id, deps := range want {
		rec, ok := recs[id]
		if !ok {
			t.Errorf("missing step %q", id)
			continue
		}
		if !slices.Equal(rec.Deps, deps) {
			t.Errorf("%s deps = %v, want %v", id, rec.Deps, deps)
		}
	}
	if enq.count() != 1 || enq.nthStepID(0) != "src" {
		t.Errorf("roots enqueued = %d (first %q), want just src", enq.count(), enq.nthStepID(0))
	}
}

func TestScope_OptionOrder(t *testing.T) {
	wf, _, _ := setupDAG(t)
	dagPolicy := task.RetryPolicy{MaximumAttempts: 9}
	scopePolicy := task.RetryPolicy{MaximumAttempts: 3}
	stepPolicy := task.RetryPolicy{MaximumAttempts: 1}

	d := New(WithRetry(dagPolicy))
	gate := d.Step("gate", noopA, 0)
	outer := d.Scope("outer", WithStepRetry(scopePolicy), BreakBefore("outer"), After(gate))
	inner := outer.Scope("inner", OnTarget("rack-3"), BreakBefore("inner"))
	inner.StepOpts("own", noopA, []StepOption{WithStepRetry(stepPolicy), OnTarget("rack-9"), BreakBefore("own")}, 1)
	inner.Step("plain", noopA, 2)
	outer.Step("shallow", noopA, 3)

	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	recs := stepRecords(t, wf, d.ID())

	if got := recs["gate"].Policy; got == nil || got.MaximumAttempts != 9 {
		t.Errorf("unscoped step policy = %+v, want the DAG default", got)
	}

	own := recs["outer/inner/own"]
	if own.Policy == nil || own.Policy.MaximumAttempts != 1 {
		t.Errorf("own policy = %+v, want the step's own", own.Policy)
	}
	if own.Placement == nil || own.Placement.Target != "rack-9" {
		t.Errorf("own placement = %+v, want the step's own target", own.Placement)
	}
	if !slices.Equal(own.BreakBefore, []string{"outer", "inner", "own"}) {
		t.Errorf("own BreakBefore = %v, want outer, inner, own", own.BreakBefore)
	}
	if !slices.Equal(own.Deps, []string{"gate"}) {
		t.Errorf("own deps = %v, want the scope's After(gate)", own.Deps)
	}

	plain := recs["outer/inner/plain"]
	if plain.Policy == nil || plain.Policy.MaximumAttempts != 3 {
		t.Errorf("plain policy = %+v, want the scope's (overrides the DAG default)", plain.Policy)
	}
	if plain.Placement == nil || plain.Placement.Target != "rack-3" {
		t.Errorf("plain placement = %+v, want the inner scope's target", plain.Placement)
	}
	if !slices.Equal(plain.BreakBefore, []string{"outer", "inner"}) {
		t.Errorf("plain BreakBefore = %v", plain.BreakBefore)
	}

	shallow := recs["outer/shallow"]
	if shallow.Placement != nil {
		t.Errorf("an inner scope's option leaked to its parent: %+v", shallow.Placement)
	}
	if !slices.Equal(shallow.BreakBefore, []string{"outer"}) {
		t.Errorf("shallow BreakBefore = %v", shallow.BreakBefore)
	}
}

// Path gives a fragment per-instance signal names; at the top level the name
// is unchanged.
func TestScope_PathForPerInstanceSignals(t *testing.T) {
	wf, d, _ := setupDAG(t)
	approve := func(b Builder) *Step {
		return b.StepOpts("apply", noopA, []StepOption{WaitForSignal(path.Join(b.Path(), "approved"))}, 1)
	}
	approve(d.Scope("node-a"))
	approve(d.Scope("node-b").Scope("x"))
	d.Step("other", noopA, 0)
	approve(d)

	if err := d.Submit(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	recs := stepRecords(t, wf, d.ID())
	for id, want := range map[string]string{
		"node-a/apply":   "node-a/approved",
		"node-b/x/apply": "node-b/x/approved",
		"apply":          "approved",
	} {
		if got := recs[id].WaitSignals; !slices.Equal(got, []string{want}) {
			t.Errorf("%s WaitSignals = %v, want [%s]", id, got, want)
		}
	}
}

func TestScope_InvalidNameFailsSubmitAndPersistsNothing(t *testing.T) {
	for _, name := range []string{"", "a.b", "a/b", "a b", "a:b", "é"} {
		t.Run(name, func(t *testing.T) {
			wf, d, enq := setupDAG(t)
			d.Step("ok", noopA, 1)
			incDbl(d.Scope(name), Ref{StepID: "ok"})
			err := d.Submit(context.Background(), wf)
			if !errors.Is(err, ErrInvalidScopeName) {
				t.Fatalf("Submit = %v, want ErrInvalidScopeName", err)
			}
			assertNothingPersisted(t, wf, d.ID(), enq)
		})
	}
}

// The first invalid name wins, even when nested under a valid one.
func TestScope_InvalidNestedName(t *testing.T) {
	wf, d, _ := setupDAG(t)
	incDbl(d.Scope("good").Scope("bad.name"), Ref{StepID: "x"})
	d.Scope("also bad")
	err := d.Submit(context.Background(), wf)
	if !errors.Is(err, ErrInvalidScopeName) || !strings.Contains(err.Error(), `"bad.name"`) {
		t.Fatalf("Submit = %v, want ErrInvalidScopeName for %q", err, "bad.name")
	}
}

func TestScope_EmptyLocalIDFailsSubmit(t *testing.T) {
	wf, d, enq := setupDAG(t)
	d.Scope("node-a").Step("", noopA, 1)
	if err := d.Submit(context.Background(), wf); !errors.Is(err, ErrInvalidStepID) {
		t.Fatalf("Submit = %v, want ErrInvalidStepID", err)
	}
	assertNothingPersisted(t, wf, d.ID(), enq)
}

func TestScope_DuplicateFullIDPanics(t *testing.T) {
	d := New()
	d.Step("node-a/inc", noopA, 1)
	defer func() {
		if recover() == nil {
			t.Fatal("expected a duplicate step id panic")
		}
	}()
	d.Scope("node-a").Step("inc", noopA, 1)
}

func TestSubmit_ValidatesStepIDs(t *testing.T) {
	valid := []string{"a", "a/b", "a.b", "A-Z_0=9", "node-a/meta", "metadata", "x.metadata"}
	for _, id := range valid {
		t.Run("valid/"+id, func(t *testing.T) {
			wf, d, _ := setupDAG(t)
			d.Step(id, noopA, 1)
			if err := d.Submit(context.Background(), wf); err != nil {
				t.Fatalf("Submit(%q) = %v, want nil", id, err)
			}
		})
	}
	invalid := []string{"", "a:b", "a b", "a*", "a>", "a\tb", ".a", "a.", "a..b", "meta", "x.meta", "é"}
	for _, id := range invalid {
		t.Run("invalid/"+id, func(t *testing.T) {
			wf, d, enq := setupDAG(t)
			// A valid step first: nothing may be persisted, not even it.
			d.Step("first", noopA, 1)
			d.Step(id, noopA, 1)
			if err := d.Submit(context.Background(), wf); !errors.Is(err, ErrInvalidStepID) {
				t.Fatalf("Submit(%q) = %v, want ErrInvalidStepID", id, err)
			}
			assertNothingPersisted(t, wf, d.ID(), enq)
		})
	}
}

func assertNothingPersisted(t *testing.T, wf *Workflow, dagID string, enq *captureEnq) {
	t.Helper()
	if _, _, err := wf.Store.GetMeta(context.Background(), dagID); !errors.Is(err, ErrDAGNotFound) {
		t.Errorf("GetMeta = %v, want ErrDAGNotFound", err)
	}
	if recs := stepRecords(t, wf, dagID); len(recs) != 0 {
		t.Errorf("persisted steps: %v", recs)
	}
	if enq.count() != 0 {
		t.Errorf("enqueues = %d, want 0", enq.count())
	}
}
