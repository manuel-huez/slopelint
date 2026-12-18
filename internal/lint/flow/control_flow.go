package flow

import (
	"fmt"
	"go/ast"
)

func (w *pathWalker) execIfStmt(stmt *ast.IfStmt, states []state) flowResult {
	states = w.execOptionalStmt(stmt.Init, states)
	if len(states) == 0 {
		return flowResult{}
	}

	paths := w.condition(states, stmt.Cond)
	thenRes := w.execBlock(stmt.Body.List, paths.yes)

	var elseRes flowResult
	if stmt.Else != nil {
		elseRes = w.execElse(stmt.Else, paths.no)
	} else {
		elseRes = flowResult{next: paths.no}
	}

	return flowResult{
		next:         w.budget.normalize(append(thenRes.next, elseRes.next...)),
		breaks:       w.budget.normalize(append(thenRes.breaks, elseRes.breaks...)),
		continues:    w.budget.normalize(append(thenRes.continues, elseRes.continues...)),
		fallthroughs: w.budget.normalize(append(thenRes.fallthroughs, elseRes.fallthroughs...)),
		labeledBreaks: w.budget.normalizeLabeled(
			mergeLabeledStates(thenRes.labeledBreaks, elseRes.labeledBreaks),
		),
		labeledContinues: w.budget.normalizeLabeled(
			mergeLabeledStates(thenRes.labeledContinues, elseRes.labeledContinues),
		),
		returns: append(thenRes.returns, elseRes.returns...),
	}
}

func (w *pathWalker) execElse(stmt ast.Stmt, states []state) flowResult {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return w.execBlock(s.List, states)
	case *ast.IfStmt:
		return w.execIfStmt(s, states)
	default:
		return w.execStmt(stmt, states)
	}
}

func (w *pathWalker) execForStmt(stmt *ast.ForStmt, label string, states []state) flowResult {
	states = w.execOptionalStmt(stmt.Init, states)
	if len(states) == 0 {
		return flowResult{}
	}

	enterStates := states
	exitStates := []state(nil)
	writes := loopInvalidations(w.q, stmt.Body.List, stmt.Post)

	if stmt.Cond != nil {
		// The next iteration sees writes by the condition itself, too.
		writes.scan(stmt.Cond)
		head := w.budget.normalize(writes.apply(states))

		paths := w.condition(head, stmt.Cond)
		if writes.hasWrites() {
			paths = w.cond.partition(states, stmt.Cond, nil)
		}

		enterStates, exitStates = paths.yes, paths.no
	}

	bodyRes := w.execBlock(stmt.Body.List, w.budget.normalize(writes.apply(enterStates)))

	iterStates := w.budget.normalize(append(bodyRes.next, bodyRes.continues...))
	iterStates = append(iterStates, consumeLabeledStates(bodyRes.labeledContinues, label)...)
	iterStates = w.budget.normalize(iterStates)

	if stmt.Post != nil {
		iterStates = w.execStmt(stmt.Post, iterStates).next
	}

	// The loop may execute multiple times. Preserve precision inside one iteration,
	// then widen when approximating the state after additional iterations.
	var afterLoop []state

	afterLoop = append(afterLoop, exitStates...)
	afterLoop = append(afterLoop, bodyRes.breaks...)
	afterLoop = append(afterLoop, consumeLabeledStates(bodyRes.labeledBreaks, label)...)

	if stmt.Cond != nil && len(iterStates) != 0 {
		// Only immutable facts from before the loop hold on every visit.
		widened := wipeFacts(states)
		afterLoop = append(afterLoop, w.cond.partition(widened, stmt.Cond, nil).no...)
	}

	return flowResult{
		next:             w.budget.normalize(afterLoop),
		labeledBreaks:    w.budget.normalizeLabeled(bodyRes.labeledBreaks),
		labeledContinues: w.budget.normalizeLabeled(bodyRes.labeledContinues),
		returns:          bodyRes.returns,
	}
}

func (w *pathWalker) execOptionalStmt(stmt ast.Stmt, states []state) []state {
	if stmt != nil {
		states = w.execStmt(stmt, states).next
	}

	return w.budget.normalize(states)
}

