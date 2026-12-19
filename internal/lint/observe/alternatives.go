package observe

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// An edit redirects one edge after its condition has been evaluated.
const (
	redundantBranch = "redundant_branch"
	branchArms      = 2
)

// The paths must return immediately or meet at the same program point.
// In the latter case the only values that can differ are the join's Phis.
type alternative struct {
	guard   sourceGuard
	branch  *ssa.If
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

// A comparison with nil identifies an exact value on one edge, even
// for an opaque call result. On that edge replacing nil with the tested
// value (or vice versa) cannot change that result slot. Boxing a typed
// nil is a different instruction and must not match.
func (a alternative) equalOnChange(v branchValue, keep int) bool {
	if sameValue(v.sides[0], v.sides[1]) {
		return true
	}

	cmp, ok := a.branch.Cond.(*ssa.BinOp)
	if !ok || ((cmp.Op != token.NEQ || keep != 0) && (cmp.Op != token.EQL || keep != 1)) {
		return false
	}

	if !nilValue(cmp.X) && !nilValue(cmp.Y) {
		return false
	}

	return sameValue(cmp.X, v.sides[0]) && sameValue(cmp.Y, v.sides[1]) ||
		sameValue(cmp.X, v.sides[1]) && sameValue(cmp.Y, v.sides[0])
}

func nilValue(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.IsNil()
}

func (s suite) comparisons(d Routine, edits changes) []Gap {
	var (
		out    []Gap
		guards guardIndex
		uses   booleanUses
	)

	for _, block := range d.Function.Blocks {
		branch, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		a := compareArms(branch)

		useful := slices.ContainsFunc(a.values, func(v branchValue) bool {
			return v.join != nil || !slices.Contains(d.Reported, v.result)
		})
		if !useful && edits == nil {
			continue
		}

		if guards == nil {
			guards = guardPositions(d.Function)
		}

		a.guard = guards.locate(a, d.Info, &uses)
		if !a.guard.pos.IsValid() {
			continue
		}

		pair := edits.add(d, a)

		if !useful {
			continue
		}

		gap := s.simplification(d, a, pair)
		if gap.Pos.IsValid() {
			if gap.Kind == redundantBranch {
				d.Arms.Record(a.guard.cond, gap.Pos, gap.Kind, gap.keep)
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

func (s suite) simplification(d Routine, a alternative, edits *choices) Gap {
	if a.guard.operand {
		return Gap{}
	}

	var equal Gap

	for keep := range branchArms {
		if !slices.ContainsFunc(
			a.values,
			func(v branchValue) bool { return !a.equalOnChange(v, keep) },
		) {
			edits.record(keep, equivalentProof)

			if !equal.Pos.IsValid() {
				equal = d.equalResults(a, keep)
			}
		}
	}

	if equal.Pos.IsValid() {
		return equal
	}

	if r := s[d.Function]; r != nil && r.tests.choices[a.branch] == either &&
		r.production.choices[a.branch] != 0 {
		return r.bestChange(s, a, edits)
	}

	return Gap{}
}

// Only a single decision can justify removing an entire arm. For the
// assertion report we can also change the result of one operand when
// reached, preserving the short-circuit order of the rest.
type sourceGuard struct {
	cond       ast.Expr
	pos        token.Pos
	negated    bool
	switchCase bool
	operand    bool
}

type guardIndex map[token.Pos]sourceGuard

func (guards guardIndex) locate(a alternative, info *types.Info, uses *booleanUses) sourceGuard {
	cond := a.branch.Cond

	g := guards[cond.Pos()]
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

	switch cond.(type) {
	case *ssa.Parameter, *ssa.Extract, *ssa.Call:
		if list := uses.positions(decision{source: cond}, info); len(list) == 1 {
			return guards[list[0]]
		}
	}

	return sourceGuard{}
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
			guard := positions.condition(stmt.Cond, stmt.If)
			if guard.pos.IsValid() && len(stmt.Body.List) == 1 {
				if ret, ok := stmt.Body.List[0].(*ast.ReturnStmt); ok {
					positions[ret.Return] = guard
				}
			}
		}
	}

	return positions
}

func (guards guardIndex) condition(expr ast.Expr, at token.Pos) sourceGuard {
	part, negated := unnegated(expr)
	if op, ok := part.(*ast.BinaryExpr); ok && (op.Op == token.LAND || op.Op == token.LOR) {
		guards.condition(op.X, token.NoPos)
		guards.condition(op.Y, token.NoPos)

		return sourceGuard{}
	}

	guard := sourceGuard{cond: expr, pos: at, negated: negated, operand: !at.IsValid()}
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
	action := "the same assignments can serve both outcomes of this check"

	switch {
	case a.guard.switchCase:
		action = fmt.Sprintf("this case and the fallback at %s can share one return",
			sourcePoint(d.Files, a.returns[1]))
	case a.returns[keep].IsValid():
		action = fmt.Sprintf(
			"use the return at %s for both outcomes of this check",
			sourcePoint(d.Files, a.returns[keep]),
		)
	case len(a.values) == 1 && nilValue(a.values[0].sides[keep]):
		action = "use nil for both outcomes of this check"
	case len(a.values) == 1 && !sameValue(a.values[0].sides[0], a.values[0].sides[1]):
		action = "keep the checked value, including when it is nil"
	}

	return Gap{
		Files: d.Files,
		Pos:   a.guard.pos,
		keep:  (keep == 0) != a.guard.negated,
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
		// A caller proof applies to this edge only. Replacing a shared
		// return would also change paths that bypass this branch.
		if a.returns[1-keep].IsValid() && len(a.branch.Block().Succs[1-keep].Preds) > 1 {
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
			edits.record(keep, equivalentProof)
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

func (p *impact) unchanged(paths *paths, a alternative, keep int) bool {
	for _, input := range paths.inputs {
		if !input.reaches(a.branch) {
			continue
		}

		values := input.args.bind(paths.Function, newBindings(nil))

		choice, known := values.get(a.branch.Cond).boolean()
		if known && choice == (keep == 0) {
			continue
		}

		for _, v := range a.values {
			if a.equalOnChange(v, keep) {
				continue
			}

			change := results{values.get(v.sides[1-keep]), values.get(v.sides[keep])}
			if change.identical() {
				continue
			}

			if v.join != nil {
				if !p.unseen(v.join, nil, compareInput(v.join, change, input, paths.Files)) {
					return false
				}
			} else if !p.returned(input, v.result, change, nil) {
				return false
			}
		}
	}

	return true
}

// Never infer identity from equal nilness, length or an unknown value.
type results struct{ original, modified fact }

func (d results) identical() bool {
	return (d.original.IsNil() || d.original.Value != nil) && d.original.same(d.modified)
}

func (r *routine) changeGap(a alternative, keep int, evidence string, equivalent bool) Gap {
	var action string

	switch {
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
			(keep == 0) != a.guard.negated,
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
		keep:  (keep == 0) != a.guard.negated,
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
