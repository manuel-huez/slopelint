package flow

import (
	"go/ast"
	"go/token"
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

// Type checking already folded these expressions. Follow the source
// dependencies, including a const that implicitly repeats the line above.
func (pkg *Package) targetValues() map[types.Object]bool {
	if pkg.targets != nil {
		return pkg.targets
	}

	targets := importedTargets(pkg.TypesPkg.Imports())

	pkg.targets = targets
	if len(targets) == 0 {
		return targets
	}

	deps := make(map[types.Object][]types.Object)

	for _, file := range pkg.Files {
		for n := range ast.Preorder(file) {
			if decl, ok := n.(*ast.GenDecl); ok && decl.Tok == token.CONST {
				constantUses(pkg.TypesInfo, decl, deps)
			}
		}
	}
	// Index once before any other package consults these bodies.
	var mark func(types.Object)

	mark = func(key types.Object) {
		targets[key] = true
		for _, next := range deps[key] {
			if !targets[next] {
				mark(next)
			}
		}
	}
	for key := range targets {
		mark(key)
	}

	return targets
}

func importedTargets(imports []*types.Package) map[types.Object]bool {
	out := make(map[types.Object]bool)

	for _, imp := range imports {
		var names []string

		switch imp.Path() {
		case "unsafe":
			names = []string{"Sizeof", "Alignof", "Offsetof"}
		case "runtime":
			names = []string{"GOOS", "GOARCH"}
		}

		for _, name := range names {
			if obj := imp.Scope().Lookup(name); obj != nil {
				out[obj] = true
			}
		}
	}

	return out
}

func constantUses(info *types.Info, decl *ast.GenDecl, deps map[types.Object][]types.Object) {
	var values []ast.Expr

	for _, spec := range decl.Specs {
		s := spec.(*ast.ValueSpec)
		if len(s.Values) > 0 {
			values = s.Values
		}

		for i, name := range s.Names {
			obj := info.Defs[name]
			if i >= len(values) || obj == nil {
				continue
			}

			for n := range ast.Preorder(values[i]) {
				if id, ok := n.(*ast.Ident); ok {
					key := info.Uses[id]
					deps[key] = append(deps[key], obj)
				}
			}
		}
	}
}

func (q *exprQuery) containsRuntimeTargetConstant(expr ast.Expr) bool {
	if len(q.targets) == 0 {
		return false
	}

	for n := range ast.Preorder(expr) {
		if id, ok := n.(*ast.Ident); ok && q.targets[q.info.Uses[id]] {
			return true
		}
	}

	return false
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
