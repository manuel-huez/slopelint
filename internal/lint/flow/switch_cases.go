package flow

import (
	"go/ast"
	"go/token"
)

type caseMatch struct {
	states  []state
	why     *evidence
	skipped bool
	effects bool
}

// Evaluate tests in order before analyzing the case bodies. The default
// clause receives the last unmatched states regardless of its position.
func (c conditionEval) matchCases(stmt *ast.SwitchStmt, remaining []state) ([]caseMatch, []state) {
	matches := make([]caseMatch, len(stmt.Body.List))
	tagChanged := false

	if stmt.Tag != nil {
		writes := c.q.writesOf(stmt.Tag)
		tagChanged = writes.hasWrites()
		remaining = writes.apply(remaining)
	}

	fallback := -1

	for i, raw := range stmt.Body.List {
		clause := raw.(*ast.CaseClause)
		if len(clause.List) == 0 {
			fallback = i
			continue
		}

		match := &matches[i]

		match.skipped = len(remaining) == 0
		for _, item := range clause.List {
			if len(remaining) == 0 {
				break
			}

			writes := c.q.writesOf(item)
			match.effects = match.effects || writes.hasWrites()
			tagChanged = tagChanged || match.effects

			// The tag was saved on entry. Comparing its source expression
			// again after a write could bind a different value.
			if stmt.Tag != nil && tagChanged {
				remaining = writes.apply(remaining)
				match.states = c.budget.normalize(append(match.states, remaining...))

				continue
			}

			remaining = match.partition(c, remaining, c.q.caseTest(stmt.Tag, item))
		}
	}

	if fallback >= 0 {
		matches[fallback].states = remaining
		remaining = nil
	}

	return matches, remaining
}

func (m *caseMatch) partition(c conditionEval, remaining []state, test ast.Expr) []state {
	paths := c.partition(remaining, test, nil)
	if len(paths.yes) == 0 && !m.effects {
		// A check can always fail and still block or panic while
		// evaluating its first operand.
		truth, why := c.truthAcross(remaining, test)

		m.effects = truth != triFalse
		if m.why == nil {
			m.why = why
		}
	}

	m.states = c.budget.normalize(append(m.states, paths.yes...))

	return paths.no
}

// Reuse the same comparison when the production and test walks visit a
// tagged case. Each source item belongs to exactly one switch.
func (q *exprQuery) caseTest(tag, item ast.Expr) ast.Expr {
	if tag == nil {
		return item
	}

	if q.caseTests == nil {
		q.caseTests = make(map[ast.Expr]*ast.BinaryExpr)
	}

	if q.caseTests[item] == nil {
		q.caseTests[item] = &ast.BinaryExpr{X: tag, Op: token.EQL, Y: item}
	}

	return q.caseTests[item]
}
