package flow

import (
	"go/ast"
	"go/types"
)

type prefixInvalidation uint8

const (
	invalidateDescendantsOnly prefixInvalidation = iota + 1
	invalidateFullPrefix
)

const (
	builtinCopy   = "copy"
	builtinClear  = "clear"
	builtinDelete = "delete"
	builtinAppend = "append"
	builtinClose  = "close"
)

type prefixInvalidations map[string]prefixInvalidation

// writeScan collects possible writes, including calls to stored closures.
type writeScan struct {
	q        *exprQuery
	out      prefixInvalidations
	captured map[string]struct{}
	seen     map[*ast.FuncLit]struct{}
}

func newWriteScan(q *exprQuery) *writeScan {
	return &writeScan{
		q:    q,
		out:  make(prefixInvalidations),
		seen: make(map[*ast.FuncLit]struct{}),
	}
}

func loopInvalidations(q *exprQuery, body []ast.Stmt, post ast.Stmt) *writeScan {
	writes := newWriteScan(q)

	for _, stmt := range body {
		writes.scan(stmt)
	}

	if post != nil {
		writes.scan(post)
	}

	return writes
}

// Conditions may short-circuit. Forget possible writes, but never apply
// postconditions of a call that might not execute.
func (q *exprQuery) writesOf(expr ast.Expr) *writeScan {
	if effects := q.effects[expr]; effects != nil {
		return effects
	}

	writes := newWriteScan(q)
	writes.scan(expr)

	if _, real := q.info.Types[expr]; real {
		q.effects[expr] = writes
	}

	return writes
}

func (w *writeScan) apply(states []state) []state {
	if len(states) == 0 || (len(w.out) == 0 && len(w.captured) == 0) {
		return states
	}

	out := make([]state, len(states))
	for i, st := range states {
		out[i] = st.clone()
		w.invalidate(&out[i])
	}

	return out
}

func (w *writeScan) invalidate(st *state) {
	st.invalidateRoots(w.captured)

	for prefix, mode := range w.out {
		if mode == invalidateFullPrefix {
			st.invalidatePrefix(prefix)
		} else {
			st.invalidateDescendants(prefix)
		}
	}
}

func (invalidations prefixInvalidations) addFull(prefix string) {
	if prefix == "" {
		return
	}

	invalidations[prefix] = invalidateFullPrefix
}

func (invalidations prefixInvalidations) addDescendants(prefix string) {
	if prefix == "" || invalidations[prefix] == invalidateFullPrefix {
		return
	}

	invalidations[prefix] = invalidateDescendantsOnly
}

func (w *writeScan) scan(node ast.Node) {
	ast.Inspect(node, func(n ast.Node) bool {
		if x := w.q.addressed(n); x != nil {
			for root := range w.q.rootsInExpr(x) {
				w.out.addFull(root)
			}
		}

		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				w.lhs(lhs)
			}
		case *ast.IncDecStmt:
			w.lhs(n.X)
		case *ast.RangeStmt:
			if n.Key != nil {
				w.lhs(n.Key)
			}

			if n.Value != nil {
				w.lhs(n.Value)
			}
		case *ast.CallExpr:
			w.call(n)
		}

		return true
	})
}

func (w *writeScan) call(call *ast.CallExpr) {
	tv := w.q.info.Types[call.Fun]
	if tv.IsType() || (tv.IsBuiltin() && !isMutatingBuiltinCall(w.q.info, call)) {
		return
	}

	if !tv.IsBuiltin() {
		w.captured = w.q.indirectWrites
	}

	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		w.funcLit(lit)
	} else if lit, ok := w.q.localFuncLitForExpr(call.Fun); ok {
		w.funcLit(lit)
	}

	if recv, ok := pointerMethodReceiver(w.q.info, call); ok {
		w.addDescendants(recv)
	}

	w.callArgs(call.Args)

	if isMutatingBuiltinCall(w.q.info, call) {
		for _, arg := range call.Args {
			w.addDescendants(arg)
		}
	}
}

func (w *writeScan) callArgs(args []ast.Expr) {
	for _, arg := range args {
		if lit, ok := ast.Unparen(arg).(*ast.FuncLit); ok {
			w.funcLit(lit)
			continue
		}

		if lit, ok := w.q.localFuncLitForExpr(arg); ok {
			w.funcLit(lit)
			continue
		}

		tv, ok := w.q.info.Types[arg]
		if ok && isPointerLike(tv.Type) {
			w.addDescendants(arg)
		}
	}
}

func (w *writeScan) addDescendants(expr ast.Expr) {
	for root := range w.q.rootsInExpr(expr) {
		w.out.addDescendants(root)
	}
}

func (w *writeScan) funcLit(lit *ast.FuncLit) {
	if _, ok := w.seen[lit]; ok {
		return
	}

	w.seen[lit] = struct{}{}

	for _, stmt := range lit.Body.List {
		w.scan(stmt)
	}
}

func (w *writeScan) lhs(lhs ast.Expr) {
	if w.q.indirectTarget(lhs) {
		w.captured = w.q.indirectWrites
	}

	if sym, ok := w.q.symbolOf(lhs); ok {
		w.out.addFull(sym.key)

		return
	}

	for root := range w.q.rootsInExpr(lhs) {
		w.out.addFull(root)
	}
}

func (q *exprQuery) indirectTarget(lhs ast.Expr) bool {
	switch e := ast.Unparen(lhs).(type) {
	case *ast.Ident:
		return false
	case *ast.SelectorExpr:
		sel := q.info.Selections[e]
		return sel != nil && (sel.Indirect() || q.indirectTarget(e.X))
	default:
		// A dereference or indexed store can use a retained address.
		return true
	}
}

// calledBuiltin returns the name of the builtin call calls, or "".
func calledBuiltin(info *types.Info, call *ast.CallExpr) string {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return ""
	}

	if _, ok := info.ObjectOf(id).(*types.Builtin); !ok {
		return ""
	}

	return id.Name
}

func isMutatingBuiltinCall(info *types.Info, call *ast.CallExpr) bool {
	switch calledBuiltin(info, call) {
	case builtinCopy, builtinClear, builtinDelete, builtinAppend, builtinClose:
		return true
	default:
		return false
	}
}
