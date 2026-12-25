package structure

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// boolBranchAction is a branch that only returns or assigns a bool literal.
// target is empty for a return.
type boolBranchAction struct {
	value  bool
	target string
}

type boolRules struct {
	q *pkgQuery
}

func (r boolRules) boolChoiceIfAt(stmts []ast.Stmt, idx int) (Finding, bool) {
	stmt, ok := stmts[idx].(*ast.IfStmt)
	if !ok || stmt.Init != nil {
		return Finding{}, false
	}

	var other ast.Node

	var otherAction boolBranchAction

	if stmt.Else != nil {
		elseBlock, isBlock := stmt.Else.(*ast.BlockStmt)
		if !isBlock {
			return Finding{}, false
		}

		other = elseBlock
		otherAction, ok = r.branchAction(elseBlock.List)
	} else {
		other, otherAction, ok = r.returnAfterGuard(stmts, idx)
	}

	if !ok {
		return Finding{}, false
	}

	thenAction, ok := r.branchAction(stmt.Body.List)
	if !ok || thenAction.target != otherAction.target || !r.q.commentsMatch(stmt.Body, other) {
		return Finding{}, false
	}

	return r.ceremonyFinding(stmt, thenAction, otherAction)
}

// returnAfterGuard returns the bool return after the if at idx. An if that
// ends a run of guards returning the same literal, as in
// `if a { return false }; if b { return false }; return true`, has none:
// folding only the last guard into the return would read worse than the run.
func (r boolRules) returnAfterGuard(stmts []ast.Stmt, idx int) (ast.Node, boolBranchAction, bool) {
	if idx+1 >= len(stmts) {
		return nil, boolBranchAction{}, false
	}

	next, isReturn := stmts[idx+1].(*ast.ReturnStmt)
	if !isReturn {
		return nil, boolBranchAction{}, false
	}

	value, ok := singleBoolReturnValue(r.q.pkg.TypesInfo, next)
	if !ok || idx == 0 {
		return next, boolBranchAction{value: value}, ok
	}

	if prev, isIf := stmts[idx-1].(*ast.IfStmt); isIf && prev.Else == nil {
		prevAction, prevOK := r.branchAction(prev.Body.List)
		thisAction, thisOK := r.branchAction(stmts[idx].(*ast.IfStmt).Body.List)

		if prevOK && thisOK && prevAction == thisAction {
			return nil, boolBranchAction{}, false
		}
	}

	return next, boolBranchAction{value: value}, true
}

func (r boolRules) ceremonyFinding(
	stmt *ast.IfStmt,
	whenTrue boolBranchAction,
	whenFalse boolBranchAction,
) (Finding, bool) {
	prefix, verb := "return ", "returns"
	if whenTrue.target != "" {
		prefix, verb = whenTrue.target+" = ", "assigns"
	}

	var replacement string

	switch {
	case whenTrue.value && !whenFalse.value:
		replacement = prefix + r.q.render(stmt.Cond)
	case !whenTrue.value && whenFalse.value:
		replacement = prefix + "!(" + r.q.render(stmt.Cond) + ")"
	default:
		return Finding{}, false
	}

	return Finding{
		Pos:     stmt.If,
		Kind:    "boolean_ceremony",
		Message: fmt.Sprintf(`if %s boolean literals; replace with %q`, verb, replacement),
	}, true
}

func (r boolRules) branchAction(stmts []ast.Stmt) (boolBranchAction, bool) {
	if len(stmts) != 1 {
		return boolBranchAction{}, false
	}

	info := r.q.pkg.TypesInfo

	switch stmt := stmts[0].(type) {
	case *ast.ReturnStmt:
		value, ok := singleBoolReturnValue(info, stmt)

		return boolBranchAction{value: value}, ok
	case *ast.AssignStmt:
		if stmt.Tok != token.ASSIGN || len(stmt.Lhs) != 1 || len(stmt.Rhs) != 1 ||
			astutil.HasCall(stmt.Lhs[0]) {
			return boolBranchAction{}, false
		}

		value, ok := constBool(info, stmt.Rhs[0])

		return boolBranchAction{value: value, target: r.q.render(stmt.Lhs[0])}, ok
	default:
		return boolBranchAction{}, false
	}
}

func singleBoolReturnValue(info *types.Info, stmt *ast.ReturnStmt) (bool, bool) {
	if len(stmt.Results) != 1 {
		return false, false
	}

	return constBool(info, stmt.Results[0])
}
