package flow

import (
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"go/ast"
	"go/token"
	"go/types"
)

type pathWalker struct {
	arms    observe.FixedArms
	q       *exprQuery
	cond    conditionEval
	inv     invalidator
	calls   *callFacts
	budget  stateBudget
	report  reportFunc
	covered map[ast.Expr]bool
}

func newPathWalker(q *exprQuery, calls *callFacts, report reportFunc) *pathWalker {
	return &pathWalker{
		q:       q,
		cond:    conditionEval{q: q, calls: calls, budget: calls.budget},
		inv:     invalidator{q: q, calls: calls, budget: calls.budget},
		calls:   calls,
		budget:  calls.budget,
		report:  report,
		covered: make(map[ast.Expr]bool),
	}
}

func (w *pathWalker) execBlock(stmts []ast.Stmt, states []state) flowResult {
	res := flowResult{next: w.budget.normalize(states)}
	for i, stmt := range stmts {
		if len(res.next) == 0 {
			break
		}

		// A fixed caller decision already owns this condition.
		if guard, ok := stmt.(*ast.IfStmt); ok && w.q.pure != nil && w.cond.decisions == nil &&
			w.arms[guard.Cond].Callee == "" {
			w.checkGuard(res.next, guard, stmts, i)
		}

		step := w.execStmt(stmt, res.next)
		res.next = step.next
		res.breaks = append(res.breaks, step.breaks...)
		res.continues = append(res.continues, step.continues...)
		res.fallthroughs = append(res.fallthroughs, step.fallthroughs...)
		res.labeledBreaks = mergeLabeledStates(res.labeledBreaks, step.labeledBreaks)
		res.labeledContinues = mergeLabeledStates(res.labeledContinues, step.labeledContinues)
		res.returns = append(res.returns, step.returns...)
	}

	res.next = w.budget.normalize(res.next)
	res.breaks = w.budget.normalize(res.breaks)
	res.continues = w.budget.normalize(res.continues)
	res.fallthroughs = w.budget.normalize(res.fallthroughs)
	res.labeledBreaks = w.budget.normalizeLabeled(res.labeledBreaks)
	res.labeledContinues = w.budget.normalizeLabeled(res.labeledContinues)

	return res
}

func mergeLabeledStates(dst, src map[string][]state) map[string][]state {
	if len(src) == 0 {
		return dst
	}

	if dst == nil {
		dst = make(map[string][]state, len(src))
	}

	for label, states := range src {
		dst[label] = append(dst[label], states...)
	}

	return dst
}

func consumeLabeledStates(in map[string][]state, label string) []state {
	if len(in) == 0 || label == "" {
		return nil
	}

	states := in[label]
	delete(in, label)

	return states
}

type clauseFlow struct {
	next             []state
	continues        []state
	returns          []returnState
	labeledBreaks    map[string][]state
	labeledContinues map[string][]state
}

func (flow *clauseFlow) add(label string, res flowResult) {
	flow.next = append(flow.next, consumeLabeledStates(res.labeledBreaks, label)...)
	flow.next = append(flow.next, res.next...)
	flow.next = append(flow.next, res.breaks...)
	flow.continues = append(flow.continues, res.continues...)
	flow.returns = append(flow.returns, res.returns...)
	flow.labeledBreaks = mergeLabeledStates(flow.labeledBreaks, res.labeledBreaks)
	flow.labeledContinues = mergeLabeledStates(flow.labeledContinues, res.labeledContinues)
}

func (flow *clauseFlow) addNext(states []state) {
	flow.next = append(flow.next, states...)
}

func (flow clauseFlow) result(budget stateBudget) flowResult {
	return flowResult{
		next:             budget.normalize(flow.next),
		continues:        budget.normalize(flow.continues),
		labeledBreaks:    budget.normalizeLabeled(flow.labeledBreaks),
		labeledContinues: budget.normalizeLabeled(flow.labeledContinues),
		returns:          flow.returns,
	}
}

