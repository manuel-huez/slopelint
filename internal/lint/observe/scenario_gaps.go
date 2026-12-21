package observe

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// A zero outcome is an unreached instruction. An unknown condition has
// both bits set. Never infer a missing case from a boolean read inside
// the case expression: only the switch comparison selects that case.
type outcomes struct {
	conditions map[token.Pos]outcome
	cases      map[token.Pos]outcome
}

func (facts outcomes) known(e ast.Expr) (bool, bool) {
	v := facts.conditions[conditionPos(e)]
	return v == takesTrue, v == takesTrue || v == takesFalse
}

func (facts outcomes) permitsOther(e ast.Expr, tested bool) bool {
	reached := false
	v, ok := forced(e, func(x ast.Expr) (bool, bool) {
		reached = reached || facts.conditions[conditionPos(x)] != 0
		return facts.known(x)
	})

	return reached && (!ok || v != tested)
}

func (facts outcomes) record(value ssa.Value, choice outcome) {
	switch v := value.(type) {
	case *ssa.BinOp:
		if v.Op == token.EQL {
			facts.cases[v.Pos()] |= choice
		}
	case *ssa.Call, *ssa.Field:
	case *ssa.UnOp:
		addr, ok := v.X.(*ssa.FieldAddr)
		if !ok || v.Op != token.MUL {
			return
		}

		value = addr
	default:
		return
	}

	if value.Pos().IsValid() {
		facts.conditions[value.Pos()] |= choice
	}
}

func (p *paths) outcomes(uses *booleanUses) outcomes {
	facts := outcomes{make(map[token.Pos]outcome), make(map[token.Pos]outcome)}
	bools := make(map[ssa.Value]outcome)

	for branch, choice := range p.choices {
		facts.record(branch.Cond, choice)

		switch branch.Cond.(type) {
		case *ssa.Parameter, *ssa.Extract, *ssa.Call:
			bools[branch.Cond] |= choice
		}
	}

	for value, choice := range bools {
		for _, pos := range uses.positions(decision{source: value}, p.Info) {
			facts.conditions[pos] = choice
		}
	}

	if len(bools) > 0 {
		p.bindReturns(p.Info, facts)
	}

	return facts
}

// The SSA branch has no source position of its own. For repeated reads
// of one boolean, its direct return successor can identify a particular
// guard unambiguously, even when other reads have the opposite result.
func (p *paths) guardedReturns() map[token.Pos]*ssa.If {
	returns := make(map[token.Pos]*ssa.If)

	for branch := range p.choices {
		if _, ok := branch.Cond.(*ssa.Parameter); !ok {
			continue
		}

		for _, s := range branch.Block().Succs {
			if len(s.Preds) != 1 {
				continue
			}

			if exit, ok := s.Instrs[len(s.Instrs)-1].(*ssa.Return); ok {
				returns[exit.Pos()] = branch
			}
		}
	}

	return returns
}

func (p *paths) bindReturns(info *types.Info, facts outcomes) {
	returns := p.guardedReturns()
	for node := range ast.Preorder(p.Function.Syntax()) {
		stmt, ok := node.(*ast.IfStmt)
		if !ok || len(stmt.Body.List) == 0 {
			continue
		}

		exit, ok := stmt.Body.List[0].(*ast.ReturnStmt)
		if !ok {
			continue
		}

		branch := returns[exit.Pos()]

		id := directBoolean(stmt.Cond)
		if branch != nil && id != nil && info.Uses[id] == branch.Cond.(*ssa.Parameter).Object() {
			facts.conditions[id.Pos()] = p.choices[branch]
		}
	}
}

func unnegated(e ast.Expr) (ast.Expr, bool) {
	negated := false

	e = ast.Unparen(e)
	for {
		op, ok := e.(*ast.UnaryExpr)
		if !ok || op.Op != token.NOT {
			break
		}

		negated = !negated
		e = ast.Unparen(op.X)
	}

	return e, negated
}

func directBoolean(e ast.Expr) *ast.Ident {
	e, _ = unnegated(e)
	id, _ := e.(*ast.Ident)

	return id
}

func (p *paths) hasDecision() bool {
	for _, choice := range p.choices {
		if choice != either {
			return true
		}
	}

	return false
}

// Compare production with tests before joining them. A missing caller
// prevents a proof about all calls but need not hide a gap in the tests.
func (r *routine) gaps() []Gap {
	tests := r.tests.hasDecision()

	complete := r.completeInputs() && !r.CompileOnlyUse && r.production.hasDecision()
	if len(r.production.choices) == 0 || !tests && !complete {
		return nil
	}

	var (
		uses booleanUses
		out  []Gap
	)

	prod := r.production.outcomes(&uses)

	tested := r.tests.outcomes(&uses)
	if tests {
		out = r.testGaps(tested, prod)
	}

	if complete {
		r.shareDecisions(prod, tested)
	}

	return out
}

// Different inputs can force the same decision, such as a label staying
// nonempty after trimming. An unknown value admits both outcomes.
func (r *routine) shareDecisions(all, tested outcomes) {
	for pos, choice := range tested.conditions {
		all.conditions[pos] |= choice
	}

	exclusions(r.Function.Syntax(), r.Files, decisions(all.known),
		func(_ token.Pos, expr ast.Expr, keep bool, skip Exclusion) {
			if skip.Lines > 0 {
				r.Arms.fix(expr, keep, r.Function.Name())
			}
		},
	)
}

