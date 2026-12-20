package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

type conditionPaths struct {
	yes, no    []state
	simplified bool
}

func (p conditionPaths) reachingRight(op token.Token) []state {
	if op == token.LAND {
		return p.yes
	}

	return p.no
}

func (p conditionPaths) decided() bool {
	return (len(p.yes) == 0) != (len(p.no) == 0)
}

func (p conditionPaths) needsReport() bool {
	return p.decided() && !p.simplified
}

type junctionCheck func([]state, *ast.BinaryExpr, conditionPaths, conditionPaths) bool

// Partition both outcomes in a single forward walk. Re-evaluating the
// left prefix at every junction is expensive on long short-circuit chains
// and can apply writes on paths where the right operand never runs.
func (c conditionEval) partition(
	states []state,
	expr ast.Expr,
	check junctionCheck,
) conditionPaths {
	if len(states) == 0 {
		return conditionPaths{}
	}

	expr = ast.Unparen(expr)
	if neg, ok := expr.(*ast.UnaryExpr); ok && neg.Op == token.NOT {
		inner := c.partition(states, neg.X, check)
		inner.yes, inner.no = inner.no, inner.yes

		return inner
	}

	e, ok := expr.(*ast.BinaryExpr)
	if !ok || (e.Op != token.LAND && e.Op != token.LOR) {
		return c.partitionAtom(states, expr)
	}

	left := c.partition(states, e.X, check)
	right := c.partition(left.reachingRight(e.Op), e.Y, check)

	if check != nil && c.decisions == nil {
		right.simplified = check(states, e, left, right)
	}

	if e.Op == token.LAND {
		right.no = c.budget.normalize(append(left.no, right.no...))
	} else {
		right.yes = c.budget.normalize(append(left.yes, right.yes...))
	}

	return right
}

func (c conditionEval) partitionAtom(states []state, expr ast.Expr) conditionPaths {
	var paths conditionPaths

	// An operand may overwrite a field checked by the previous operand.
	after := c.q.writesOf(expr).apply(states)
	if c.callers != nil {
		c.callers.observeCondition(expr, states, after)
	}

	for _, st := range after {
		tri, _ := c.truth(st, expr)
		switch tri {
		case triTrue:
			paths.yes = append(paths.yes, st)
		case triFalse:
			paths.no = append(paths.no, st)
		case triUnknown:
			paths.yes = append(paths.yes, c.refineAtom(st, expr, true)...)
			paths.no = append(paths.no, c.refineAtom(st, expr, false)...)
		}
	}

	paths.yes = c.budget.normalize(paths.yes)
	paths.no = c.budget.normalize(paths.no)

	if test := c.q.stableValue(expr); test != nil {
		paths.yes, _ = c.budget.split(paths.yes, test, assumption{expr: expr, want: true})
		_, paths.no = c.budget.split(paths.no, test, assumption{expr: expr})
	}

	// Observe each operand only on paths that reach it, before the
	// junction joins in paths where the operand was skipped.
	if c.decisions != nil {
		c.decisions.observe(expr, paths)
	}

	return paths
}

// A comparison such as validate(x) != nil also contains a direct call.
// For nested calls, discard possible writes from all sibling operands.
// A skipped operand or a closure body cannot supply an observation.
func (c *callerFacts) observeCondition(expr ast.Expr, before, after []state) {
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BinaryExpr:
			return n.Op != token.LAND && n.Op != token.LOR
		case *ast.CallExpr:
			if c.q.info.Types[n].Value != nil {
				return false
			}

			if c.sites[n] != nil {
				states := after
				if n == expr {
					states = before
				}

				for _, st := range states {
					c.observe(st, n)
				}
			}
		}

		return true
	})
}

func (c conditionEval) refineAtom(st state, expr ast.Expr, want bool) []state {
	switch e := expr.(type) {
	case *ast.CallExpr:
		return c.refineCallCondition(st, e, want)
	case *ast.BinaryExpr:
		return c.refineBinary(st, e, want)
	case *ast.Ident, *ast.SelectorExpr:
		return c.refineBoolSymbol(st, e, want)
	default:
		return []state{st}
	}
}

func (c conditionEval) refineCallCondition(
	st state,
	call *ast.CallExpr,
	wantTrue bool,
) []state {
	if next, ok := c.calls.refineCall(st, call, wantTrue); ok {
		return next
	}

	return []state{st}
}

func (c conditionEval) refineBinary(
	st state,
	expr *ast.BinaryExpr,
	wantTrue bool,
) []state {
	// token.Token includes operators not meaningful for this expression type.
	//exhaustive:ignore
	switch expr.Op {
	case token.EQL:
		return c.refineEquality(st, expr.X, expr.Y, wantTrue, expr.Pos())
	case token.NEQ:
		return c.refineEquality(st, expr.X, expr.Y, !wantTrue, expr.Pos())
	case token.GTR, token.GEQ, token.LSS, token.LEQ:
		return c.refineOrderedComparison(st, expr, wantTrue)
	default:
		return []state{st}
	}
}

func (c conditionEval) refineEquality(
	st state,
	lhs ast.Expr,
	rhs ast.Expr,
	wantEqual bool,
	pos token.Pos,
) []state {
	if next, ok := c.calls.refineCallScalar(st, lhs, rhs, wantEqual); ok {
		return next
	}

	if sym, value, ok := c.q.symbolScalar(lhs, rhs); ok {
		return c.refineSymbolScalar(st, lhs, sym, value, wantEqual, pos)
	}

	if sym, value, ok := c.q.symbolScalar(rhs, lhs); ok {
		return c.refineSymbolScalar(st, rhs, sym, value, wantEqual, pos)
	}

	return []state{st}
}

