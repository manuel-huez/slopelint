package observe

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// An edit redirects one edge after its condition has been evaluated.
const (
	redundantBranch    = "redundant_branch"
	redundantCondition = "redundant_condition"
	branchArms         = 2
)

// The paths must return or meet at the same program point. At a join
// the only values that can differ are the incoming Phi operands.
type alternative struct {
	guard   sourceGuard
	branch  *ssa.If
	direct  *ssa.Return
	values  []branchValue
	returns [branchArms]token.Pos
}

type branchValue struct {
	sides  [branchArms]ssa.Value
	result int
	join   *ssa.Phi
}

func compareArms(branch *ssa.If) alternative {
	a := alternative{branch: branch}
	b := branch.Block()
	left, right := b.Succs[0], b.Succs[1]

	x, y := pureExit(left), pureExit(right)
	if x != nil && y != nil {
		a.returns = [branchArms]token.Pos{x.Pos(), y.Pos()}
		for i, v := range x.Results {
			a.values = append(
				a.values,
				branchValue{sides: [branchArms]ssa.Value{v, y.Results[i]}, result: i},
			)
		}

		return a
	}

	if x != nil || y != nil {
		a.direct = x
		if x == nil {
			a.direct = y
		}

		return a
	}

	join, first := mergePoint(b, left, right)
	if join == nil {
		return a
	}

	for _, ins := range join.Instrs {
		phi, ok := ins.(*ssa.Phi)
		if !ok {
			break
		}

		l, r := phi.Edges[first], phi.Edges[1-first]
		if l != r {
			a.values = append(a.values, branchValue{sides: [branchArms]ssa.Value{l, r}, join: phi})
		}
	}

	return a
}

func pureExit(b *ssa.BasicBlock) *ssa.Return {
	// A shared return can be reached from several guards. Redirect
	// only the current edge, and never reuse a predecessor-specific Phi.
	if len(b.Succs) != 0 || len(b.Instrs) > 1 && !pureArm(b) {
		return nil
	}

	ret, _ := b.Instrs[len(b.Instrs)-1].(*ssa.Return)

	return ret
}

func pureArm(b *ssa.BasicBlock) bool {
	if len(b.Preds) != 1 {
		return false
	}

	for _, ins := range b.Instrs[:len(b.Instrs)-1] {
		if totalOperation(ins) == nil {
			return false
		}
	}

	return true
}

func mergePoint(origin, left, right *ssa.BasicBlock) (*ssa.BasicBlock, int) {
	var join, first *ssa.BasicBlock

	switch {
	case jumpsTo(left, right):
		join, first = right, left
	case jumpsTo(right, left):
		join, first = left, origin
	case len(left.Succs) == 1 && jumpsTo(left, left.Succs[0]) && jumpsTo(right, left.Succs[0]):
		join, first = left.Succs[0], left
	default:
		return nil, 0
	}

	if join == origin || len(join.Preds) != branchArms {
		return nil, 0
	}

	return join, slices.Index(join.Preds, first)
}

func jumpsTo(b, target *ssa.BasicBlock) bool {
	return len(b.Succs) == 1 && b.Succs[0] == target && pureArm(b)
}

// A single SSA value is already evaluated. Distinct constant nodes may
// also denote the same literal, including the zero value of a struct.
func sameValue(x, y ssa.Value) bool {
	if x == y {
		return true
	}

	a, ok := x.(*ssa.Const)

	b, bok := y.(*ssa.Const)
	if !ok || !bok || !types.Identical(a.Type(), b.Type()) {
		return false
	}

	if a.Value == nil || b.Value == nil {
		return a.Value == b.Value
	}

	return a.Value.Kind() == b.Value.Kind() && constant.Compare(a.Value, token.EQL, b.Value)
}

func (a alternative) observable(reported []int) bool {
	if a.direct != nil {
		return a.direct.Pos().IsValid()
	}

	return slices.ContainsFunc(a.values, func(v branchValue) bool {
		return v.join != nil || !slices.Contains(reported, v.result)
	})
}

func (d Routine) alternatives() []alternative {
	var (
		out    []alternative
		guards guardIndex
		uses   booleanUses
	)

	for _, block := range d.Function.Blocks {
		branch, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		a := compareArms(branch)

		if guards == nil {
			guards = guardPositions(d.Function)
		}

		a.guard = guards.locate(a, d.Info, &uses)
		if !a.guard.pos.IsValid() {
			continue
		}

		out = append(out, a)
	}

	return out
}

