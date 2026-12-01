package workflow

import (
	"fmt"
	"strings"
)

// Builder adds steps to a DAG while it is being built, before Submit. *DAG
// implements it, and so does every scope returned by Scope.
//
// Write a reusable sub-graph (a "fragment") as a plain function that takes a
// Builder, adds its steps with fragment-local IDs, and returns the step or
// steps callers depend on:
//
//	func Provision(b workflow.Builder, host workflow.Ref) *workflow.Step {
//		alloc := b.Step("alloc", Allocate, host)
//		return b.Step("boot", Boot, alloc.Ref())
//	}
//
//	d := workflow.New()
//	pick := d.Step("pick-host", PickHost, region)
//	a := Provision(d.Scope("node-a"), pick.Ref()) // node-a/alloc, node-a/boot
//	b := Provision(d.Scope("node-b"), pick.Ref()) // node-b/alloc, node-b/boot
//	d.Step("report", Report, a.Ref(), b.Ref())
//
// A fragment is not a separate workflow: its steps belong to the one DAG and
// share its lifecycle (cancel, pause, status, labels). Scopes namespace step
// IDs only. Signal names and breakpoint labels stay DAG-wide; see Path for
// per-instance signal names.
//
// Builder is sealed: only this package implements it, so methods can be added
// without breaking callers.
type Builder interface {
	// Step adds a step; see DAG.Step. Inside a scope, id is local to it.
	Step(id string, fn any, args ...any) *Step
	// StepOpts adds a step with options; see DAG.StepOpts. Inside a scope,
	// id is local to it and the scope's options apply before opts.
	StepOpts(id string, fn any, opts []StepOption, args ...any) *Step
	// Scope returns a Builder whose steps get IDs prefixed with
	// Path()+"/"+name+"/" (just name+"/" on a *DAG), and opts applied to
	// every step added through it or its nested scopes.
	Scope(name string, opts ...StepOption) Builder
	// Path is the scope's full name ("node-a", "node-a/install"); "" on a
	// *DAG. Use it to derive per-instance names, e.g.
	// WaitForSignal(path.Join(b.Path(), "approved")).
	Path() string

	sealedBuilder()
}

var (
	_ Builder = (*DAG)(nil)
	_ Builder = (*scope)(nil)
)

// Scope returns a Builder that adds steps to d under the name+"/" ID prefix,
// with opts applied to each of them before the step's own options.
//
// Option order is: outer scope, inner scope, then the step's own. Options that
// set a single value (WithStepRetry, Optional, OnTarget, ColocateWith,
// FollowTargetOf) are therefore overridden by the step's own; options that add
// to a list (After, AfterAny, WaitForSignal, BreakBefore, BreakAfter, and the
// dependency of ColocateWith/FollowTargetOf) accumulate. A scope's
// WithStepRetry overrides the DAG's WithRetry for its steps.
//
// name must match [A-Za-z0-9_=-]+. An invalid name is reported by Submit
// (ErrInvalidScopeName) rather than here, so fragment code stays free of error
// handling. Nothing is persisted until Submit.
//
// A scope-wide Optional does not make a fragment safely optional: a failure
// inside it skips the fragment's output step, and a step outside that takes
// that output with Ref is then skipped too, which fails the DAG unless that
// step is itself Optional. Consume an optional fragment's output with
// RefOrDefault or AfterAny.
//
// To stop at every step of a scope, nested scopes included, declare a label on
// the scope and arm it: d.Scope("node-a", BreakBefore("node-a")) with
// WithActiveBreakpoints("node-a"). Step globs such as BeforeStep("node-a/*")
// match one level only: '*' does not cross '/'.
func (d *DAG) Scope(name string, opts ...StepOption) Builder {
	return newScope(d, "", nil, name, opts)
}

// Path returns "": a *DAG is the root scope.
func (d *DAG) Path() string { return "" }

func (d *DAG) sealedBuilder() {}

// scope is the Builder returned by Scope. It holds no steps of its own: every
// step goes into the DAG via addStep under the scope's full ID prefix.
type scope struct {
	dag  *DAG
	path string
	opts []StepOption // outer scopes' options first
}

func newScope(d *DAG, parentPath string, parentOpts []StepOption, name string, opts []StepOption) *scope {
	if !validScopeName(name) {
		d.recordBuildErr(fmt.Errorf("%w: %q (want [A-Za-z0-9_=-]+)", ErrInvalidScopeName, name))
	}
	path := name
	if parentPath != "" {
		path = parentPath + "/" + name
	}
	all := make([]StepOption, 0, len(parentOpts)+len(opts))
	all = append(all, parentOpts...)
	all = append(all, opts...)
	return &scope{dag: d, path: path, opts: all}
}

func (s *scope) Step(id string, fn any, args ...any) *Step {
	return s.StepOpts(id, fn, nil, args...)
}

func (s *scope) StepOpts(id string, fn any, opts []StepOption, args ...any) *Step {
	if id == "" {
		s.dag.recordBuildErr(fmt.Errorf("%w: empty step id in scope %q", ErrInvalidStepID, s.path))
	}
	all := make([]StepOption, 0, len(s.opts)+len(opts))
	all = append(all, s.opts...)
	all = append(all, opts...)
	return s.dag.addStep(s.path+"/"+id, fn, args, all)
}

func (s *scope) Scope(name string, opts ...StepOption) Builder {
	return newScope(s.dag, s.path, s.opts, name, opts)
}

func (s *scope) Path() string { return s.path }

func (s *scope) sealedBuilder() {}

// recordBuildErr keeps the first error found while building; Submit returns it
// before validating or persisting anything else.
func (d *DAG) recordBuildErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.buildErr == nil {
		d.buildErr = err
	}
}

// validScopeName reports whether name is a non-empty [A-Za-z0-9_=-]+. Scope
// names exclude '/' (the scope separator) and '.' (the KV key and subject
// token separator) so a scope can never forge or split another scope's IDs.
func validScopeName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '=', c == '-':
		default:
			return false
		}
	}
	return true
}

// validateStepID rejects step IDs the NATS store cannot hold, or holds under a
// key that ListDAGs misreads as a DAG meta record. Submit checks every ID
// before persisting anything, so a bad ID can no longer leave a half-written
// DAG behind.
//
// A step's key is <dag_id>.step.<step_id>, and NATS KV keys allow only
// [-/_=.a-zA-Z0-9] with no leading or trailing '.' and no "..". ListDAGs
// treats every key ending in ".meta" as a DAG's meta, so "meta" and
// "<anything>.meta" are refused too. A plain '.' stays allowed for
// compatibility, though it is discouraged: it splits the ID into extra key
// and subject tokens (`ebctl dag watch` misses such steps' events).
func validateStepID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrInvalidStepID)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '/', c == '_', c == '=', c == '.':
		default:
			return fmt.Errorf("%w: %q: character %q not allowed (want [-/_=.a-zA-Z0-9])", ErrInvalidStepID, id, c)
		}
	}
	switch {
	case id[0] == '.' || id[len(id)-1] == '.':
		return fmt.Errorf("%w: %q: leading or trailing '.'", ErrInvalidStepID, id)
	case strings.Contains(id, ".."):
		return fmt.Errorf("%w: %q: contains \"..\"", ErrInvalidStepID, id)
	case id == "meta" || strings.HasSuffix(id, ".meta"):
		return fmt.Errorf("%w: %q: \"meta\" and IDs ending in \".meta\" collide with DAG meta keys", ErrInvalidStepID, id)
	}
	return nil
}
