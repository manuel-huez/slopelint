package observe

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Routine has a complete list of direct calls in the current build.
// An unindexed caller is an open entry point, never an empty set of inputs.
type Routine struct {
	Body
	Files    *token.FileSet
	Calls    []CallSite
	TestOnly bool
	Limit    int
}

// Gap describes a specific difference between production and test paths.
type Gap struct {
	Pos     token.Pos
	Files   *token.FileSet
	Kind    string
	Message string
}

type outcome uint8

const (
	takesTrue outcome = 1 << iota
	takesFalse
	either = takesTrue | takesFalse
)

type paths struct {
	*Routine
	next    []transfer
	inputs  []arguments
	open    bool
	blocks  []bool
	choices map[*ssa.If]outcome
}

type routine struct {
	Routine
	tests, production paths
}

type transfer struct {
	target *paths
	site   *CallSite
}

type suite map[*ssa.Function]*routine

// TestBranches compares two over-approximations of the same program.
// Test support functions propagate their inputs but never receive findings.
func TestBranches(decls []Routine) []Gap {
	s := make(suite, len(decls))

	ordered := make([]*routine, 0, len(decls))
	for _, d := range decls {
		f := d.Function
		if !d.direct() {
			continue
		}

		r := &routine{Routine: d}
		r.tests.Routine = &r.Routine
		r.production.Routine = &r.Routine
		s[f] = r
		ordered = append(ordered, r)
	}

	s.run(ordered)

	var out []Gap

	for _, r := range ordered {
		if !r.TestOnly && len(r.tests.blocks) > 0 {
			out = append(out, r.gaps()...)
		}
	}

	return out
}

func (d Routine) direct() bool {
	f := d.Function
	if f == nil || len(f.Blocks) == 0 || d.TargetDependent || len(d.Calls) == 0 ||
		f.TypeParams().Len() != 0 || f.Signature.RecvTypeParams().Len() != 0 {
		return false
	}

	obj, ok := f.Object().(*types.Func)
	if !ok {
		return false
	}

	for _, site := range d.Calls {
		fn := staticFunc(site.Call)
		if fn == nil || fn.Origin().FullName() != obj.FullName() ||
			len(site.Call.Call.Args) != len(f.Params) {
			return false
		}
	}

	return true
}

// Use one queue across packages. Preserve correlations between arguments.
// On overflow, the unconstrained input subsumes every pending or later row.
type worklist struct {
	pending []work
}
type work struct {
	target *paths
	args   arguments
}

func (s suite) run(ordered []*routine) {
	var q worklist

	for _, r := range ordered {
		q.connect(r, s)
	}

	for len(q.pending) > 0 {
		w := q.pending[0]

		q.pending = q.pending[1:]

		if w.args != nil && w.target.open {
			continue
		}

		q.visit(w)
	}
}

// Closed callers contribute only from blocks that their own inputs can
// reach. Open callers still supply literal arguments at each call.
func (q *worklist) connect(r *routine, s suite) {
	for i := range r.Calls {
		site := &r.Calls[i]

		var test, prod *paths
		if caller := s[site.Call.Parent()]; caller != nil {
			test, prod = &caller.tests, &caller.production
		}

		if site.TestPath {
			q.link(test, transfer{&r.tests, site})
		}

		if site.Production {
			q.link(prod, transfer{&r.production, site})
		}
	}
}

func (q *worklist) link(source *paths, edge transfer) {
	if source == nil {
		q.forward(edge, make(bindings))
		return
	}

	source.next = append(source.next, edge)
}

func (q *worklist) include(p *paths, args arguments) {
	if p.open || slices.ContainsFunc(p.inputs, args.same) {
		return
	}

	if len(p.inputs) >= p.Limit || !slices.ContainsFunc(args, fact.known) {
		p.open = true
		p.inputs = nil
		args = nil
	} else {
		p.inputs = append(p.inputs, args)
	}

	q.pending = append(q.pending, work{p, args})
}

func (q *worklist) forward(edge transfer, values bindings) {
	dest := edge.target
	if dest.open {
		return
	}

	site := edge.site

	args := make(arguments, len(dest.Function.Params))
	for i, v := range site.Call.Call.Args {
		args[i] = values.get(v)
	}

	if len(site.Rows) == 0 {
		q.include(dest, args)
		return
	}

	for _, row := range site.Rows {
		joined := slices.Clone(args)

		offset := len(args) - len(row)
		for i, x := range row {
			if x.Value != nil || x.NonNil || x.IsNil() {
				joined[offset+i] = fact{Input: x}
			}
		}

		q.include(dest, joined)
	}
}

func (q *worklist) visit(w work) {
	p := w.target

	values := make(bindings, len(w.args))
	for i, arg := range w.args {
		values[p.Function.Params[i]] = arg
	}

	seen := walkBlocks(p.Function, func(last ssa.Instruction) (bool, bool) {
		branch, ok := last.(*ssa.If)
		if !ok {
			return false, false
		}

		v, known := values.get(branch.Cond).boolean()
		p.record(branch, v, known)

		return v, known
	})
	if p.blocks == nil {
		p.blocks = seen
	} else {
		for i, reached := range seen {
			p.blocks[i] = p.blocks[i] || reached
		}
	}

	for _, edge := range p.next {
		if seen[edge.site.Call.Block().Index] {
			q.forward(edge, values)
		}
	}
}

func (p *paths) record(cond *ssa.If, value, known bool) {
	if p.choices == nil {
		p.choices = make(map[*ssa.If]outcome)
	}

	switch {
	case !known:
		p.choices[cond] = either
	case value:
		p.choices[cond] |= takesTrue
	default:
		p.choices[cond] |= takesFalse
	}
}