func (w *pathWalker) execRangeStmt(
	stmt *ast.RangeStmt,
	label string,
	states []state,
) flowResult {
	states = w.inv.forExprSideEffects(states, stmt.X)
	if w.emptyRange(states, stmt.X) {
		return flowResult{next: states}
	}

	iterator := newWriteScan(w.q)
	iterator.iterator(stmt.X)
	states = iterator.apply(states)
	writes := loopInvalidations(w.q, stmt.Body.List, nil)
	enterStates := w.budget.normalize(writes.apply(states))

	bodyStart := w.q.writesTo(stmt.Key, stmt.Value).apply(enterStates)

	bodyRes := w.execBlock(stmt.Body.List, bodyStart)
	iterStates := w.budget.normalize(append(bodyRes.next, bodyRes.continues...))
	iterStates = append(iterStates, consumeLabeledStates(bodyRes.labeledContinues, label)...)
	iterStates = w.budget.normalize(writes.apply(iterStates))

	// A range loop may execute zero times, so the incoming state is always an exit state.
	out := append([]state{}, states...)
	out = append(out, bodyRes.breaks...)
	out = append(out, consumeLabeledStates(bodyRes.labeledBreaks, label)...)
	out = append(out, iterStates...)

	result := flowResult{
		next:             w.budget.normalize(out),
		labeledBreaks:    w.budget.normalizeLabeled(bodyRes.labeledBreaks),
		labeledContinues: w.budget.normalizeLabeled(bodyRes.labeledContinues),
		returns:          bodyRes.returns,
	}

	iterator.afterYield(&result)

	return result
}

func (w *pathWalker) execSwitchStmt(
	stmt *ast.SwitchStmt,
	label string,
	states []state,
) flowResult {
	states = w.execOptionalStmt(stmt.Init, states)
	if len(states) == 0 {
		return flowResult{}
	}

	matches, remaining := w.cond.matchCases(stmt, states)

	var (
		acc     clauseFlow
		carried []state
	)

	for i, raw := range stmt.Body.List {
		clause := raw.(*ast.CaseClause)
		match := matches[i]

		if len(carried) == 0 && len(match.states) == 0 && len(clause.List) > 0 {
			if match.skipped {
				w.report(clause.Case, "unreachable_case", fmt.Sprintf(
					"switch case %q is unreachable here; previous cases already cover all reachable values",
					w.q.renderCaseClauseHeader(clause),
				))
			} else if !match.effects {
				w.reportCase(clause, match.why)
			}

			continue
		}

		caseStates := w.budget.normalize(append(match.states, carried...))
		caseRes := w.execBlock(clause.Body, caseStates)
		acc.add(label, caseRes)
		carried = w.budget.normalize(caseRes.fallthroughs)
	}

	acc.addNext(remaining)

	return acc.result(w.budget)
}

func (w *pathWalker) execTypeSwitchStmt(
	stmt *ast.TypeSwitchStmt,
	label string,
	states []state,
) flowResult {
	if stmt.Init != nil {
		states = w.execStmt(stmt.Init, states).next
	}

	if stmt.Assign != nil {
		states = w.execStmt(stmt.Assign, states).next
	}

	states = w.budget.normalize(states)
	if len(states) == 0 {
		return flowResult{}
	}

	var acc clauseFlow

	defaultSeen := false

	for _, raw := range stmt.Body.List {
		clause := raw.(*ast.CaseClause)
		if len(clause.List) == 0 {
			defaultSeen = true
		}

		caseRes := w.execBlock(clause.Body, states)
		acc.add(label, caseRes)
	}

	if !defaultSeen {
		acc.addNext(states)
	}

	return acc.result(w.budget)
}

func (w *pathWalker) execSelectStmt(
	stmt *ast.SelectStmt,
	label string,
	states []state,
) flowResult {
	states = w.budget.normalize(states)
	if len(states) == 0 {
		return flowResult{}
	}

	// Go evaluates every channel and send value before choosing a case.
	// Only a selected receive evaluates its assignment destinations.
	for _, raw := range stmt.Body.List {
		switch comm := raw.(*ast.CommClause).Comm.(type) {
		case *ast.SendStmt:
			states = w.execSendStmt(comm, states)
		case *ast.ExprStmt:
			states = w.inv.forExprSideEffects(states, comm.X)
		case *ast.AssignStmt:
			states = w.inv.forExprSideEffects(states, comm.Rhs[0])
		}
	}

	var acc clauseFlow

	for _, raw := range stmt.Body.List {
		clause := raw.(*ast.CommClause)
		clauseStates := states

		if recv, ok := clause.Comm.(*ast.AssignStmt); ok {
			clauseStates = w.q.writesTo(recv.Lhs...).apply(states)
		}

		caseRes := w.execBlock(clause.Body, clauseStates)
		acc.add(label, caseRes)
	}

	return acc.result(w.budget)
}
