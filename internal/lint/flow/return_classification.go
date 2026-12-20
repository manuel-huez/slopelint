package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

// Call summaries describe one result at a time. Classify each result
// with only the unconditional facts so far. Combining the outcomes of every
// other result would build 2^n paths for n independent booleans.
func (c conditionEval) classifyReturn(st state, results []ast.Expr) returnState {
	ret := returnState{state: st}
	// A forwarded tuple is not a single nil or boolean result.
	if len(results) == 0 || len(results) != c.results.Len() || c.q.mixesReturnEffects(results) {
		return ret
	}

	for index, expr := range results {
		// Boxing a typed nil pointer produces a non-nil interface.
		if !c.q.preservesValue(c.results.At(index).Type(), expr) {
			continue
		}

		group := c.classifyResult(ret.state, expr)
		if len(group) == 0 {
			continue
		}

		if ret.results == nil {
			ret.results = make(map[int][]classifiedReturn)
		}

		ret.results[index] = group

		// Keep the guarantees of calls that run on every outcome of a
		// short-circuit expression, even if the caller ignores this result.
		ret.state = group[0].state
		if len(group) > 1 {
			all := make([]state, len(group))
			for i, exit := range group {
				all[i] = exit.state
			}

			ret.state = mergeStates(all)
		}
	}

	return ret
}

// Classification starts after evaluating all results. In return read(p),
// change(p), reapplying the first call's contract could undo the second
// call's invalidation. Constants and literal nil cannot interfere.
func (q *exprQuery) mixesReturnEffects(results []ast.Expr) bool {
	if len(results) <= 1 {
		return false
	}

	var (
		dynamic int
		writes  bool
	)

	for _, result := range results {
		v := q.info.Types[result]
		if v.Value != nil || v.IsNil() {
			continue
		}

		dynamic++
		writes = writes || q.writesOf(result).hasWrites()
	}

	return dynamic > 1 && writes
}

func (c conditionEval) classifyResult(st state, expr ast.Expr) []classifiedReturn {
	if c.q.isBoolExpr(expr) {
		paths := c.partition([]state{st}, expr, nil)
		return classifiedPaths(paths.yes, paths.no, returnBoolTrue, returnBoolFalse)
	}

	if c.q.info.Types[ast.Unparen(expr)].IsNil() {
		return []classifiedReturn{{state: st, kind: returnNil}}
	}

	if !isPointerLike(c.q.info.TypeOf(expr)) {
		return nil
	}

	if exprFact(c.q, expr).nonNil {
		return []classifiedReturn{{state: st, kind: returnNonNil}}
	}

	if sym, ok := c.q.symbolOf(expr); ok {
		// Returning a variable preserves the relation to that variable on
		// each edge, including the contracts of a saved error result.
		return classifiedPaths(
			c.refineSymbolScalar(st, expr, sym, nilScalar, true, expr.Pos()),
			c.refineSymbolScalar(st, expr, sym, nilScalar, false, expr.Pos()),
			returnNil, returnNonNil)
	}

	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}

	summary := c.calls.forCall(call)

	result, ok := summary.Results[0]
	if !ok {
		return nil
	}

	return classifiedPaths(
		c.calls.apply(st, call, slices.Concat(summary.Always, result.WhenNil)),
		c.calls.apply(st, call, slices.Concat(summary.Always, result.WhenNonNil)),
		returnNil, returnNonNil)
}

func classifiedPaths(yes, no []state, whenTrue, whenFalse returnKind) []classifiedReturn {
	out := make([]classifiedReturn, 0, len(yes)+len(no))
	for _, st := range yes {
		out = append(out, classifiedReturn{state: st, kind: whenTrue})
	}

	for _, st := range no {
		out = append(out, classifiedReturn{state: st, kind: whenFalse})
	}

	return out
}

type checkedResult struct {
	call *ast.CallExpr
	slot int
}

