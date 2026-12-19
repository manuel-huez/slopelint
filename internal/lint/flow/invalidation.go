package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

// invalidator drops facts that writes and calls may change. Calls also apply
// the contracts their summaries always guarantee.
type invalidator struct {
	q       *exprQuery
	calls   *callFacts
	budget  stateBudget
	callers *callerFacts
}

func (inv invalidator) invalidateLHS(st *state, lhs ast.Expr) {
	writes := newWriteScan(inv.q)
	writes.lhs(lhs)
	writes.invalidate(st)
}

func (s *state) invalidatePrefix(prefix string) {
	for key := range s.facts {
		if isSameOrChild(key, prefix) {
			delete(s.facts, key)
		}
	}

	removeAliasPrefix(s, prefix)
	removeBindingsForPrefix(s, prefix)
}

func (s *state) invalidateRoots(roots map[string]struct{}) {
	if len(roots) == 0 {
		return
	}

	invalidate := func(key string) {
		root, _, _ := strings.Cut(key, "|")
		if _, ok := roots[root]; ok {
			s.invalidatePrefix(root)
		}
	}

	for key := range s.facts {
		invalidate(key)
	}

	// A copy or a saved predicate can link values before either one
	// has a known value. A later test must not restore the old link.
	for key := range s.aliases {
		invalidate(key)
	}

	for key, binding := range s.bindings {
		invalidate(key)

		for _, root := range binding.roots {
			invalidate(root)
		}
	}
}

func wipeFacts(states []state) []state {
	out := make([]state, len(states))
	for i := range out {
		out[i] = newState()
		out[i].order = states[i].order
	}

	return out
}

func (inv invalidator) forExprSideEffects(states []state, expr ast.Expr) []state {
	out := make([]state, 0, len(states))
	for _, st := range states {
		out = append(out, inv.forExprSideEffectsOne(st, expr))
	}

	return inv.budget.normalize(out)
}

func (inv invalidator) forExprSideEffectsOne(st state, expr ast.Expr) state {
	out := st.clone()

	var visit func(ast.Node) bool

	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				inv.q.writesOf(n).invalidate(&out)
			}
		case *ast.BinaryExpr:
			// A short-circuited call guarantees no postconditions.
			if n.Op == token.LAND || n.Op == token.LOR {
				inv.q.writesOf(n).invalidate(&out)
				return false
			}
		case *ast.CallExpr:
			// Constant calls such as unsafe.Sizeof do not evaluate
			// their operands, even if an operand contains a call.
			if inv.q.info.Types[n].Value != nil {
				return false
			}

			// Argument and receiver calls run before the outer function
			// can establish any postconditions.
			ast.Inspect(n.Fun, visit)

			for _, arg := range n.Args {
				ast.Inspect(arg, visit)
			}

			out = inv.forCallOne(out, n)

			return false
		}

		// Taking an address can let a later call write the value without
		// naming it, including a call through a bound method.
		if x := inv.q.addressed(n); x != nil {
			for root := range inv.q.rootsInExpr(x) {
				out.invalidatePrefix(root)
			}
		}

		return true
	}
	ast.Inspect(expr, visit)

	return out
}

func (inv invalidator) forCallOne(st state, call *ast.CallExpr) state {
	if inv.callers != nil {
		inv.callers.observe(st, call)
	}

	writes := newWriteScan(inv.q)
	writes.call(call)
	writes.invalidate(&st)

	next, ok := inv.calls.applyAlways(st, call)
	if !ok {
		return newState()
	}

	return next
}

// addressed includes the implicit &v in a selection v.method when method
// takes a pointer receiver. The selection can outlive the statement.
func (q *exprQuery) addressed(n ast.Node) ast.Expr {
	switch e := n.(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return e.X
		}
	case *ast.SelectorExpr:
		if takesReceiverAddress(q.info.Selections[e]) {
			return e.X
		}
	}

	return nil
}

func takesReceiverAddress(sel *types.Selection) bool {
	if sel == nil || sel.Kind() != types.MethodVal {
		return false
	}

	fn := sel.Obj().(*types.Func)
	_, pointer := types.Unalias(fn.Signature().Recv().Type()).(*types.Pointer)
	_, viaPointer := types.Unalias(sel.Recv()).(*types.Pointer)

	return pointer && !viaPointer
}
