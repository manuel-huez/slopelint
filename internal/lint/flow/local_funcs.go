package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
)

// localFuncLitIndex maps function variables to the one literal they ever hold.
// A variable assigned anything else, or two different literals, is ambiguous
// and stays out of the map.
type localFuncLitIndex struct {
	info      *types.Info
	lits      map[types.Object]*ast.FuncLit
	ambiguous map[types.Object]struct{}
}

func collectLocalFuncLits(files []*ast.File, info *types.Info) map[types.Object]*ast.FuncLit {
	index := localFuncLitIndex{
		info:      info,
		lits:      make(map[types.Object]*ast.FuncLit),
		ambiguous: make(map[types.Object]struct{}),
	}

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				index.recordPairs(n.Lhs, n.Rhs)
			case *ast.ValueSpec:
				names := make([]ast.Expr, 0, len(n.Names))
				for _, name := range n.Names {
					names = append(names, name)
				}

				index.recordPairs(names, n.Values)
			}

			return true
		})
	}

	return index.lits
}

func (index localFuncLitIndex) recordPairs(lhs []ast.Expr, rhs []ast.Expr) {
	if len(lhs) != len(rhs) {
		return
	}

	for idx := range lhs {
		index.record(lhs[idx], rhs[idx])
	}
}

func (index localFuncLitIndex) record(lhs ast.Expr, rhs ast.Expr) {
	name, ok := ast.Unparen(lhs).(*ast.Ident)
	if !ok {
		return
	}

	obj, ok := index.info.ObjectOf(name).(*types.Var)
	if !ok {
		return
	}

	if _, ok := types.Unalias(obj.Type()).Underlying().(*types.Signature); !ok {
		return
	}

	if _, ok := index.ambiguous[obj]; ok {
		return
	}

	lit, ok := ast.Unparen(rhs).(*ast.FuncLit)
	if prev, seen := index.lits[obj]; !ok || (seen && prev != lit) {
		index.ambiguous[obj] = struct{}{}
		delete(index.lits, obj)

		return
	}

	index.lits[obj] = lit
}

func (q *exprQuery) localFuncLitForExpr(expr ast.Expr) (*ast.FuncLit, bool) {
	ident, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return nil, false
	}

	lit, ok := q.localFuncLits[q.info.ObjectOf(ident)]

	return lit, ok
}

// collectStoredLitWrites returns the variables that function literals write,
// except literals called where they are written. A stored literal can run in
// any later call.
func collectStoredLitWrites(files []*ast.File, q *exprQuery) map[string]struct{} {
	called := make(map[*ast.FuncLit]struct{})
	out := make(map[string]struct{})

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if lit, ok := ast.Unparen(n.Fun).(*ast.FuncLit); ok {
					called[lit] = struct{}{}
				}
			case *ast.FuncLit:
				if _, ok := called[n]; !ok {
					q.addLitWrites(out, n)
				}
			}

			return true
		})
	}

	return out
}

func (q *exprQuery) addLitWrites(out map[string]struct{}, lit *ast.FuncLit) {
	add := func(lhs ast.Expr) {
		if sym, ok := q.symbolOf(lhs); ok {
			out[sym.root] = struct{}{}
			return
		}

		maps.Copy(out, q.rootsInExpr(lhs))
	}

	ast.Inspect(lit.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok != token.DEFINE {
				for _, lhs := range n.Lhs {
					add(lhs)
				}
			}
		case *ast.IncDecStmt:
			add(n.X)
		}

		return true
	})
}

// storedLitWritesFor returns what stored literals write, which call may
// change. Builtins run no literal.
func (q *exprQuery) storedLitWritesFor(call *ast.CallExpr) map[string]struct{} {
	if q.info.Types[call.Fun].IsBuiltin() {
		return nil
	}

	return q.storedLitWrites
}
