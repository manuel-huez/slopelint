package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

type reportFunc func(pos token.Pos, kind, msg string)

func discardFinding(token.Pos, string, string) {}

func (w pathWalker) condition(states []state, expr ast.Expr) conditionPaths {
	if w.q.pure == nil || w.covered[expr] || w.cond.decisions != nil {
		return w.cond.partition(states, expr, nil)
	}

	// A proof for the entire condition supersedes any simplifications
	// discovered while splitting its operands. Walk the condition once.
	report := w.report

	var parts bodyFindings

	w.report = parts.add
	paths := w.cond.partition(states, expr, w.checkJunction)
	w.report = report

	if paths.decided() {
		before := w.q.writesOf(expr).apply(states)
		if tri, why := w.cond.truthAcross(before, expr); tri != triUnknown {
			w.reportCondition(expr, tri == triTrue, why)
			return paths
		}
	}

	// Keep every effect of the condition. Only the successor changes.
	if proof := w.arms[expr]; proof.Callee != "" {
		msg := fmt.Sprintf(
			"for every caller of %s, condition %q evaluates to %t if reached. Keep any effects of evaluating it",
			proof.Callee,
			w.q.render(expr),
			proof.Keep,
		)
		w.report(expr.Pos(), proof.Kind, msg)

		if proof.Keep {
			paths.no = nil
		} else {
			paths.yes = nil
		}

		return paths
	}

	for _, part := range parts {
		report(part.pos, part.kind, part.msg)
	}

	return paths
}

// A returned or assigned expression may itself contain a short circuit.
// Only evaluate pure expressions here, before applying their effects.
func (w *pathWalker) checkBooleanValue(states []state, expr ast.Expr) {
	binary, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if ok && (binary.Op == token.LAND || binary.Op == token.LOR) && !w.covered[expr] &&
		w.q.stableValue(expr) != nil {
		w.cond.partition(states, expr, w.checkJunction)
	}
}

func (w *pathWalker) checkJunction(
	states []state,
	e *ast.BinaryExpr,
	left, right conditionPaths,
) bool {
	changed := left.simplified || right.simplified
	op := e.Op.String()

	if left.needsReport() {
		if tri, why := w.cond.truthAcross(states, e.X); tri != triUnknown && why != nil {
			w.reportRedundantSubexpr(e.X, "left side of "+op+" is always "+truthText(tri), why)

			changed = true
		}
	}

	if right.needsReport() {
		if tri, why := w.cond.truthAcross(left.reachingRight(e.Op), e.Y); tri != triUnknown {
			headline := fmt.Sprintf(
				"right side of %s is always %s after the left side",
				op,
				truthText(tri),
			)
			w.reportRedundantSubexpr(e.Y, headline, why)

			changed = true
		}
	}

	// A nested simplification can rely on the left side. Removing it too
	// could erase both tests in p && (q && p).
	if !changed && !left.decided() && !right.decided() && w.leftImplied(states, e) {
		skipped := left.yes
		if e.Op == token.LAND {
			skipped = left.no
		}

		w.inv.callers.includePaths(e.Y, skipped)
		w.reportRedundantSubexpr(e.X,
			fmt.Sprintf("left side of %s adds nothing to %q", op, w.q.render(e.Y)), nil)

		return true
	}

	return changed
}

func truthText(t triState) string {
	if t == triTrue {
		return boolTrueText
	}

	return boolFalseText
}

// For A && B, removing A only changes the result if B && !A can hold.
// For A || B, look for !B && A. Both operands must be safe to evaluate
// even when the original expression short-circuits.
func (w *pathWalker) leftImplied(states []state, expr *ast.BinaryExpr) bool {
	test := w.q.stableValue(expr)
	if test == nil || test.op != expr.Op {
		return false
	}

	yes, no := w.budget.split(states, test.y, assumption{})
	if expr.Op == token.LAND {
		_, changed := w.budget.split(yes, test.x, assumption{})
		return len(yes) > 0 && len(changed) == 0
	}

	changed, _ := w.budget.split(no, test.x, assumption{})

	return len(no) > 0 && len(changed) == 0
}

func (w *pathWalker) reportCondition(expr ast.Expr, alwaysTrue bool, because *evidence) {
	msg := fmt.Sprintf(
		"condition %q is always %s here",
		w.q.render(expr),
		map[bool]string{true: boolTrueText, false: boolFalseText}[alwaysTrue],
	)
	if because != nil {
		msg += "; " + w.q.becauseText(*because)
	}

	w.arms.Record(expr, expr.Pos(), "redundant_condition", alwaysTrue)
	w.report(expr.Pos(), "redundant_condition", msg)
}

func (w *pathWalker) reportCase(clause *ast.CaseClause, because *evidence) {
	msg := fmt.Sprintf("switch case %q can never match here", w.q.renderCaseClauseHeader(clause))
	if because != nil {
		msg += "; " + w.q.becauseText(*because)
	}

	w.report(clause.Case, "unreachable_case", msg)
}

func (w *pathWalker) reportRedundantSubexpr(expr ast.Expr, headline string, because *evidence) {
	msg := fmt.Sprintf("%s: %q", headline, w.q.render(expr))
	if because != nil {
		msg += "; " + w.q.becauseText(*because)
	}

	w.report(expr.Pos(), "redundant_subexpression", msg)
}

func relationText(sym symbol, op string, value Scalar) string {
	return fmt.Sprintf("%s %s %s", sym.name, op, value.String())
}

// A slice's length belongs to the copied value. The size of an aliased
// map can change, and an empty channel can still receive a value.
func (w *pathWalker) emptyRange(states []state, expr ast.Expr) bool {
	sym, ok := w.q.symbolOf(expr)
	if !ok {
		return false
	}

	if _, slice := sym.typ.Underlying().(*types.Slice); !slice || w.q.stableValue(expr) == nil {
		return false
	}

	length := lenSymbolForBase(sym)

	truth, why := truthAcrossStates(states, func(st state) (triState, *evidence) {
		return truthSymbolScalar(st, length, zeroScalar, true)
	})
	if truth != triTrue || why == nil {
		return false
	}

	w.report(expr.Pos(), "unreachable_range", fmt.Sprintf(
		"range over %q never runs; %s", sym.name, w.q.becauseText(*why),
	))

	return true
}

func (w *pathWalker) reportTestGuard(
	expr ast.Expr,
	target *callerTarget,
	example string,
	production, test triState,
) {
	pos := expr.Pos()

	var text string

	if e, ok := expr.(*ast.BinaryExpr); ok && w.q.caseTests[e.Y] == e {
		pos = e.Y.Pos()
		text = w.q.render(e.X) + " == " + w.q.render(e.Y)
	} else {
		text = w.q.render(expr)
	}

	excluded := observe.ExcludedBy(target.body, w.q.fset, func(e ast.Expr) (bool, bool) {
		return production == triTrue, e == expr
	})

	w.report(pos, "test_only_guard", fmt.Sprintf(
		"when reached in %s, %q is %s for production calls and %s for a call in %s",
		target.name,
		text,
		truthText(production),
		truthText(test),
		example,
	)+excluded.Message(" for production calls"))
}
