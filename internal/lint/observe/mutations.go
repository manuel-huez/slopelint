package observe

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Replay starts at a failure predicate, requests only the values it
// reads, and records the decisions visited while resolving those values.
// A second query redirects one of those decisions everywhere it occurs.
// Never infer equivalence from a missing witness.
type redirect struct {
	branch *ssa.If
	take   bool
}

type replay struct {
	stops       testStops
	forced      redirect
	visit       func(redirect)
	remaining   int
	unreachable bool
}

func (r *replay) spend(n int) bool {
	r.remaining -= n
	return r.remaining >= 0
}

func (r *replay) decision(branch *ssa.If, take, known bool) (bool, bool) {
	if r.forced.branch == branch {
		return r.forced.take, true
	}

	if r.visit != nil {
		r.visit(redirect{branch, !take})

		if !known {
			r.visit(redirect{branch, take})
		}
	}

	return take, known
}

type predicate struct {
	branch  *ssa.If
	failure token.Pos
	rejects bool
	files   *token.FileSet
	row     int
	values  map[ssa.Value]fact
}

// Move backwards from a helper's parameter to each actual argument.
// Each frame uses the caller's own file set and binds one invocation.
type invocation struct {
	fn     *ssa.Function
	site   *CallSite
	row    []Input
	number int
}

type assertionQuery struct {
	stops   testStops
	frames  map[*ssa.Function]bindings
	index   suite
	resolve callResolver
	edits   changes
	roots   map[*ssa.Function]bool
	limit   int
	target  func(types.Object) bool
}

func (s Scenarios) checkAssertions(
	edits changes,
	inactive map[ast.Node]bool,
	target func(types.Object) bool,
) {
	q := assertionQuery{
		stops:   testExits(s.decls),
		index:   s.suite,
		resolve: s.resolver(s.lookup),
		edits:   edits,
		roots:   make(map[*ssa.Function]bool),
		target:  target,
	}
	for _, d := range s.decls {
		if d.TestEntry {
			q.roots[d.Function] = true
		}
	}

	for _, d := range s.decls {
		q.limit = d.Limit
		q.inspect(d.Function, d, s.report, inactive)
	}

	s.report.collectChanges(edits)
}

func (q assertionQuery) inspect(
	fn *ssa.Function,
	d Routine,
	report *Report,
	inactive map[ast.Node]bool,
) {
	if fn == nil || inactive[fn.Syntax()] {
		return
	}

	for _, b := range fn.Blocks {
		branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		pos, reject := failureEdge(branch)
		if !pos.IsValid() {
			continue
		}

		check := predicate{branch: branch, failure: pos, rejects: reject, files: d.Files}
		q.checkInputs(check, report, d.checkRows(check, q.target))
	}

	for _, child := range fn.AnonFuncs {
		q.inspect(child, d, report, inactive)
	}
}

func (q assertionQuery) checkInputs(check predicate, report *Report, rows []map[ssa.Value]fact) {
	visited, known := false, false
	budget := instructionBudget

	visit := func(root *ssa.Function, via []invocation) bool {
		visited = true

		if q.compare(check, root, via, &budget) {
			known = true
		}

		// Each caller is evaluated in isolation. No symbolic states
		// accumulate across tests that share a single assertion helper.
		return budget > 0
	}
	if len(rows) == 0 {
		q.callers(check.branch.Parent(), nil, &budget, visit)
	}

	for i, values := range rows {
		check.row, check.values = i+1, values
		if !q.callers(check.branch.Parent(), nil, &budget, visit) {
			break
		}
	}

	if visited {
		report.Assertions++
	}

	if known {
		report.Evaluated++
	}
}

func (q assertionQuery) callers(
	fn *ssa.Function,
	via []invocation,
	budget *int,
	visit func(*ssa.Function, []invocation) bool,
) bool {
	root := fn
	for root.Parent() != nil {
		root = root.Parent()
	}

	if q.roots[root] {
		return visit(root, via)
	}

	r := q.index[fn]
	if r == nil || len(via) >= q.limit ||
		slices.ContainsFunc(via, func(v invocation) bool { return v.fn == fn }) {
		return true
	}

	for i := range r.Calls {
		site := &r.Calls[i]

		*budget--
		if *budget <= 0 {
			return false
		}

		if !site.TestPath || site.TargetDependent || !site.observed {
			continue
		}

		frame := invocation{fn: fn, site: site}
		if !q.rows(frame, via, budget, visit) {
			return false
		}
	}

	return true
}