func (s Scenarios) comparisons(d Routine, edits changes) []Gap {
	var out []Gap

	candidates := d.alternatives()

	results := s.compareFunction(d, candidates)
	for _, a := range candidates {
		pair := edits.add(d, a, s.report != nil)

		var gap Gap
		if a.observable(d.Reported) {
			gap = s.simplification(d, a, pair)
		}

		gap = s.applyComparison(d, a, gap, pair, results)
		if gap.Pos.IsValid() {
			if gap.Kind != redundantBranch && a.guard.cond != nil {
				gap.Guard = d.Files.PositionFor(a.guard.cond.Pos(), false)
			}

			out = append(out, gap)
		}
	}

	d.Reported = nil
	for _, nested := range d.Function.AnonFuncs {
		d.Function = nested
		out = append(out, s.comparisons(d, edits)...)
	}

	return out
}

func (s Scenarios) applyComparison(
	d Routine, a alternative, gap Gap, pair *choices, results map[model.Edit]model.Result,
) Gap {
	for keep := 1; keep >= 0; keep-- {
		r, ok := results[model.Edit{Branch: a.branch, Keep: keep == 0}]
		if !ok {
			continue
		}

		edit := &pair[keep]
		s.report.comparison(edit, r)

		if edit.EquivalentFor == productionScope {
			// The opposite edit may preserve tests while changing production.
			// Check this edit independently for a rejecting test.
			s.productionEdits[edit] = a.guard.testCandidate(d, keep)
		}

		if gap.Kind == redundantBranch || !r.Tests {
			continue
		}

		if r.Production {
			if !r.All && !a.guard.operand && s.fixedDecision(a.branch) {
				continue
			}

			gap = a.guard.provedChange(d, keep, r)
		} else if !gap.Pos.IsValid() && s.testedBoth(a.branch) {
			gap = a.guard.unasserted(d, keep)
			pair.record(keep, unassertedProof)
		}
	}

	return gap
}

func (s Scenarios) fixedDecision(b *ssa.If) bool {
	r := s.suite[b.Parent()]
	return r != nil && r.production.choices[b]|r.tests.choices[b] != either
}

func (s Scenarios) testedBoth(b *ssa.If) bool {
	r := s.suite[b.Parent()]
	return r != nil && r.tests.choices[b] == either && r.production.choices[b] != 0
}

// A decisive operand can make an entire guard redundant. Record that one
// edit at the statement, leaving the other independently proven choices in
// the detailed report. Never combine assumptions from different edits.
func (g sourceGuard) redirect(keep int) (sourceGuard, bool) {
	if g.operand {
		part, _ := unnegated(g.cond)

		value, ok := forced(
			g.stmt.Cond,
			func(expr ast.Expr) (bool, bool) { return keep == 0, expr == part },
		)
		if ok {
			return sourceGuard{cond: g.stmt.Cond, pos: g.stmt.If}, value
		}
	}

	return g, g.outcome(keep)
}

func (g sourceGuard) provedChange(d Routine, keep int, r model.Result) Gap {
	guard, outcome := g.redirect(keep)
	if _, ok := d.Arms[guard.cond]; ok {
		return Gap{}
	}

	if r.Fixed && !guard.operand && d.Arms != nil {
		d.Arms.fix(guard.cond, outcome, d.Function.Name())
		return Gap{}
	}

	scope := "all analyzed production and test inputs"
	if r.All {
		scope = allInputs
	}

	d.Arms.Record(guard.cond, guard.pos, redundantBranch, outcome)

	// The package analysis may establish a stronger result for the
	// whole condition. Match the exact expression, even after an init.
	var whole token.Position
	if guard.operand {
		whole = d.Files.PositionFor(guard.stmt.Cond.Pos(), false)
	}

	return Gap{
		Files: d.Files,
		Pos:   guard.pos,
		Guard: whole,
		keep:  outcome,
		Kind:  redundantBranch,
		Message: fmt.Sprintf(
			"in %q, using %t for this %s preserves the results and effects for %s. Keep any work done evaluating it",
			d.Function.Name(),
			outcome,
			guard.label(),
			scope,
		),
	}
}

func (g sourceGuard) label() string {
	if g.operand {
		return "operand"
	}

	return "if condition"
}

