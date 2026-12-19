package flow

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

type conditionEval struct {
	decisions decisions
	results   *types.Tuple
	callers   *callerFacts
	q         *exprQuery
	calls     *callFacts
	budget    stateBudget
}

func (c conditionEval) truthAcross(states []state, expr ast.Expr) (triState, *evidence) {
	return truthAcrossStates(states, func(st state) (triState, *evidence) {
		return c.truth(st, expr)
	})
}

func truthAcrossStates(
	states []state,
	truth func(state) (triState, *evidence),
) (triState, *evidence) {
	if len(states) == 0 {
		return triUnknown, nil
	}

	allTrue := true
	allFalse := true

	var because *evidence

	for _, st := range states {
		tri, ev := truth(st)
		if tri != triTrue {
			allTrue = false
		}

		if tri != triFalse {
			allFalse = false
		}

		if because == nil && ev != nil {
			copyEv := *ev
			because = &copyEv
		}
	}

	if allTrue {
		return triTrue, because
	}

	if allFalse {
		return triFalse, because
	}

	return triUnknown, nil
}

func (c conditionEval) truth(st state, expr ast.Expr) (triState, *evidence) {
	truth, why := c.scalarTruth(st, expr)
	if truth != triUnknown {
		return truth, why
	}

	return c.orderTruth(st, expr)
}

func (c conditionEval) scalarTruth(st state, expr ast.Expr) (triState, *evidence) {
	expr = ast.Unparen(expr)
	if value, ok := c.q.scalarOf(expr); ok && value.Kind == ScalarBool {
		return boolTextTruth(value.Text), nil
	}

	switch expr := expr.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return c.truthBoolSymbol(st, expr)
	case *ast.UnaryExpr:
		if expr.Op != token.NOT {
			return triUnknown, nil
		}

		return c.truthNegation(st, expr.X)
	case *ast.BinaryExpr:
		return c.truthBinary(st, expr)
	}

	return triUnknown, nil
}

func boolTextTruth(text string) triState {
	if text == boolTrueText {
		return triTrue
	}

	return triFalse
}

func (c conditionEval) truthBoolSymbol(st state, expr ast.Expr) (triState, *evidence) {
	sym, ok := c.q.symbolOf(expr)
	if !ok || !isBoolType(sym.typ) {
		return triUnknown, nil
	}

	f, ok := st.facts[sym.key]
	if !ok || f.exact == nil || f.exact.value.Kind != ScalarBool {
		return triUnknown, nil
	}

	return triWhy(f.exact.value.Text == boolTrueText, f.exact.why)
}

func (c conditionEval) truthNegation(st state, expr ast.Expr) (triState, *evidence) {
	tri, ev := c.truth(st, expr)

	return invert(tri), ev
}

func (c conditionEval) truthBinary(st state, expr *ast.BinaryExpr) (triState, *evidence) {
	// token.Token includes operators not meaningful for this expression type.
	//exhaustive:ignore
	switch expr.Op {
	case token.LAND:
		return c.truthJunction(st, expr.X, expr.Y, triFalse)
	case token.LOR:
		return c.truthJunction(st, expr.X, expr.Y, triTrue)
	case token.EQL, token.NEQ:
		return c.truthCompare(st, expr.X, expr.Y, expr.Op == token.EQL)
	case token.GTR, token.GEQ, token.LSS, token.LEQ:
		return c.truthOrderedCompare(st, expr.X, expr.Y, expr.Op)
	default:
		return triUnknown, nil
	}
}

// truthJunction evaluates && (decisive is triFalse) or || (decisive is
// triTrue). A decisive left side wins without looking at the right side.
func (c conditionEval) truthJunction(
	st state,
	lhs, rhs ast.Expr,
	decisive triState,
) (triState, *evidence) {
	left, leftEv := c.truth(st, lhs)
	if left == decisive {
		return decisive, leftEv
	}

	right, rightEv := c.truth(st, rhs)
	if right == decisive {
		// Dropping the whole condition could also drop a call or a panic
		// that still occurs on the way to this operand.
		if left == triUnknown && c.q.stableValue(lhs) == nil {
			return triUnknown, nil
		}

		return decisive, rightEv
	}

	other := triTrue
	if decisive == triTrue {
		other = triFalse
	}

	if left != other || right != other {
		return triUnknown, nil
	}

	return other, jointEvidence(leftEv, rightEv)
}

func jointEvidence(left, right *evidence) *evidence {
	if left == nil {
		return right
	}

	if right == nil || *left == *right {
		return left
	}

	if left.callers != "" && left.callers == right.callers {
		return &evidence{callers: left.callers, text: left.text + " && " + right.text}
	}

	if right.callers != "" {
		return right
	}

	return left
}

func (c conditionEval) truthCompare(
	st state,
	lhs, rhs ast.Expr,
	wantEq bool,
) (triState, *evidence) {
	if sym, val, ok := c.q.symbolScalar(lhs, rhs); ok {
		return truthSymbolScalar(st, sym, val, wantEq)
	}

	if sym, val, ok := c.q.symbolScalar(rhs, lhs); ok {
		return truthSymbolScalar(st, sym, val, wantEq)
	}

	if ls, ok := c.q.scalarOf(lhs); ok {
		if rs, ok := c.q.scalarOf(rhs); ok {
			equal := ls == rs
			if wantEq == equal {
				return triTrue, nil
			}

			return triFalse, nil
		}
	}

	return triUnknown, nil
}

func (c conditionEval) truthOrderedCompare(
	st state,
	lhs, rhs ast.Expr,
	op token.Token,
) (triState, *evidence) {
	sym, val, ok := c.q.symbolScalar(lhs, rhs)
	if ok {
		return truthSymbolOrdered(st, sym, val, op)
	}

	sym, val, ok = c.q.symbolScalar(rhs, lhs)
	if !ok {
		return triUnknown, nil
	}

	return truthSymbolOrdered(st, sym, val, astutil.ReverseOrderedOp(op))
}

func truthSymbolScalar(
	st state,
	sym symbol,
	value Scalar,
	wantEq bool,
) (triState, *evidence) {
	f, ok := st.facts[sym.key]
	if !ok {
		return triUnknown, nil
	}

	if f.exact != nil {
		return triWhy(wantEq == (f.exact.value == value), f.exact.why)
	}

	if ev, ok := f.not[value.key()]; ok {
		return triWhy(!wantEq, ev)
	}

	return triUnknown, nil
}

func truthSymbolOrdered(
	st state,
	sym symbol,
	value Scalar,
	op token.Token,
) (triState, *evidence) {
	f := st.facts[sym.key]
	if f.exact != nil {
		if result := scalarOrder(f.exact.value, value); result != anyOrder {
			return triWhy(result&comparisons[op] != 0, f.exact.why)
		}
	}

	limit, ok := scalarIntValue(value)
	if !ok || !isLenSymbol(sym) {
		return triUnknown, nil
	}

	if tri, ok := lenTruthFromLowerBound(limit, op); ok {
		return tri, nil
	}

	return truthFromNonZeroLenFact(f, limit, op)
}
