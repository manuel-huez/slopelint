package flow

import (
	"go/ast"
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
