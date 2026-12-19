package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

func (w *pathWalker) checkGuard(states []state, guard *ast.IfStmt, block []ast.Stmt, i int) {
	if guard.Init != nil || len(guard.Body.List) != 1 {
		return
	}

	test := w.q.stableValue(guard.Cond)

	var taken, skipped []state

	if test != nil {
		if known, _ := w.cond.truthAcross(states, guard.Cond); known != triUnknown {
			// An impossible or guaranteed branch belongs to redundant_condition.
			return
		}

		taken, skipped = w.budget.split(states, test, assumption{})
		if len(taken) == 0 || len(skipped) == 0 {
			return
		}
	}

	switch action := guard.Body.List[0].(type) {
	case *ast.ReturnStmt:
		if test != nil {
			w.checkReturns(taken, guard, action, otherReturn(guard, block[i+1:]))
		}
	case *ast.AssignStmt:
		if i > 0 && guard.Else == nil {
			w.checkAssignment(states, taken, skipped, guard, action, block[i-1])
		}
	}
}

// Removing a guard changes only the paths where it fires. Evaluate both
// returns on those paths, including the normally skipped return. Neither
// expression may have effects or panic.
func (w *pathWalker) checkReturns(taken []state, guard *ast.IfStmt, early, next *ast.ReturnStmt) {
	if next == nil || len(early.Results) == 0 || len(early.Results) != len(next.Results) ||
		w.q.render(early) == w.q.render(next) {
		// Identical returns belong to control_flow_merge.
		return
	}

	equivalent := true

	for i, expr := range early.Results {
		typ := w.q.info.TypeOf(expr)

		fallback := next.Results[i]

		x, y := w.q.stableValue(expr), w.q.stableValue(fallback)
		if x == nil || y == nil || !types.Identical(typ, w.q.info.TypeOf(fallback)) {
			return
		}

		w.inv.callers.includePaths(fallback, taken)

		if !w.equalResults(taken, typ, x, y) {
			equivalent = false
		}
	}

	if !equivalent {
		return
	}

	// Do not also recommend simplifying the later return using the guard
	// that this diagnostic asks the reader to remove.
	w.covered[guard.Cond] = true
	for _, expr := range next.Results {
		w.covered[expr] = true
	}

	w.arms.Record(guard.Cond, guard.If, "redundant_guard", false)
	w.report(guard.If, "redundant_guard", fmt.Sprintf(
		"when %q holds, %q already gives the same result as %q",
		w.q.render(guard.Cond), w.q.render(next), w.q.render(early),
	))
}

func otherReturn(guard *ast.IfStmt, tail []ast.Stmt) *ast.ReturnStmt {
	if guard.Else != nil {
		block, ok := guard.Else.(*ast.BlockStmt)
		if !ok || len(block.List) != 1 {
			return nil
		}

		tail = block.List
	}

	if len(tail) == 0 {
		return nil
	}

	next, _ := tail[0].(*ast.ReturnStmt)

	return next
}

func (w *pathWalker) equalResults(states []state, typ types.Type, x, y *term) bool {
	if isBoolType(typ) {
		yes, no := w.budget.split(states, x, assumption{})
		_, lost := w.budget.split(yes, y, assumption{})
		gained, _ := w.budget.split(no, y, assumption{})

		return len(lost) == 0 && len(gained) == 0
	}

	if !orderedBasic(typ) {
		if x == y && (x.op == token.IDENT || x.scalar == nilScalar) {
			return true
		}

		x, y = w.q.pure.clockPair(x, y)
		for _, st := range states {
			if !st.order.exactOnTie(x, y) {
				return false
			}
		}
	}

	for _, st := range states {
		if possible, _ := st.order.possible(x, y); possible != same {
			return false
		}
	}

	return true
}