//nolint:cyclop // Statement dispatch intentionally mirrors Go AST forms.
func (w *pathWalker) execStmt(stmt ast.Stmt, states []state) flowResult {
	states = w.budget.normalize(states)

	switch stmt := stmt.(type) {
	case *ast.BlockStmt:
		return w.execBlock(stmt.List, states)
	case *ast.EmptyStmt:
		return flowResult{next: states}
	case *ast.ExprStmt:
		return flowResult{next: w.execExprStmt(stmt, states)}
	case *ast.LabeledStmt:
		return w.execLabeledStmt(stmt, states)
	case *ast.AssignStmt:
		return flowResult{next: w.assign(states, stmt.Tok, stmt.Lhs, stmt.Rhs)}
	case *ast.DeclStmt:
		return flowResult{next: w.execDeclStmt(stmt, states)}
	case *ast.IncDecStmt:
		return flowResult{next: w.execIncDecStmt(stmt, states)}
	case *ast.ReturnStmt:
		return w.execReturnStmt(stmt, states)
	case *ast.BranchStmt:
		// token.Token includes many non-branch values irrelevant here.
		//exhaustive:ignore
		switch stmt.Tok {
		case token.BREAK:
			if stmt.Label != nil {
				return flowResult{
					labeledBreaks: map[string][]state{stmt.Label.Name: states},
				}
			}

			return flowResult{breaks: states}
		case token.CONTINUE:
			if stmt.Label != nil {
				return flowResult{
					labeledContinues: map[string][]state{stmt.Label.Name: states},
				}
			}

			return flowResult{continues: states}
		case token.FALLTHROUGH:
			return flowResult{fallthroughs: states}
		default:
			return flowResult{}
		}
	case *ast.IfStmt:
		return w.execIfStmt(stmt, states)
	case *ast.ForStmt:
		return w.execForStmt(stmt, "", states)
	case *ast.RangeStmt:
		return w.execRangeStmt(stmt, "", states)
	case *ast.SwitchStmt:
		return w.execSwitchStmt(stmt, "", states)
	case *ast.TypeSwitchStmt:
		return w.execTypeSwitchStmt(stmt, "", states)
	case *ast.SelectStmt:
		return w.execSelectStmt(stmt, "", states)
	case *ast.GoStmt:
		return flowResult{next: w.q.writesOf(stmt.Call).apply(states)}
	case *ast.DeferStmt:
		return flowResult{next: w.q.writesOf(stmt.Call).apply(states)}
	case *ast.SendStmt:
		return flowResult{next: w.execSendStmt(stmt, states)}
	default:
		// Keep the tool conservative: if we do not model a statement, drop accumulated facts.
		return flowResult{next: wipeFacts(states)}
	}
}

func (w *pathWalker) execLabeledStmt(stmt *ast.LabeledStmt, states []state) flowResult {
	label := stmt.Label.Name

	switch inner := stmt.Stmt.(type) {
	case *ast.ForStmt:
		return w.execForStmt(inner, label, states)
	case *ast.RangeStmt:
		return w.execRangeStmt(inner, label, states)
	case *ast.SwitchStmt:
		return w.execSwitchStmt(inner, label, states)
	case *ast.TypeSwitchStmt:
		return w.execTypeSwitchStmt(inner, label, states)
	case *ast.SelectStmt:
		return w.execSelectStmt(inner, label, states)
	default:
		return w.execStmt(inner, states)
	}
}

func (w *pathWalker) execExprStmt(stmt *ast.ExprStmt, states []state) []state {
	if call, ok := ast.Unparen(stmt.X).(*ast.CallExpr); ok && w.q.callNeverReturns(call) {
		return nil
	}

	return w.inv.forExprSideEffects(states, stmt.X)
}

func (w *pathWalker) execReturnStmt(stmt *ast.ReturnStmt, states []state) flowResult {
	if w.q.pure != nil {
		for _, result := range stmt.Results {
			w.checkBooleanValue(states, result)

			states = w.inv.forExprSideEffects(states, result)
		}

		// Only the summary walk consumes return states.
		return flowResult{}
	}

	out := make([]returnState, 0, len(states))
	for _, st0 := range states {
		st := st0
		for _, result := range stmt.Results {
			st = w.inv.forExprSideEffectsOne(st, result)
		}

		out = append(out, w.cond.classifyReturn(st, stmt.Results))
	}

	return flowResult{returns: out}
}

func (w *pathWalker) execSendStmt(stmt *ast.SendStmt, states []state) []state {
	states = w.inv.forExprSideEffects(states, stmt.Chan)
	states = w.inv.forExprSideEffects(states, stmt.Value)

	// Either side of a channel operation can observe a write to a
	// shared variable, including through a previously sent pointer.
	send := writeScan{q: w.q, indirect: true}

	return send.apply(states)
}

func (w *pathWalker) execIncDecStmt(stmt *ast.IncDecStmt, states []state) []state {
	states = w.inv.forExprSideEffects(states, stmt.X)
	for i := range states {
		st := states[i].clone()
		w.inv.invalidateLHS(&st, stmt.X)
		states[i] = st
	}

	return w.budget.normalize(states)
}

func (w *pathWalker) execDeclStmt(stmt *ast.DeclStmt, states []state) []state {
	gen, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return states
	}

	for _, spec := range gen.Specs {
		vs := spec.(*ast.ValueSpec)

		names := make([]ast.Expr, len(vs.Names))
		for i, name := range vs.Names {
			names[i] = name
		}

		states = w.assign(states, token.DEFINE, names, vs.Values)
	}

	return states
}

func (w *pathWalker) initializeZero(st state, names []ast.Expr) state {
	for _, name := range names {
		sym, ok := w.q.symbolOf(name)
		if !ok {
			continue
		}

		zero, ok := zeroScalarOfType(sym.typ)
		if !ok {
			continue
		}

		why := evidence{pos: name.Pos(), text: relationText(sym, "==", zero)}
		if next, ok := setExact(st, sym, zero, why); ok {
			st = next
		}
	}

	return st
}