func (q assertionQuery) rows(
	frame invocation,
	via []invocation,
	budget *int,
	visit func(*ssa.Function, []invocation) bool,
) bool {
	caller := frame.site.Call.Parent()
	if len(frame.site.Rows) == 0 {
		return q.callers(caller, append(via, frame), budget, visit)
	}

	for i, row := range frame.site.Rows {
		frame.row = row

		frame.number = i + 1
		if !q.callers(caller, append(via, frame), budget, visit) {
			return false
		}
	}

	return true
}

func (q assertionQuery) compare(
	check predicate,
	root *ssa.Function,
	via []invocation,
	budget *int,
) bool {
	var candidates []redirect

	// Each redirect gets fresh answers. Only the empty working
	// storage for nested calls is reusable across these evaluations.
	q.frames = make(map[*ssa.Function]bindings)
	r := &replay{remaining: *budget, visit: func(change redirect) {
		if q.edits[change.branch] != nil && len(candidates) < q.limit &&
			!slices.Contains(candidates, change) {
			candidates = append(candidates, change)
		}
	}}
	v, ok := q.evaluate(check, via, r)
	*budget = r.remaining

	if r.unreachable || ok && v == check.rejects {
		return ok
	}

	q.recheck(candidates, check, root, via, budget, ok)

	return ok
}

// Only an exact passing baseline establishes a change from the original.
// When it is unknown the weaker result is a necessary condition: on
// reaching this check a passing program cannot always take this edge.
func (q assertionQuery) recheck(
	candidates []redirect,
	check predicate,
	root *ssa.Function,
	via []invocation,
	budget *int,
	passes bool,
) {
	for _, change := range candidates {
		if *budget <= 0 {
			break
		}

		edit := q.edits[change.branch].selectEdge(change.take)
		if !edit.attempt() {
			continue
		}

		v, ok := q.forcedValue(check, via, change, budget)
		if !ok || v != check.rejects {
			continue
		}

		baseline := originalPass
		if !passes {
			baseline = q.otherOutcome(check, via, change, budget)
		}

		if baseline != "" {
			edit.reject(root, check, via, baseline)
		}
	}
}

func (c *Change) attempt() bool {
	if c.Proof == "" {
		c.Proof = unknownProof
	}

	return c.Proof != unassertedProof && c.Proof != equivalentProof
}

const (
	originalPass = "passes"
	oppositePass = "unknown, opposite outcome passes"
	unprovedPass = "unknown"
)

func (q assertionQuery) otherOutcome(
	check predicate,
	via []invocation,
	change redirect,
	budget *int,
) string {
	change.take = !change.take

	v, ok := q.forcedValue(check, via, change, budget)
	if *budget <= 0 || ok && v == check.rejects {
		return ""
	}

	if ok {
		return oppositePass
	}

	return unprovedPass
}

func (c *choices) selectEdge(take bool) *Change {
	if take {
		return &c[0]
	}

	return &c[1]
}

func (q assertionQuery) forcedValue(
	check predicate,
	via []invocation,
	change redirect,
	budget *int,
) (bool, bool) {
	altered := &replay{forced: change, remaining: *budget}
	v, ok := q.evaluate(check, via, altered)
	*budget = altered.remaining

	return v, ok
}

func (q assertionQuery) evaluate(check predicate, via []invocation, r *replay) (bool, bool) {
	r.stops = q.stops
	returns := newReturnFacts(q.resolve, q.limit)
	returns.replay = r

	returns.frames = q.frames

	return check.evaluate(via, newBindings(returns))
}

