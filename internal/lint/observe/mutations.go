package observe

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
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
	visit       func(*ssa.If, outcome)
	readonly    map[sliceCheck]bool
	demand      demand
	missing     causes
	remaining   int
	unreachable bool
}

func (r *replay) spend(n int) bool {
	r.remaining -= n
	return r.remaining >= 0
}

// Reuse the SSA storage index and map capacity across checks inside one
// function. start clears all values before each invocation. A live test
// caller and a nested return query must never use the same frame.
type assertionFrames struct {
	callers []bindings
	returns map[*ssa.Function]bindings
}

type predicate struct {
	frames       *assertionFrames
	given        map[*ssa.Call]*tupleGuard
	branch       *ssa.If
	failure      token.Pos
	rejects      bool
	files        *token.FileSet
	row          int
	table        tableRows
	rejectedRows []int // The call must return an error on these inputs.
}

// Move backwards from a helper's parameter to each actual argument.
// Each frame uses the caller's own file set and binds one invocation.
type invocation struct {
	given  map[*ssa.Call]*tupleGuard
	fn     *ssa.Function
	site   *CallSite
	row    []Input
	number int
	table  tableRows
}

type assertionQuery struct {
	findings  []Gap
	lookup    Lookup
	readonly  map[sliceCheck]bool
	report    *Report
	sites     map[string]bool
	obstacles map[causes]*Obstacle
	stops     testStops
	original  *returnFacts
	index     suite
	resolve   callResolver
	edits     changes
	relevant  map[*ssa.Function]bool
	roots     map[*ssa.Function]bool
	limit     int
	target    func(types.Object) bool
}

func (s Scenarios) checkAssertions(
	edits changes,
	inactive map[ast.Node]bool,
	target func(types.Object) bool,
) []Gap {
	q := assertionQuery{
		report: s.report, sites: make(map[string]bool), obstacles: make(map[causes]*Obstacle),
		stops:   testExits(s.decls),
		index:   s.suite,
		resolve: s.resolver(s.lookup),
		edits:   edits,
		roots:   make(map[*ssa.Function]bool),
		lookup:  s.lookup,
		target:  target,
	}
	if q.report == nil {
		if len(s.productionEdits) == 0 {
			q.edits = nil
		} else {
			q.relevant = s.editOwners(edits)
		}
	}

	for _, d := range s.decls {
		if d.TestEntry {
			q.roots[d.Function] = true
		}
	}

	for _, d := range s.decls {
		if !d.TestOnly && q.edits == nil {
			continue
		}

		q.limit = d.Limit
		q.inspect(d.Function, d, inactive)
	}

	if s.report != nil {
		s.report.FailureSites = len(q.sites)
		s.report.AssertionObstacles = rankObstacles(q.obstacles)
		slices.SortFunc(s.report.Requirements, compareRequirements)
		edits.summarize(s.report)
	}

	return q.findings
}

// Only production-safe edits need a rejecting test in an ordinary scan.
func (s Scenarios) editOwners(edits changes) map[*ssa.Function]bool {
	owners := make(map[*ssa.Function]bool)

	for branch, pair := range edits {
		for i := range pair {
			if _, ok := s.productionEdits[&pair[i]]; ok {
				owners[branch.Parent()] = true
			}
		}
	}

	return owners
}

// Use the same resolver as replay. It can follow a direct call through a
// wrapper whose callers are absent from the index. Keep cycles and deep
// paths in scope until we can rule out every call in the body.
func (q assertionQuery) reachesEdit(fn *ssa.Function, left int) bool {
	if seen, ok := q.relevant[fn]; ok {
		return seen
	}

	if left <= 0 {
		return true
	}

	q.relevant[fn] = true
	for _, child := range fn.AnonFuncs {
		if q.reachesEdit(child, left-1) {
			return true
		}
	}

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}

			if next := q.resolve(call); next != nil && q.reachesEdit(next, left-1) {
				return true
			}
		}
	}

	q.relevant[fn] = false

	return false
}