func (w *pathWalker) bindCallResults(st *state, call *ast.CallExpr, lhs []ast.Expr) {
	for idx, expr := range lhs {
		sym, ok := w.q.symbolOf(expr)
		if !ok {
			continue
		}

		binding, ok := w.calls.bindingForCall(call, idx)
		if !ok || !w.keepsBinding(call, lhs, idx, sym, binding) {
			continue
		}

		st.bindings[sym.key] = binding
		*st = binding.inferResult(*st, sym, w.q.render(call.Fun))
	}
}

// The assignment must preserve the result type (in particular, a typed
// nil must not be boxed), its destination and the inputs it refers to.
func (w *pathWalker) keepsBinding(
	call *ast.CallExpr,
	lhs []ast.Expr,
	idx int,
	result symbol,
	binding resultBinding,
) bool {
	typ := w.q.info.TypeOf(call)
	if tuple, ok := typ.(*types.Tuple); ok {
		typ = tuple.At(idx).Type()
	}

	if !types.Identical(result.typ, typ) {
		return false
	}

	for i, dst := range lhs {
		if w.q.indirectTarget(dst) {
			return false
		}

		// A promoted field can name an earlier destination through
		// another spelling. Only an untracked identifier is harmless.
		sym, ok := w.q.symbolOf(dst)
		if !ok {
			if _, simple := ast.Unparen(dst).(*ast.Ident); !simple {
				return false
			}

			continue
		}

		if bindingAffectedByPrefix(binding, sym.key) || i > idx && sym.root == result.root {
			return false
		}
	}

	return true
}

// A declaration with values follows assignment rules. In particular,
// var xs, ok = lookup() does not initialize xs to its zero value.
func (w *pathWalker) assign(states []state, op token.Token, lhs, rhs []ast.Expr) []state {
	if len(rhs) == 1 {
		w.checkBooleanValue(states, rhs[0])
	}

	out := make([]state, 0, len(states))
	for _, before := range states {
		st := before.clone()

		for _, dst := range lhs {
			if _, simple := dst.(*ast.Ident); !simple {
				w.q.writesOf(dst).invalidate(&st)
			}
		}

		for _, value := range rhs {
			st = w.inv.forExprSideEffectsOne(st, value)
		}

		for _, dst := range lhs {
			w.inv.invalidateLHS(&st, dst)
		}

		if op == token.ASSIGN || op == token.DEFINE {
			st = w.assignedValues(st, before, lhs, rhs)
		}

		out = append(out, st)
	}

	return w.budget.normalize(out)
}

func (w *pathWalker) assignedValues(st, before state, lhs, rhs []ast.Expr) state {
	if len(rhs) == 0 {
		return w.initializeZero(st, lhs)
	}

	// With parallel assignments another expression may write the source,
	// or a later store may break an alias created by an earlier store.
	if len(rhs) != 1 {
		return st
	}

	if call, ok := ast.Unparen(rhs[0]).(*ast.CallExpr); ok {
		w.bindCallResults(&st, call, lhs)
	}

	if len(lhs) == 1 {
		if sym, ok := w.q.symbolOf(lhs[0]); ok {
			return w.assignValue(st, sym, rhs[0], before)
		}
	}

	return st
}

func (w *pathWalker) assignValue(dst state, lhs symbol, rhs ast.Expr, rhsState state) state {
	if !w.q.preservesValue(lhs.typ, rhs) {
		return dst
	}

	if rhsSym, ok := w.q.valueSymbolOf(rhs); ok {
		dst.copyFactsFrom(rhsState, lhs, rhsSym)

		// Copy only relations that survived the assignment. In p = next
		// a guarantee about the original p must not attach to its replacement.
		if binding, ok := dst.bindings[rhsSym.key]; ok {
			dst.bindings[lhs.key] = binding
		}

		return linkAlias(dst, lhs.key, rhsSym.key)
	}

	if value, ok := w.q.scalarOf(rhs); ok {
		if next, ok := setExact(
			dst,
			lhs,
			value,
			evidence{pos: rhs.Pos(), text: relationText(lhs, "==", value)},
		); ok {
			return next
		}

		return dst
	}

	fact := exprFact(w.q, rhs)
	if fact.nonEmpty {
		lenSym := lenSymbolForBase(lhs)
		if next, ok := addNot(dst, lenSym, zeroScalar, evidence{
			pos: rhs.Pos(), text: relationText(lenSym, "!=", zeroScalar),
		}); ok {
			return next
		}
	} else if fact.nonNil && isPointerLike(lhs.typ) {
		if next, ok := addNot(dst, lhs, nilScalar, evidence{
			pos: rhs.Pos(), text: relationText(lhs, "!=", nilScalar),
		}); ok {
			return next
		}
	}

	return dst
}