func (g sourceGuard) testCandidate(d Routine, keep int) Gap {
	return Gap{
		Pos: g.pos, Files: d.Files, Kind: "test_only_guard",
		Guard: d.Files.PositionFor(g.cond.Pos(), false),
		Message: fmt.Sprintf("in %q, using %t for this %s preserves production results and effects",
			d.Function.Name(), g.outcome(keep), g.label()),
	}
}

func (g sourceGuard) unasserted(d Routine, keep int) Gap {
	return Gap{
		Files: d.Files,
		Pos:   g.pos,
		Kind:  "unasserted_branch",
		Message: fmt.Sprintf(
			"in %q, using %t for this %s preserves all results and effects on the analyzed test inputs. Add a test that distinguishes it or simplify the branch if unsupported",
			d.Function.Name(),
			g.outcome(keep),
			g.label(),
		),
	}
}

func (s suite) simplification(d Routine, a alternative, edits *choices) Gap {
	if a.guard.operand {
		return Gap{}
	}

	if tuple := s.forwardedTuple(d, a); tuple.Pos.IsValid() {
		return tuple
	}

	gap := s.redirect(d, a, edits)
	if gap.Kind == redundantBranch {
		d.Arms.Record(a.guard.cond, gap.Pos, gap.Kind, gap.keep)
	}

	return gap
}

func (s suite) redirect(d Routine, a alternative, edits *choices) Gap {
	var (
		equal Gap
		cost  int
	)

	for keep := range branchArms {
		// Compare all inputs locally, stopping at this function's exits.
		local := impact{useTrace: suite(nil).trace()}
		if local.preserves(a, keep) {
			edits.equivalent(keep, allInputs)

			// When both directions work, prefer doing less. In particular
			// keep the empty path of an unnecessary conditional update.
			size := a.armCost(keep)
			if !equal.Pos.IsValid() || size < cost {
				equal = d.equalResults(a, keep)
				cost = size
			}
		}
	}

	if equal.Pos.IsValid() {
		return equal
	}

	if r := s[d.Function]; r != nil && r.tests.choices[a.branch] != 0 &&
		r.production.choices[a.branch] != 0 {
		return r.bestChange(s, a, edits)
	}

	return Gap{}
}

func (a alternative) armCost(keep int) int {
	b := a.branch.Block().Succs[keep]
	if a.direct == nil && a.values[0].join != nil && b == a.values[0].join.Block() {
		return 0
	}

	return len(b.Instrs)
}

// Only a single decision can justify removing an entire arm. For the
// assertion report we can also change the result of one operand when
// reached, preserving the short-circuit order of the rest.
type sourceGuard struct {
	stmt       *ast.IfStmt
	cond       ast.Expr
	pos        token.Pos
	negated    bool
	switchCase bool
	operand    bool
}

// SSA swaps successors when it strips a negation from the source check.
func (g sourceGuard) outcome(keep int) bool {
	return (keep == 0) != g.negated
}

type guardIndex map[token.Pos]sourceGuard

func (guards guardIndex) locate(a alternative, info *types.Info, uses *booleanUses) sourceGuard {
	g := guards[a.branch.Cond.Pos()]
	if g.switchCase {
		// A case can be entered through several labels. Require identical
		// returns independent of which label matched.
		if !a.returns[0].IsValid() ||
			slices.ContainsFunc(
				a.values,
				func(v branchValue) bool { return !sameValue(v.sides[0], v.sides[1]) },
			) {
			return sourceGuard{}
		}
	}

	if g.pos.IsValid() {
		return g
	}

	for i, exit := range a.returns {
		if exit.IsValid() && len(a.branch.Block().Succs[i].Preds) == 1 &&
			guards[exit].pos.IsValid() {
			return guards[exit]
		}
	}

	return guards[guards.readPosition(a.branch, info, uses)]
}

// A bare boolean has no position on the SSA branch. Match it only
// when a single source read remains after locating the other branches
// by the explicit returns in their bodies.
func (guards guardIndex) readPosition(b *ssa.If, info *types.Info, uses *booleanUses) token.Pos {
	switch b.Cond.(type) {
	case *ssa.Parameter, *ssa.Extract, *ssa.Call, *ssa.Phi:
	default:
		return token.NoPos
	}

	positions := uses.positions(decision{source: b.Cond}, info)
	if len(positions) == 0 {
		return token.NoPos
	}

	return guards.unmatchedRead(b, positions)
}