// Read the compared values first. Reachability can read and memoize
// the same operands, but must not add unrelated edits to the search.
func (c predicate) evaluate(via []invocation, p bindings) (bool, bool) {
	r := p.returns.replay

	if n := len(via); n > 0 {
		frame := via[n-1]

		args := frame.site.arguments(p)
		if frame.row != nil {
			args.overlay(frame.row)
		}

		v, known := c.evaluate(via[:n-1], args.bind(frame.fn, newBindings(p.returns)))
		if !r.unreachable && (known || r.forced.branch == nil) {
			known = r.reachable(p, frame.site.Call, nil) && known
		}

		return v, known
	}

	return c.outcome(p)
}

func (c predicate) outcome(p bindings) (bool, bool) {
	r := p.returns.replay
	if c.values != nil {
		p.oneUse = true
		maps.Copy(p.values, c.values)
	}

	value, known := p.get(c.branch.Cond).boolean()

	r.visit = nil
	if r.remaining < 0 || !known && r.forced.branch != nil {
		return false, false
	}

	// In "if a || b { t.Fatal() }", a=false alone does not establish
	// passage. Rule out another edge to the same failure.
	b := c.branch.Block()

	var avoid *ssa.BasicBlock
	if known && value != c.rejects {
		avoid = b.Succs[0]
		if !c.rejects {
			avoid = b.Succs[1]
		}

		if len(avoid.Preds) == 1 {
			avoid = nil
		}
	}

	return value, r.reachable(p, c.branch, avoid) && known
}

// Follow test control in both versions, including the point where a
// callback is passed to the test runner. An unknown guard keeps both arms.
func (r *replay) reachable(p bindings, at ssa.Instruction, avoid *ssa.BasicBlock) bool {
	known := r.reachesBlock(p, at, avoid)
	for !r.unreachable {
		at = parentUse(at.Parent())
		if at == nil {
			break
		}

		if !r.reachesBlock(newBindings(p.returns), at, nil) {
			return false
		}
	}

	return known
}

// Check the registration call when a closure flows straight to it.
// At a phi the join is reachable even if the closure was never made.
func parentUse(fn *ssa.Function) ssa.Instruction {
	refs := fn.Referrers()
	if fn.Parent() == nil || refs == nil || len(*refs) != 1 {
		return nil
	}

	at := (*refs)[0]
	if c, ok := at.(*ssa.MakeClosure); ok {
		if uses := c.Referrers(); uses != nil && len(*uses) == 1 {
			if call, ok := (*uses)[0].(ssa.CallInstruction); ok {
				at = call
			}
		}
	}

	if at.Parent() != fn.Parent() {
		return nil
	}

	return at
}

func (r *replay) reachesBlock(p bindings, at ssa.Instruction, avoid *ssa.BasicBlock) bool {
	if r.stops.before(at) {
		r.unreachable = true
		return false
	}

	block := at.Block()
	if block.Index == 0 && avoid == nil {
		return true
	}

	stop := block
	if avoid != nil {
		stop = avoid
	}

	seen := walkBlocks(block.Parent(), stop, func(last ssa.Instruction) outcome {
		if !r.spend(1) || r.stops.before(last) {
			return 0
		}

		if branch, ok := last.(*ssa.If); ok {
			return branchOutcome(p.decide(branch))
		}

		return either
	})

	// An alternative path to the failure can leave passage unknown
	// while the check itself is still reachable.
	r.unreachable = !seen[block.Index] || r.remaining < 0

	return !r.unreachable && (avoid == nil || !seen[avoid.Index])
}

func (edit *Change) reject(
	root *ssa.Function,
	check predicate,
	via []invocation,
	baseline string,
) {
	w := Rejection{
		Row:      check.row,
		Test:     root.String(),
		Check:    check.files.PositionFor(check.failure, false).String(),
		Baseline: baseline,
	}

	for _, frame := range slices.Backward(via) {
		site := frame.site
		w.Via = append(
			w.Via,
			TestCall{
				Call: site.Files.PositionFor(site.Call.Pos(), false).String(),
				Row:  frame.number,
			},
		)
	}

	if baseline == originalPass {
		edit.Proof = rejectedProof
	} else if edit.Proof == unknownProof {
		edit.Proof = requiredProof
	}

	edit.Checks = append(edit.Checks, w)
}