func (r *routine) testGaps(tested, prod outcomes) []Gap {
	body := r.Function.Syntax()

	var out []Gap

	exclusions(
		body,
		r.Files,
		decisions(tested.known),
		func(pos token.Pos, cond ast.Expr, v bool, skip Exclusion) {
			if skip.Lines == 0 {
				return
			}

			if !prod.permitsOther(cond, v) {
				return
			}

			detail := fmt.Sprintf(
				"the condition in %q is always %t when reached from the analyzed Go tests",
				r.Function.Name(),
				v,
			)
			gap := r.gap(pos, detail, skip)
			gap.Guard = r.Files.PositionFor(cond.Pos(), false)
			out = append(out, gap)
		},
	)

	for node := range ast.Preorder(body) {
		if sw, ok := node.(*ast.SwitchStmt); ok {
			out = append(out, r.switchGaps(sw, tested, prod)...)
		}
	}

	return out
}

func (r *routine) gap(pos token.Pos, detail string, skip Exclusion) Gap {
	return Gap{
		Files: r.Files,
		Pos:   pos,
		Kind:  "untested_branch",
		Message: detail + skip.Message(
			" in those tests",
		) + ". Add a test that requires this path or remove it if unsupported",
	}
}

// SSA gives each comparison in a tagged switch the position of its
// case expression. A fallthrough can enter the body without a comparison.
func (r *routine) switchGaps(sw *ast.SwitchStmt, tested, prod outcomes) []Gap {
	if sw.Tag == nil {
		return nil
	}

	var (
		out           []Gap
		previousFalls bool
		last          token.Pos
	)

	for _, s := range sw.Body.List {
		if list := s.(*ast.CaseClause).List; len(list) > 0 {
			last = list[len(list)-1].Pos()
		}
	}

	for _, s := range sw.Body.List {
		c := s.(*ast.CaseClause)
		if !previousFalls && len(c.Body) > 0 && missingCase(c, last, tested, prod) {
			out = append(out, r.caseGap(c))
		}

		previousFalls = fallsThrough(c)
	}

	return out
}

func missingCase(c *ast.CaseClause, last token.Pos, tested, prod outcomes) bool {
	if len(c.List) == 0 {
		// The default needs a false edge from the last comparison.
		return prod.cases[last]&takesFalse != 0 && tested.cases[last]&takesFalse == 0
	}

	selected := false

	for _, expr := range c.List {
		pos := expr.Pos()
		t, p := tested.cases[pos], prod.cases[pos]
		// An unrecognized comparison is not evidence that the label
		// was missed. A single label can select the entire clause.
		if t|p == 0 || t&takesTrue != 0 {
			return false
		}

		selected = selected || p&takesTrue != 0
	}

	return selected
}

func (r *routine) caseGap(c *ast.CaseClause) Gap {
	detail := fmt.Sprintf("the analyzed Go tests cannot select this case in %q", r.Function.Name())
	return r.gap(c.Pos(), detail, unreachableRange(r.Files, "case body", c.Body))
}

func fallsThrough(c *ast.CaseClause) bool {
	for _, stmt := range c.Body {
		for node := range ast.Preorder(stmt) {
			if b, ok := node.(*ast.BranchStmt); ok && b.Tok == token.FALLTHROUGH {
				return true
			}
		}
	}

	return false
}

// TypeInputs follows the actual SSA operand. Equal names in a different
// field, or a test of a different consumer, do not supply this assertion.
func (s Scenarios) TypeInputs(
	check *ssa.TypeAssert,
	accepted []types.Type,
	extra DispatchInputs,
) StateRoute {
	fn := check.Parent()
	r := s.suite[fn]

	var prod, tests []*sample

	in := StateRoute{Unresolved: true}
	if r != nil && !r.TargetDependent {
		in.Unresolved = !r.completeInputs() || r.CompileOnlyUse
		prod, tests = r.production.inputs, r.tests.inputs
	}

	// Observing a pair does not make an interface edge exhaustive.
	if more := extra[fn]; more != nil {
		in.Unresolved = true
		prod = slices.Concat(prod, more.production)
		tests = slices.Concat(tests, more.tests)
	}

	in.Production, in.Rejected = s.received(prod, check, accepted, &in)
	in.Tests, in.RejectedTests = s.received(tests, check, accepted, &in)
	in.Unresolved = in.Unresolved || len(in.Production) == 0

	return in
}

func (s Scenarios) received(
	inputs []*sample,
	check *ssa.TypeAssert,
	accepted []types.Type,
	in *StateRoute,
) ([]string, []string) {
	var seen, rejected []string

	for _, input := range inputs {
		if !input.reaches(check) {
			continue
		}

		value := newBindings(s.returns).bind(check.Parent(), input.args).get(check.X)

		if value.dynamic == nil && !value.IsNil() {
			in.Unresolved = true
			continue
		}

		name := nilLiteral
		if value.dynamic != nil {
			name = types.TypeString(types.Unalias(value.dynamic), nil)
		}

		seen = append(seen, name)

		switch value.acceptedBy(accepted) {
		case takesFalse:
			rejected = append(rejected, name)
		case either:
			in.Unresolved = true
		case takesTrue:
		}
	}

	slices.Sort(seen)
	slices.Sort(rejected)

	return slices.Compact(seen), slices.Compact(rejected)
}

func (v fact) acceptedBy(accepted []types.Type) outcome {
	result := takesFalse

	for _, t := range accepted {
		matches, known := v.asserts(t).boolean()
		if matches {
			return takesTrue
		}

		if !known {
			result = either
		}
	}

	return result
}