func (guards guardIndex) unmatchedRead(b *ssa.If, positions []token.Pos) token.Pos {
	refs := b.Cond.Referrers()
	if refs == nil || len(*refs) > maxOperands {
		return token.NoPos
	}

	if len(*refs) == 1 && len(positions) == 1 {
		return positions[0]
	}

	unused := make(map[token.Pos]bool, len(positions))
	for _, pos := range positions {
		unused[pos] = true
	}

	for _, ref := range *refs {
		branch, ok := ref.(*ssa.If)
		if !ok || branch == b {
			continue
		}

		pos := guards.returnGuard(branch)
		if !unused[pos] {
			return token.NoPos
		}

		delete(unused, pos)
	}

	if len(unused) == 1 {
		for pos := range unused {
			return pos
		}
	}

	return token.NoPos
}

func (guards guardIndex) returnGuard(b *ssa.If) token.Pos {
	for i, succ := range b.Block().Succs {
		ret, ok := succ.Instrs[len(succ.Instrs)-1].(*ssa.Return)
		if !ok || len(succ.Preds) != 1 {
			continue
		}

		g := guards[ret.Pos()]
		if g.cond != nil && g.negated == (i == 1) {
			expr, _ := unnegated(g.cond)
			return conditionPos(expr)
		}
	}

	return token.NoPos
}

func guardPositions(fn *ssa.Function) guardIndex {
	positions := make(guardIndex)
	if fn.Syntax() == nil {
		return positions
	}

	for node := range ast.Preorder(fn.Syntax()) {
		switch stmt := node.(type) {
		case *ast.CaseClause:
			if len(stmt.List) != 0 {
				positions[stmt.List[len(stmt.List)-1].Pos()] = sourceGuard{
					pos:        stmt.Case,
					switchCase: true,
				}
			}
		case *ast.IfStmt:
			guard := positions.condition(stmt, stmt.Cond)
			if guard.pos.IsValid() && len(stmt.Body.List) == 1 {
				if ret, ok := stmt.Body.List[0].(*ast.ReturnStmt); ok {
					positions[ret.Return] = guard
				}
			}
		}
	}

	return positions
}

func (guards guardIndex) condition(stmt *ast.IfStmt, expr ast.Expr) sourceGuard {
	part, negated := unnegated(expr)
	if op, ok := part.(*ast.BinaryExpr); ok && (op.Op == token.LAND || op.Op == token.LOR) {
		guards.condition(stmt, op.X)
		guards.condition(stmt, op.Y)

		return sourceGuard{}
	}

	guard := sourceGuard{
		stmt:    stmt,
		cond:    expr,
		pos:     stmt.If,
		negated: negated,
		operand: expr != stmt.Cond,
	}
	if guard.operand {
		guard.pos = expr.Pos()
	}
	// Do not match an unsupported expression to a synthetic loop decision.
	if pos := conditionPos(part); pos.IsValid() {
		guards[pos] = guard
	}

	return guard
}

func (d Routine) equalResults(a alternative, keep int) Gap {
	outcome := a.guard.outcome(keep)
	action := "the same assignments can serve both outcomes of this check"

	switch {
	case a.direct != nil:
		action = fmt.Sprintf(
			"inline the %t path for both outcomes and remove the return at %s",
			outcome,
			sourcePoint(d.Files, a.direct.Pos()),
		)
	case a.guard.switchCase:
		action = fmt.Sprintf("this case and the fallback at %s can share one return",
			sourcePoint(d.Files, a.returns[1]))
	case a.returns[keep].IsValid():
		action = fmt.Sprintf(
			"use the return at %s for both outcomes of this check",
			sourcePoint(d.Files, a.returns[keep]),
		)
	case a.armCost(keep) == 0:
		action = "skip the conditional assignments"
	case len(a.values) == 1 && model.IsNilConstant(a.values[0].sides[keep]):
		action = "use nil for both outcomes of this check"
	case len(a.values) == 1 && model.IsNilConstant(a.values[0].sides[1-keep]):
		action = "keep the checked value, including when it is nil"
	case !a.guard.switchCase:
		action = fmt.Sprintf(
			"use the assignments for %t on both paths",
			outcome,
		)
	}

	return Gap{
		Files: d.Files,
		Pos:   a.guard.pos,
		keep:  outcome,
		Kind:  redundantBranch,
		Message: fmt.Sprintf(
			"in %q, %s. This preserves every result. Keep any work done by the condition",
			d.Function.Name(),
			action,
		),
	}
}

