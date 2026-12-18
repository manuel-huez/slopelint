package structure

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// ownsLookupOnlySlice reports whether expr names a slice that this package
// owns and only looks values up in: an unexported field or package variable,
// or a local variable, never a parameter. Only then is a set the plainly
// better form. A parameter has the caller's shape, and a slice whose order
// or elements are used elsewhere must stay a slice.
func (q *pkgQuery) ownsLookupOnlySlice(expr ast.Expr) bool {
	obj := q.collectionVar(expr)
	if obj == nil {
		return false
	}

	kind := obj.Kind()

	owned := kind == types.LocalVar ||
		!obj.Exported() && (kind == types.FieldVar || kind == types.PackageVar)
	if !owned {
		return false
	}

	if q.lookupOnly == nil {
		q.lookupOnly = q.indexLookupOnlySlices()
	}

	return q.lookupOnly[obj]
}

func (q *pkgQuery) collectionVar(expr ast.Expr) *types.Var {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.Ident:
		obj, _ := q.pkg.TypesInfo.Uses[expr].(*types.Var)

		return obj
	case *ast.SelectorExpr:
		selection := q.pkg.TypesInfo.Selections[expr]
		if selection == nil || selection.Kind() != types.FieldVal {
			return nil
		}

		obj, _ := selection.Obj().(*types.Var)

		return obj
	default:
		return nil
	}
}

// indexLookupOnlySlices classifies every use of every slice variable in the
// package, test files included, in one pass.
func (q *pkgQuery) indexLookupOnlySlices() map[types.Object]bool {
	info := q.pkg.TypesInfo
	out := make(map[types.Object]bool)

	for _, file := range q.pkg.Files {
		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			ident, obj := astutil.UsedVar(info, node)
			if obj == nil {
				return true
			}

			if _, ok := obj.Type().Underlying().(*types.Slice); !ok {
				return true
			}

			lookup := lookupOnlyUse(info, ident, stack)
			if prev, seen := out[obj]; !seen || prev {
				out[obj] = lookup
			}

			return true
		})
	}

	return out
}

// lookupOnlyUse reports whether one use of a slice variable only looks a
// value up, takes its length, or builds the slice, as in x = append(x, v).
func lookupOnlyUse(info *types.Info, ident *ast.Ident, stack []ast.Node) bool {
	use, parent := useAndParent(ident, stack)

	switch parent := parent.(type) {
	case *ast.AssignStmt:
		return parent.Tok != token.DEFINE && containsNode(parent.Lhs, use)
	case *ast.KeyValueExpr:
		return parent.Key == use
	case *ast.CallExpr:
		return lookupOnlyCallArg(info, parent, use)
	default:
		return false
	}
}

// useAndParent widens a field name to its selector, then returns the node
// that holds the use, skipping parentheses.
func useAndParent(ident *ast.Ident, stack []ast.Node) (ast.Node, ast.Node) {
	var use ast.Node = ident

	idx := len(stack) - 1
	if idx >= 0 {
		if sel, ok := stack[idx].(*ast.SelectorExpr); ok && sel.Sel == ident {
			use = sel
			idx--
		}
	}

	for ; idx >= 0; idx-- {
		if _, ok := stack[idx].(*ast.ParenExpr); !ok {
			return use, stack[idx]
		}
	}

	return use, nil
}

func lookupOnlyCallArg(info *types.Info, call *ast.CallExpr, use ast.Node) bool {
	if len(call.Args) == 0 || ast.Unparen(call.Args[0]) != use {
		return false
	}

	if _, _, ok := membershipScanCall(info, call); ok {
		return true
	}

	name := astutil.BuiltinName(info, call)

	return name == "len" || name == "append"
}

func containsNode(exprs []ast.Expr, node ast.Node) bool {
	for _, expr := range exprs {
		if ast.Unparen(expr) == node {
			return true
		}
	}

	return false
}