// A leading guard that returns an error or a literal boolean rules out
// its test on the opposite result. Build that test from stable caller
// values only. These terms stay local to the source walk.
func (c *callFacts) validation(call *ast.CallExpr, slot int) resultBinding {
	p := c.q.pure
	if p == nil {
		return resultBinding{}
	}

	key := checkedResult{call, slot}
	if result, ok := p.validations[key]; ok {
		return result
	}

	b := expressionBuilder{pureValues: p, q: c.q, remaining: expressionBudget}

	guards := b.validationGuards(call, slot)
	if len(guards) == 0 {
		return resultBinding{}
	}

	result := b.guardResult(guards, key, c.budget)
	p.validations[key] = result

	return result
}

// Follow an unchanged return tuple through wrappers. Stop at any statement
// that could skip the guard, modify its operands, or change the result.
func (b *expressionBuilder) validationGuards(call *ast.CallExpr, slot int) []ast.Stmt {
	b.remaining--

	fn, key, ok := b.q.implementationCall(call)
	if !ok || b.remaining < 0 || fn.Signature().Variadic() {
		return nil
	}

	body, ok := b.sources[key]
	if !ok || slot >= body.fn.Signature().Results().Len() {
		return nil
	}

	typ := body.fn.Signature().Results().At(slot).Type()
	if !isBoolType(typ) && !types.Identical(typ, types.Universe.Lookup("error").Type()) {
		return nil
	}

	if !b.enter(call, fn.Signature(), body) {
		return nil
	}

	return b.leadingGuards(body.decl.Body.List, slot)
}

func (b *expressionBuilder) leadingGuards(stmts []ast.Stmt, slot int) []ast.Stmt {
	for i, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE && b.bind(s, nil) {
				continue
			}
		case *ast.ReturnStmt:
			if len(s.Results) == 1 {
				if next, ok := ast.Unparen(s.Results[0]).(*ast.CallExpr); ok {
					return b.validationGuards(next, slot)
				}
			}
		case *ast.IfStmt:
			return stmts[i:]
		}

		break
	}

	return nil
}

func (b *expressionBuilder) rejection(stmt ast.Stmt, slot int) (*term, paramFact) {
	s, ok := stmt.(*ast.IfStmt)
	if !ok || s.Init != nil || s.Else != nil || len(s.Body.List) != 1 {
		return nil, paramFact{}
	}

	exit, ok := s.Body.List[0].(*ast.ReturnStmt)
	if !ok || slot >= len(exit.Results) {
		return nil, paramFact{}
	}

	return b.build(s.Cond), exprFact(b.q, exit.Results[slot])
}

func (b *expressionBuilder) guardResult(
	guards []ast.Stmt, result checkedResult, budget stateBudget,
) resultBinding {
	binding := resultBinding{}

	var (
		dst     *[]boundContract
		outcome string
		passed  []state
	)

	for _, stmt := range guards {
		test, rejected := b.rejection(stmt, result.slot)
		if test == nil || test.size > expressionBudget {
			break
		}

		// If an earlier return could also give this result, it could
		// have bypassed this check entirely.
		target, accepted := binding.oppositeOf(rejected)
		if target == nil || dst != nil && dst != target {
			break
		}

		if dst == nil {
			dst, outcome = target, accepted
			passed = []state{newState()}
		}

		_, passed = budget.split(passed, test, assumption{})
	}

	if len(passed) > 0 {
		why := evidence{
			pos:  result.call.Pos(),
			text: b.pureValues.q.render(result.call.Fun) + " returned " + outcome,
		}
		*dst = mergeStates(passed).boundGuards(why)
	}

	return binding
}

func (b *resultBinding) oppositeOf(rejected paramFact) (*[]boundContract, string) {
	switch {
	case rejected.value != nil && rejected.value.Kind == ScalarBool:
		if rejected.value.Text == boolTrueText {
			return &b.whenFalse, boolFalseText
		}

		return &b.whenTrue, boolTrueText
	case rejected.nonNil:
		return &b.whenNil, nilText
	default:
		return nil, ""
	}
}

func (st state) boundGuards(why evidence) []boundContract {
	out := make([]boundContract, 0, len(st.order))

	for _, guard := range st.order {
		out = append(out, boundContract{guard: guard.comparison, why: why})
	}

	return out
}