// Test both directions. One change may preserve only the test outcomes
// while keeping the other result also preserves production behavior.
func (r *routine) bestChange(s suite, a alternative, edits *choices) Gap {
	var best Gap

	for keep := 1; keep >= 0; keep-- {
		if !r.testedChange(a, keep) {
			continue
		}

		edits.record(keep, unknownProof)

		proof := impact{useTrace: s.trace(), tests: true}
		if !proof.unchanged(&r.tests, a, keep) {
			continue
		}

		evidence := proof.evidence
		proof.tests = false

		equivalent := proof.unchanged(&r.production, a, keep)
		if equivalent {
			edits.equivalent(keep, "observed results of production and test callers")
		} else {
			edits.record(keep, unassertedProof)
		}

		if !best.Pos.IsValid() || equivalent && best.Kind != redundantBranch {
			best = r.changeGap(a, keep, evidence, equivalent)
		}

		if equivalent && edits == nil {
			break
		}
	}

	return best
}

// With only one tested arm, changing the other arm would trivially
// preserve every test. Instead ask whether the tests would notice if
// they got the same behavior production already gets.
func (r *routine) testedChange(a alternative, keep int) bool {
	// A caller proof applies to this edge only. Replacing a shared
	// return would also change paths that bypass this branch.
	branch := a.branch
	if !a.canKeep(keep) ||
		a.returns[1-keep].IsValid() && len(branch.Block().Succs[1-keep].Preds) > 1 {
		return false
	}

	tested := r.tests.choices[branch]
	if tested == either {
		return true
	}

	return tested == chosenEdge(keep != 0) &&
		r.production.choices[branch] == chosenEdge(keep == 0) &&
		r.completeInputs() && !r.CompileOnlyUse
}

func (p *impact) preserves(a alternative, keep int) bool {
	changes := make(changedValues)
	ok := a.compare(keep, nil, func(r *relation, value branchValue) bool {
		d, known := r.delta(value.sides[0], value.sides[1])
		if known && len(d) == 0 {
			return true
		}

		if value.join == nil {
			return false
		}

		if !known {
			// Different strings, for example, can still give the same
			// length at every use.
			change := results{
				original: r.values.get(value.sides[0]),
				modified: r.values.get(value.sides[1]),
			}

			return p.unseen(value.join, nil, compareInput(value.join, change, nil, nil))
		}

		changes[value.join] = d

		return true
	})

	return ok && (len(changes) == 0 || changes.converge(a.values[0].join.Block()))
}

func (p *impact) unchanged(paths *paths, a alternative, keep int) bool {
	for _, input := range paths.inputs {
		if !input.reaches(a.branch) {
			continue
		}

		values := newBindings(nil).bind(paths.Function, input.args)

		choice, known := values.get(a.branch.Cond).boolean()
		if known && choice == (keep == 0) {
			continue
		}

		if !a.compare(keep, input.args, func(r *relation, v branchValue) bool {
			original, modified := v.sides[1-keep], v.sides[keep]

			diff, ok := r.delta(original, modified)
			if ok && len(diff) == 0 {
				return true
			}

			change := results{r.values.get(original), r.values.get(modified), diff}
			if v.join != nil {
				return p.unseen(v.join, nil, compareInput(v.join, change, input, paths.Files))
			}

			return p.returned(input, v.result, change, nil)
		}) {
			return false
		}
	}

	return true
}

// Even equal strings can have distinct backing addresses visible to
// reflection. A consumer that reads only the text can still agree.
type results struct {
	original, modified fact
	diff               linearDelta
}

func (v fact) identifiesValue() bool {
	return v.IsNil() || v.Value != nil && v.Value.Kind() != constant.String
}

func (d results) identical() bool {
	return d.original.identifiesValue() && d.original.same(d.modified)
}