func (q *assertionQuery) inspect(
	fn *ssa.Function,
	d Routine,
	inactive map[ast.Node]bool,
) {
	if fn == nil || inactive[fn.Syntax()] {
		return
	}

	var frames assertionFrames

	for _, b := range fn.Blocks {
		branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		pos, reject := failureEdge(branch)
		if !pos.IsValid() {
			continue
		}

		check := predicate{
			frames:  &frames,
			branch:  branch,
			failure: pos,
			rejects: reject,
			files:   d.Files,
		}
		if q.testBody(d) {
			q.checkQuality(&check, d)
		}

		if q.edits == nil || q.skipReplay(check) {
			continue
		}

		check.given = q.stops.guards(b)
		if d.TestOnly && check.table.values == nil {
			check.table = q.tableRows(fn, d.Info, pos)
		}

		q.checkInputs(check)
	}

	for _, child := range fn.AnonFuncs {
		q.inspect(child, d, inactive)
	}
}

func (q assertionQuery) testBody(d Routine) bool {
	return d.TestOnly && (d.NamedTest() || !d.TestEntry && q.index[d.Function].hasTestInputs())
}

// Keep unresolved assertions and the full budget of a shared helper when
// any caller could reject an edit. A truncated caller walk also needs replay.
func (q assertionQuery) skipReplay(check predicate) bool {
	if q.relevant == nil {
		return false
	}

	left := maxOperands

	p := bindings{returns: &returnFacts{resolve: q.resolve}}
	if p.obstacles(check.branch.Cond, &left)&(dynamicCall|unavailableCall) != 0 || left == 0 {
		return false
	}

	unrelated := func(root *ssa.Function, via []invocation) bool {
		for _, frame := range via {
			if q.reachesEdit(frame.fn, q.limit) {
				return false
			}
		}

		return !q.reachesEdit(root, q.limit)
	}
	budget := instructionBudget

	return q.callers(check.branch.Parent(), nil, &budget, unrelated)
}

func (q assertionQuery) checkInputs(check predicate) {
	q.readonly = make(map[sliceCheck]bool)
	rows := check.table.values
	visited, known := false, false

	// Looking for a rejecting edit on one row must not displace
	// the original requirements of later rows.
	budget, search := instructionBudget, instructionBudget

	start := 0
	if q.report != nil {
		start = len(q.report.Requirements)
	}

	var missing causes

	visit := func(root *ssa.Function, via []invocation) bool {
		visited = true

		resolved, why := q.compare(check, root, via, &budget, &search)
		known = known || resolved
		missing |= why

		// Each caller is evaluated in isolation. No symbolic states
		// accumulate across tests that share a single assertion helper.
		return budget > 0
	}
	if len(rows) == 0 {
		q.callers(check.branch.Parent(), nil, &budget, visit)
	}

	for i := range rows {
		check.row = i + 1
		if !q.callers(check.branch.Parent(), nil, &budget, visit) {
			break
		}
	}

	if !visited || q.report == nil {
		return
	}

	q.report.Assertions++

	q.sites[check.files.PositionFor(check.failure, false).String()] = true
	if start < len(q.report.Requirements) {
		q.report.Constrained++
		if slices.ContainsFunc(
			q.report.Requirements[start:],
			func(req Requirement) bool { return len(req.Excludes) > 0 },
		) {
			q.report.Traced++
		}
	}

	if known {
		q.report.Evaluated++
	} else {
		observation{missing: missing}.count(q.obstacles, check.position())
	}
}

