package structure

import (
	"fmt"
	"go/ast"
)

const (
	complexitySimplificationMinScore = 3
)

// simplificationScore counts behavior-preserving simplification points over
// the whole body, with the same checks the scan reports one by one.
func (l *Runner) simplificationScore(body *ast.BlockStmt, ctx blockContext) (Finding, bool) {
	score := 0

	stmtWalker{
		atIndex: func(stmts []ast.Stmt, idx int, ctx blockContext) {
			for _, finding := range l.blockFindingsAt(stmts, idx, ctx) {
				score += finding.points
			}
		},
		atStmt: func(stmt ast.Stmt) {
			if ifStmt, ok := stmt.(*ast.IfStmt); ok {
				if _, ok := (branchRules{l.q}).identicalIf(ifStmt); ok {
					score++
				}
			}
		},
	}.walkList(body.List, ctx)

	if score < complexitySimplificationMinScore {
		return Finding{}, false
	}

	return Finding{
		Pos:  body.Lbrace,
		Kind: "complexity_simplification",
		Message: fmt.Sprintf(
			`function has %d behavior-preserving simplification points`,
			score,
		),
	}, true
}
