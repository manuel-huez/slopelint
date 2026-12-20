package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// writeScan collects possible writes, including calls to stored closures.
type writeScan struct {
	q        *exprQuery
	out      map[string]bool
	seen     map[*ast.FuncLit]struct{}
	indirect bool
}

func newWriteScan(q *exprQuery) *writeScan {
	return &writeScan{
		q:    q,
		out:  make(map[string]bool),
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

func (w *writeScan) hasWrites() bool {
	return w.indirect || len(w.out) > 0
}

func (w *writeScan) apply(states []state) []state {
	if len(states) == 0 || !w.hasWrites() {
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
	// Storing through one pointer can change a field reached through a
	// different pointer. Preserve the pointer values, but never export
	// facts about their old contents or reapply a saved predicate.
	if w.indirect {
		// A slice or string passed by value keeps its own length. An
		// escaped header is still invalidated by its root below.
		maps.DeleteFunc(
			st.facts,
			func(key string, _ fact) bool {
				return strings.Contains(key, "|") && !w.q.copiedLengths[key]
			},
		)
		clear(st.aliases)
		clear(st.bindings)
		st.invalidateRoots(w.q.indirectWrites)
	}

	for prefix := range w.out {
		st.invalidatePrefix(prefix)
	}
}

func (w *writeScan) scan(node ast.Node) {
	ast.Inspect(node, func(n ast.Node) bool {
		if x := w.q.addressed(n); x != nil {
			for root := range w.q.rootsInExpr(x) {
				w.out[root] = true
			}
		}

		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.SendStmt:
			w.indirect = true
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				w.indirect = true
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				w.lhs(lhs)
			}
		case *ast.IncDecStmt:
			w.lhs(n.X)
		case *ast.RangeStmt:
			w.iterator(n.X)
			w.lhs(n.Key)
			w.lhs(n.Value)
		case *ast.CallExpr:
			w.call(n)
		}

		return true
	})
}

func (w *writeScan) call(call *ast.CallExpr) {
	if !astutil.CallMayWrite(w.q.info, call) {
		return
	}

	// Calls can reach a pointer through an interface, a closure or
	// retained state even when no pointer occurs in the argument list.
	w.indirect = true
	w.funcLit(call.Fun)

	for _, arg := range call.Args {
		w.funcLit(arg)
	}
}

func (w *writeScan) funcLit(expr ast.Expr) {
	lit, ok := ast.Unparen(expr).(*ast.FuncLit)
	if !ok {
		lit, ok = w.q.localFuncLitForExpr(expr)
		if !ok {
			return
		}
	}

	if _, ok := w.seen[lit]; ok {
		return
	}

	w.seen[lit] = struct{}{}

	for _, stmt := range lit.Body.List {
		w.scan(stmt)
	}
}

func (w *writeScan) lhs(lhs ast.Expr) {
	if lhs == nil {
		return
	}

	if w.q.indirectTarget(lhs) {
		w.indirect = true
	}

	if sym, ok := w.q.symbolOf(lhs); ok {
		// A newly declared local has no prior aliases, even if a later
		// closure writes it. A reused name in a mixed := has no definition.
		if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && w.q.info.Defs[id] != nil {
			w.out[sym.key] = true
			return
		}

		w.store(sym.root, sym.key)

		return
	}

	for root := range w.q.rootsInExpr(lhs) {
		w.store(root, root)
	}
}

// After p := &s, a direct write to s.N can also change p.N. Forget
// facts and saved predicates reached through other names for the store.
func (w *writeScan) store(root, key string) {
	w.out[key] = true
	if _, shared := w.q.indirectWrites[root]; shared {
		w.indirect = true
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

// A range over a function calls it before the first yield and can
// resume it after each iteration, including after a break.
func (w *writeScan) iterator(expr ast.Expr) {
	switch w.q.info.TypeOf(expr).Underlying().(type) {
	case *types.Chan:
		w.indirect = true
	case *types.Signature, *types.Interface: // Includes a type parameter constrained to functions.
		w.indirect = true
		w.funcLit(expr)
	}
}

// A yield that stops iteration still returns to the iterator, which
// can change the caller's variables before the caller resumes.
func (w *writeScan) afterYield(result *flowResult) {
	if !w.hasWrites() {
		return
	}

	result.next = w.apply(result.next)
	for label, states := range result.labeledBreaks {
		result.labeledBreaks[label] = w.apply(states)
	}

	for label, states := range result.labeledContinues {
		result.labeledContinues[label] = w.apply(states)
	}

	for i := range result.returns {
		w.invalidate(&result.returns[i].state)
		result.returns[i].results = nil
	}
}

// A range iteration and a selected receive assign unknown values.
func (q *exprQuery) writesTo(lhs ...ast.Expr) *writeScan {
	writes := newWriteScan(q)

	for _, dst := range lhs {
		if dst != nil {
			writes.scan(dst)
			writes.lhs(dst)
		}
	}

	return writes
}