// A fresh local copy cannot yet be aliased. The only paths that change
// when we drop a test are those where the assignment would start running.
// The old and new values must be identical there, not merely compare as
// the same instant or yield the same result from a user-defined method.
func (w *pathWalker) checkAssignment(
	states, taken, skipped []state, guard *ast.IfStmt, assign *ast.AssignStmt, previous ast.Stmt,
) {
	if assign.Tok != token.ASSIGN || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return
	}

	lhs, rhs := assign.Lhs[0], assign.Rhs[0]

	typ := w.q.info.TypeOf(lhs)
	if !types.Identical(typ, w.q.info.TypeOf(rhs)) {
		return
	}

	old := w.q.initialCopy(previous, lhs)

	value := w.q.stableValue(rhs)
	if old == nil || value == nil {
		return
	}

	if taken == nil {
		w.checkAssignmentClause(states, guard.Cond, assign, old, value)
		return
	}

	w.inv.callers.includePaths(rhs, skipped)

	switch {
	case w.equalResults(taken, typ, old, value):
		w.arms.Record(guard.Cond, guard.If, "redundant_guard", false)
		w.report(guard.If, "redundant_guard", fmt.Sprintf(
			"when %q holds, %q leaves the local copy unchanged",
			w.q.render(guard.Cond), w.q.render(assign),
		))
	case w.equalResults(skipped, typ, old, value):
		w.report(guard.If, "redundant_guard", fmt.Sprintf(
			"%q can run unconditionally; when %q fails, the local copy already has that value",
			w.q.render(assign), w.q.render(guard.Cond),
		))
	default:
		w.checkAssignmentClause(states, guard.Cond, assign, old, value)
		return
	}

	w.covered[guard.Cond] = true
}

func (q *exprQuery) initialCopy(previous ast.Stmt, lhs ast.Expr) *term {
	init, ok := previous.(*ast.AssignStmt)
	if !ok || init.Tok != token.DEFINE || len(init.Lhs) != 1 || len(init.Rhs) != 1 {
		return nil
	}

	id, ok := init.Lhs[0].(*ast.Ident)
	if !ok || q.info.Defs[id] == nil {
		return nil
	}

	field, _ := ast.Unparen(lhs).(*ast.SelectorExpr)
	if field != nil {
		lhs = field.X
	}

	root, ok := ast.Unparen(lhs).(*ast.Ident)
	if !ok || q.info.Uses[root] != q.info.Defs[id] {
		return nil
	}

	base := q.stableValue(init.Rhs[0])
	if field != nil {
		return q.pure.fieldValue(base, q.info.Selections[field])
	}

	return base
}

func (w *pathWalker) checkAssignmentClause(
	states []state, cond ast.Expr, assign *ast.AssignStmt, old, value *term,
) {
	and, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok || and.Op != token.LAND {
		return
	}

	for _, omitLeft := range []bool{false, true} {
		keep, omit := and.X, and.Y
		if omitLeft {
			keep, omit = omit, keep
		}

		x, y := w.q.stableValue(keep), w.q.stableValue(omit)
		if y == nil {
			continue
		}

		active := states
		if x != nil {
			active, _ = w.budget.split(states, x, assumption{})
		} else if omitLeft || w.q.referencesCopy(keep, assign.Lhs[0]) {
			// The first operand still runs on exactly the original paths.
			// If we cannot expand it, prove the edit for either outcome
			// and require that it cannot access the fresh copy.
			continue
		}

		_, extra := w.budget.split(active, y, assumption{})
		if len(extra) > 0 && w.equalResults(extra, w.q.info.TypeOf(assign.Lhs[0]), old, value) {
			w.inv.callers.includePaths(assign.Rhs[0], extra)

			if omitLeft {
				w.inv.callers.includePaths(keep, states)
			}

			w.reportRedundantSubexpr(omit, fmt.Sprintf(
				"when %q holds and this test fails, %q leaves the local copy unchanged",
				w.q.render(keep), w.q.render(assign),
			), nil)
			w.covered[cond] = true

			return
		}
	}
}

func (q *exprQuery) referencesCopy(expr, lhs ast.Expr) bool {
	sym, ok := q.symbolOf(lhs)
	if !ok {
		return true
	}

	for n := range ast.Preorder(expr) {
		if id, ok := n.(*ast.Ident); ok {
			if ref, ok := q.symbolOf(id); ok && ref.root == sym.root {
				return true
			}
		}
	}

	return false
}
