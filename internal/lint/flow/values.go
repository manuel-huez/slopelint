package flow

import (
	"go/ast"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

func (q *exprQuery) symbolScalar(symExpr, scalarExpr ast.Expr) (symbol, Scalar, bool) {
	sym, ok := q.valueSymbolOf(symExpr)
	if !ok {
		return symbol{}, Scalar{}, false
	}

	// An interface comparison includes the dynamic type. The scalar alone
	// cannot distinguish, for example, int(1) from uint(1) stored in any.
	value, ok := q.scalarOf(scalarExpr)
	if !ok || (value.Kind != ScalarNil && types.IsInterface(sym.typ)) {
		return symbol{}, Scalar{}, false
	}

	return sym, value, true
}

// Boxing a concrete value can change nilness and comparison semantics.
// Only copy facts across identical types or a literal nil.
func (q *exprQuery) preservesValue(typ types.Type, expr ast.Expr) bool {
	actual := q.info.TypeOf(expr)
	return actual == types.Typ[types.UntypedNil] || types.Identical(typ, actual)
}

func (q *exprQuery) valueSymbolOf(expr ast.Expr) (symbol, bool) {
	if sym, ok := q.symbolOf(expr); ok {
		return sym, true
	}

	return q.lenSymbolOf(expr)
}

func (q *exprQuery) scalarOf(expr ast.Expr) (Scalar, bool) {
	expr = ast.Unparen(expr)
	if id, ok := expr.(*ast.Ident); ok && id.Name == nilText && !id.Pos().IsValid() {
		return Scalar{Kind: ScalarNil, Text: nilText}, true
	}

	if tv, ok := q.info.Types[expr]; ok {
		if tv.Value != nil {
			if q.containsRuntimeTargetConstant(expr) {
				return Scalar{}, false
			}

			return scalarFromConstantValue(tv.Value)
		}

		if tv.IsNil() {
			return Scalar{Kind: ScalarNil, Text: nilText}, true
		}
	}

	return Scalar{}, false
}

// containsRuntimeTargetConstant reports runtime.GOOS or runtime.GOARCH in
// expr. Their values depend on the build target, so they are not facts.
func (q *exprQuery) containsRuntimeTargetConstant(expr ast.Expr) bool {
	found := false

	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}

		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}

		obj, ok := q.info.Uses[sel.Sel].(*types.Const)
		found = ok && obj.Pkg() != nil && obj.Pkg().Path() == "runtime" &&
			(obj.Name() == "GOOS" || obj.Name() == "GOARCH")

		return !found
	})

	return found
}

func (q *exprQuery) lenSymbolOf(expr ast.Expr) (symbol, bool) {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return symbol{}, false
	}

	if astutil.BuiltinName(q.info, call) != "len" {
		return symbol{}, false
	}

	base, ok := q.symbolOf(call.Args[0])
	if !ok {
		return symbol{}, false
	}

	// A send or receive through any alias can change the length of a
	// channel between two observations, including between loop visits.
	switch base.typ.Underlying().(type) {
	case *types.Chan, *types.Interface: // Includes type parameters admitting channels.
		return symbol{}, false
	}

	return lenSymbolForBase(base), true
}