func (r *routine) changeGap(a alternative, keep int, evidence string, equivalent bool) Gap {
	var action string

	outcome := a.guard.outcome(keep)

	switch {
	case a.direct != nil:
		action = fmt.Sprintf(
			"inlining the %t path for both outcomes and removing the return at %s",
			outcome,
			sourcePoint(r.Files, a.direct.Pos()),
		)
	case a.returns[keep].IsValid():
		before, after := a.returns[1-keep], a.returns[keep]
		action = fmt.Sprintf(
			"using the return at %s instead of %s",
			sourcePoint(r.Files, after),
			sourcePoint(r.Files, before),
		)
	default:
		action = fmt.Sprintf(
			"using the value selected when this condition is %t",
			outcome,
		)
	}

	if label := a.description(keep); label != "" {
		action += " (" + label + ")"
	}

	kind := "unasserted_branch"
	detail := "cannot change the analyzed Go test outcomes. " + evidence + "Add a test that distinguishes the results or simplify the branch if unsupported."

	if equivalent {
		kind = redundantBranch
		detail = "preserves the results observed by all analyzed production and test callers. Simplify the branch."
	}

	return Gap{
		Pos:   a.guard.pos,
		keep:  outcome,
		Files: r.Files,
		Kind:  kind,
		Message: fmt.Sprintf(
			"in %q, %s %s Preserve the condition's effects",
			r.Function.Name(),
			action,
			detail,
		),
	}
}

func (a alternative) description(keep int) string {
	if len(a.values) != 1 {
		return ""
	}

	values := a.values[0].sides

	x, ok := values[1-keep].(*ssa.Const)
	if !ok {
		return ""
	}

	y, ok := values[keep].(*ssa.Const)
	if !ok {
		return ""
	}

	const maxLabel = 80

	left, right := scalarLiteral(x.Value), scalarLiteral(y.Value)
	if left == "" || right == "" || left == right || len(left)+len(right) > maxLabel {
		return ""
	}

	return left + " becomes " + right
}

func sourcePoint(files *token.FileSet, pos token.Pos) string {
	p := files.PositionFor(pos, false)
	return fmt.Sprintf("%s:%d:%d", filepath.Base(p.Filename), p.Line, p.Column)
}

// A guard can rebuild the very tuple that a call already returned.
// This is a replacement of both returns, not a redirect to either one.
// Keep the producer, including all its effects, exactly once.
func (s suite) forwardedTuple(d Routine, a alternative) Gap {
	if !a.returns[0].IsValid() || !a.returns[1].IsValid() || len(a.values) < 2 {
		return Gap{}
	}

	left, right := (redirect{a.branch, true}).tupleGuard(), (redirect{a.branch, false}).tupleGuard()
	if left == nil || right == nil {
		return Gap{}
	}

	call := left.part.Tuple.(*ssa.Call)

	source := s[call.Call.StaticCallee()]
	if source == nil || source.Function.Recover != nil ||
		!types.Identical(d.Function.Signature.Results(), source.Function.Signature.Results()) ||
		!a.rebuilds(source.Function, left, right) {
		return Gap{}
	}

	return Gap{Files: d.Files, Pos: a.guard.pos, Kind: redundantBranch, Message: fmt.Sprintf(
		"in %q, return the results of %q at %s unchanged. Both paths reproduce that call's results. Keep all work before this check",
		d.Function.Name(),
		source.Function.Name(),
		sourcePoint(d.Files, call.Pos()),
	)}
}

func (a alternative) rebuilds(fn *ssa.Function, left, right *tupleGuard) bool {
	p := newBindings(nil)
	seen := false

	for _, b := range fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}

		seen = true

		if !a.matchesTuple(0, left, ret, p) || !a.matchesTuple(1, right, ret, p) {
			return false
		}
	}

	return seen
}

func (a alternative) matchesTuple(side int, g *tupleGuard, ret *ssa.Return, p bindings) bool {
	if !g.possible(p.atReturn(ret, g.part.Index)) {
		return true
	}

	for i, v := range a.values {
		value := v.sides[side]
		if extracted, ok := value.(*ssa.Extract); ok && extracted.Tuple == g.part.Tuple &&
			extracted.Index == i {
			continue
		}

		literal, ok := value.(*ssa.Const)
		if !ok {
			return false
		}

		if sameValue(ret.Results[i], literal) {
			continue
		}

		want := constantFact(literal)
		if !want.identifiesValue() {
			return false
		}

		if i == g.part.Index && want.same(g.want) {
			continue
		}

		if !want.same(p.atReturn(ret, i)) {
			return false
		}
	}

	return true
}