func (c conditionEval) refineOrderedComparison(
	st state,
	expr *ast.BinaryExpr,
	wantTrue bool,
) []state {
	if sym, value, ok := c.q.symbolScalar(expr.X, expr.Y); ok {
		return refineSymbolOrdered(st, sym, value, expr.Op, wantTrue, expr.Pos())
	}

	if sym, value, ok := c.q.symbolScalar(expr.Y, expr.X); ok {
		return refineSymbolOrdered(
			st,
			sym,
			value,
			astutil.ReverseOrderedOp(expr.Op),
			wantTrue,
			expr.Pos(),
		)
	}

	return []state{st}
}

func (c conditionEval) refineBoolSymbol(st state, expr ast.Expr, wantTrue bool) []state {
	sym, ok := c.q.symbolOf(expr)
	if !ok || !isBoolType(sym.typ) {
		return []state{st}
	}

	value := Scalar{Kind: ScalarBool, Text: boolFalseText}
	if wantTrue {
		value.Text = boolTrueText
	}

	return c.refineSymbolScalar(st, expr, sym, value, true, expr.Pos())
}

func refineSymbolOrdered(
	st state,
	sym symbol,
	value Scalar,
	op token.Token,
	wantTrue bool,
	pos token.Pos,
) []state {
	if !isLenSymbol(sym) || value.Kind != ScalarInt {
		return []state{st}
	}

	limit, ok := scalarIntValue(value)
	if !ok {
		return []state{st}
	}

	if always, ok := lenCompareFromNonNegative(limit, op); ok {
		if wantTrue == always {
			return []state{st}
		}

		return nil
	}

	if next, refined, ok := refineLenCompare(st, sym, op, limit, wantTrue, pos); ok {
		if !refined {
			return []state{st}
		}

		return []state{next}
	}

	return []state{st}
}

func (c conditionEval) refineSymbolScalar(
	st state,
	expr ast.Expr,
	sym symbol,
	value Scalar,
	wantEq bool,
	pos token.Pos,
) []state {
	// Do not carry a local's only read into every subsequent branch.
	// An alias or a saved call result can still refine other variables.
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		v, _ := c.q.info.Uses[id].(*types.Var)

		_, bound := st.bindings[sym.key]
		if c.q.localUses[v] == 1 && !bound && len(st.aliases[sym.key]) == 0 &&
			st.facts[sym.key].empty() {
			return []state{st}
		}
	}

	test := boundContract{
		sym: sym, value: value, wantEq: wantEq,
		why: evidence{pos: pos, text: equalityText(sym, value, wantEq)},
	}

	next, ok := test.refine(st)
	if !ok {
		return nil
	}

	return []state{next}
}

func setExact(st state, sym symbol, value Scalar, why evidence) (state, bool) {
	out, keys := clonedAliasClosure(st, sym)

	for _, key := range keys {
		fact := out.facts[key]
		if fact.exact != nil {
			if fact.exact.value != value {
				return state{}, false
			}

			continue
		}

		if _, bad := fact.not[value]; bad {
			return state{}, false
		}
	}

	for _, key := range keys {
		// A refinement narrows the same value. An assignment will already
		// have invalidated the destination before installing its new fact.
		out.facts[key] = fact{
			exact: &exactFact{value: value, why: why},
			input: out.facts[key].input,
		}
	}

	switch {
	case value.Kind == ScalarNil && hasNilLen(sym.typ):
		return setExact(out, lenSymbolForBase(sym), zeroScalar, why)
	case sym.nilLen && value != zeroScalar:
		return addNot(out, lenBaseSymbol(sym), nilScalar, why)
	}

	return out, true
}

func hasNilLen(t types.Type) bool {
	if t == nil {
		return false
	}

	switch t.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Chan:
		return true
	default:
		return false
	}
}

func addNot(st state, sym symbol, value Scalar, why evidence) (state, bool) {
	out, keys := clonedAliasClosure(st, sym)

	for _, key := range keys {
		if out.facts[key].exact != nil && out.facts[key].exact.value == value {
			return out, false
		}
	}

	for _, key := range keys {
		f := out.facts[key]
		if f.exact != nil {
			continue
		}

		f.not = maps.Clone(f.not)
		if f.not == nil {
			f.not = make(map[Scalar]evidence)
		}

		f.not[value] = why
		if isBoolType(sym.typ) && value.Kind == ScalarBool {
			other := Scalar{Kind: ScalarBool, Text: boolTrueText}
			if value.Text == boolTrueText {
				other.Text = boolFalseText
			}

			f.exact = &exactFact{value: other, why: why}
			f.not = nil
		}

		out.facts[key] = f
	}

	if sym.nilLen && value == zeroScalar {
		return addNot(out, lenBaseSymbol(sym), nilScalar, why)
	}

	return out, true
}

func clonedAliasClosure(st state, sym symbol) (state, []string) {
	out := st.clone()

	return out, aliasClosure(out, sym.key)
}

type decisions map[ast.Expr]triState

// A loop or switch may reach the same condition more than once.
func (d decisions) observe(expr ast.Expr, paths conditionPaths) {
	current := triUnknown
	if paths.decided() {
		current = triFalse
		if len(paths.yes) != 0 {
			current = triTrue
		}
	}

	if prior, ok := d[expr]; ok && prior != current {
		current = triUnknown
	}

	d[expr] = current
}