func (q assertionQuery) callers(
	fn *ssa.Function,
	via []invocation,
	budget *int,
	visit func(*ssa.Function, []invocation) bool,
) bool {
	root := Enclosing(fn)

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

		frame := invocation{given: q.stops.guards(site.Call.Block()), fn: fn, site: site}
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

	if t := q.tableRows(
		caller,
		frame.site.Info,
		frame.site.Call.Pos(),
	); len(
		t.values,
	) == len(
		frame.site.Rows,
	) {
		frame.table = t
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
	budget, search *int,
) (bool, causes) {
	// The original evaluation records which calls supplied its facts.
	// Keep the index local to this one input and assertion.
	q.original = newReturnFacts(q.resolve, q.limit)

	if check.frames.returns == nil {
		check.frames.returns = make(map[*ssa.Function]bindings)
	}

	q.original.frames = check.frames.returns
	q.original.callers = make(map[*ssa.Function][]*ssa.Function)

	for len(check.frames.callers) <= len(via) {
		check.frames.callers = append(check.frames.callers, newBindings(nil))
	}

	candidates := choicesByDepth{edges: make(map[*ssa.If]outcome)}

	r := &replay{remaining: *budget}
	if *search > 0 {
		r.visit = func(branch *ssa.If, edges outcome) {
			if q.edits[branch] != nil {
				candidates.add(branch, edges, len(q.original.active))
			}
		}
	}

	v, ok := q.evaluate(check, via, r)
	*budget = r.remaining

	if r.remaining < 0 {
		return false, limited
	}

	if r.unreachable {
		return false, unreachedCheck
	}

	if !ok && slices.Contains(check.rejectedRows, check.row) {
		v, ok = !check.rejects, true
	}

	baseline := check.baseline(v, ok)

	var excluded []redirect
	if r.demand.subject != nil {
		excluded = q.requirement(check, root, via, r.demand, baseline)
	}

	if baseline != originalFail && *search > 0 {
		q.recheck(candidates.order(excluded, q.limit), check, root, via, search, ok)
	}

	return ok, r.missing
}

// A nested call can consume the whole budget before its caller
// evaluates the guard that controls a result. Retain the first visit
// order at each depth. Two outcomes of one branch share one slot.
type choicesByDepth struct {
	levels [][]*ssa.If
	edges  map[*ssa.If]outcome
}

func (p *choicesByDepth) add(b *ssa.If, edges outcome, depth int) {
	if p.edges[b] == 0 {
		for len(p.levels) <= depth {
			p.levels = append(p.levels, nil)
		}

		p.levels[depth] = append(p.levels[depth], b)
	}

	p.edges[b] |= edges
}

func (p choicesByDepth) order(priority []redirect, limit int) []redirect {
	var changes []redirect

	take := func(b *ssa.If) {
		edges := p.edges[b]
		if edges == 0 || limit <= 0 {
			return
		}

		limit--

		delete(p.edges, b)

		if edges&takesTrue != 0 {
			changes = append(changes, redirect{b, true})
		}

		if edges&takesFalse != 0 {
			changes = append(changes, redirect{b, false})
		}
	}
	for _, e := range priority {
		p.edges[e.branch] |= chosenEdge(e.take)
	}

	for _, e := range priority {
		take(e.branch)
	}

	for _, level := range p.levels {
		for _, branch := range level {
			if limit == 0 {
				return changes
			}

			take(branch)
		}
	}

	return changes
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
	originalFail = "fails"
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
	r.readonly = q.readonly

	returns := q.original
	if branch := r.forced.branch; branch != nil {
		returns = q.original.redirected(branch.Parent())
	}

	returns.replay = r

	return check.evaluate(via, check.frames.callers[len(via)].start(returns))
}

// An edit can affect the edited function and any of its callers. Only
// reuse other summaries on equal arguments. Each replay creates a new
// cache, so a change can never supply an answer to a later change.
func (base *returnFacts) redirected(owner *ssa.Function) *returnFacts {
	affected := map[*ssa.Function]bool{owner: true}

	work := []*ssa.Function{owner}
	for len(work) > 0 {
		fn := work[0]
		work = work[1:]

		for _, caller := range base.callers[fn] {
			if !affected[caller] {
				affected[caller] = true
				work = append(work, caller)
			}
		}
	}

	cache := newReturnFacts(base.resolve, base.limit)

	cache.frames = base.frames
	cache.original = base.known
	cache.affected = affected

	return cache
}

// Read the compared values first. Reachability can read and memoize
// the same operands, but must not add unrelated edits to the search.
func (c predicate) evaluate(via []invocation, p bindings) (bool, bool) {
	r := p.returns.replay

	if n := len(via); n > 0 {
		frame := via[n-1]

		frame.table.bind(&p, frame.number)
		p.given = frame.given

		args := frame.site.arguments(p)
		if frame.row != nil {
			args.overlay(frame.row)
		}

		callee := c.frames.callers[n-1].start(p.returns).bind(frame.fn, args)
		callee.argument = func(param *ssa.Parameter, path resultCheckPath) fact {
			return p.project(frame.argument(param), path)
		}

		v, known := c.evaluate(via[:n-1], callee)
		if !r.unreachable && (known || r.forced.branch == nil) {
			known = frame.table.reaches(p, frame.number) && r.reachable(p, frame.site.Call, nil) &&
				known
		}

		return v, known
	}

	return c.outcome(p)
}

func (c predicate) outcome(p bindings) (bool, bool) {
	r := p.returns.replay
	c.table.bind(&p, c.row)
	p.given = c.given

	value, known := p.get(c.branch.Cond).boolean()
	if !known || r.forced.branch == nil {
		r.demand = (redirect{c.branch, !c.rejects}).expected(p.values)
	}

	if !known {
		value, known = evaluateDemand(p, r.demand)
		value = value != c.rejects
	}

	r.visit = nil
	if r.forced.branch == nil && !known {
		remaining := maxOperands
		r.missing = p.obstacles(c.branch.Cond, &remaining)
	}

	if r.remaining < 0 || !known && r.forced.branch != nil {
		return false, false
	}

	if !c.table.reaches(p, c.row) || !r.reachable(p, c.branch, c.otherFailure(value, known)) {
		if known {
			r.missing = sharedFailure
		}

		return false, false
	}

	return value, known
}

// In "if a || b { t.Fatal() }", a=false alone does not establish
// passage. Rule out another edge to the same failure.
func (c predicate) otherFailure(value, known bool) *ssa.BasicBlock {
	if !known || value == c.rejects {
		return nil
	}

	failure := c.branch.Block().Succs[0]
	if !c.rejects {
		failure = c.branch.Block().Succs[1]
	}

	if len(failure.Preds) == 1 {
		return nil
	}

	return failure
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

	seen := walkBlocks(block.Parent(), stop, r.testPath(p))

	// An alternative path to the failure can leave passage unknown
	// while the check itself is still reachable.
	r.unreachable = !seen[block.Index] || r.remaining < 0

	return !r.unreachable && (avoid == nil || !seen[avoid.Index])
}

func (r *replay) testPath(p bindings) func(ssa.Instruction) outcome {
	return func(last ssa.Instruction) outcome {
		if !r.spend(1) || r.stops.before(last) {
			return 0
		}

		if branch, ok := last.(*ssa.If); ok {
			if take, known := p.decide(branch); known {
				return chosenEdge(take)
			}

			return branchOutcome(evaluateDemand(p, (redirect{branch, true}).expected(p.values)))
		}

		return either
	}
}

func (t tableRows) bind(p *bindings, row int) {
	if len(t.values) > 0 {
		p.oneUse = true
		maps.Copy(p.values, t.values[row-1])
	}
}

// Check previous iterations with their own columns and the same edit.
// A fatal check can end the test before the next row. A subtest exit
// ends the callback only, so it has no enclosing loop in this function.
func (t tableRows) reaches(p bindings, row int) bool {
	if t.header == nil || row <= 1 {
		return true
	}

	r := p.returns.replay
	for earlier := 1; earlier < row; earlier++ {
		values := newBindings(p.returns)
		t.bind(&values, earlier)

		seen := walkFrom([]*ssa.BasicBlock{t.header.Succs[0]}, t.header, r.testPath(values))
		if !seen[t.header.Index] || r.remaining < 0 {
			r.unreachable = true
			return false
		}
	}

	return true
}

func (check predicate) invocation(root *ssa.Function, via []invocation) TestCheck {
	w := TestCheck{
		Row:   check.row,
		Test:  root.String(),
		Check: check.files.PositionFor(check.failure, false).String(),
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

	return w
}

func (edit *Change) reject(
	root *ssa.Function,
	check predicate,
	via []invocation,
	baseline string,
) {
	if baseline == originalPass {
		edit.Proof = rejectedProof
	} else if edit.Proof == unknownProof {
		edit.Proof = requiredProof
	}

	edit.Checks = append(
		edit.Checks,
		Rejection{TestCheck: check.invocation(root, via), Baseline: baseline},
	)
}

// A production-only proof leaves tests open. Warn only when a passing
// check rejects the same edit, if reached.
func (change *Change) testWarning(gap Gap) (Gap, bool) {
	if change.Proof != rejectedProof {
		return Gap{}, false
	}

	var first *Rejection

	for i := range change.Checks {
		check := &change.Checks[i]
		if check.Baseline == originalPass && (first == nil || compareChecks(*check, *first) < 0) {
			first = check
		}
	}

	if first == nil {
		return Gap{}, false
	}

	gap.Message += fmt.Sprintf(". The passing check in %s at %s would fail if reached",
		first.Test, filepath.Base(first.Check))

	return gap, true
}
