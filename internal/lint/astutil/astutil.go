// Package astutil holds Go syntax queries that several check packages share.
package astutil

import (
	"go/ast"
	"go/token"
	"go/types"
	"iter"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UsesObject reports whether node contains an identifier that resolves to
// target.
func UsesObject(node ast.Node, target types.Object, info *types.Info) bool {
	found := false

	ast.Inspect(node, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && info.ObjectOf(ident) == target {
			found = true
		}

		return !found
	})

	return found
}

// UnwrapParentParens skips the parentheses around expr at the end of stack,
// the nodes that enclose it. It returns the outermost parenthesized form and
// the index in stack of its parent, or -1.
func UnwrapParentParens(expr ast.Expr, stack []ast.Node) (ast.Expr, int) {
	child := expr
	idx := len(stack) - 1

	for idx >= 0 {
		paren, ok := stack[idx].(*ast.ParenExpr)
		if !ok {
			break
		}

		child = paren
		idx--
	}

	return child, idx
}

// CalleeIdent returns the name in a call, peeling parentheses and type
// arguments. Use type information to distinguish functions from variables.
func CalleeIdent(expr ast.Expr) *ast.Ident {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.IndexExpr:
		return CalleeIdent(expr.X)
	case *ast.IndexListExpr:
		return CalleeIdent(expr.X)
	case *ast.Ident:
		return expr
	case *ast.SelectorExpr:
		return expr.Sel
	default:
		return nil
	}
}

// BuiltinName returns the predeclared function's name, or "" for other calls.
func BuiltinName(info *types.Info, call *ast.CallExpr) string {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return ""
	}

	if builtin, ok := info.ObjectOf(id).(*types.Builtin); ok {
		return builtin.Name()
	}

	return ""
}

// CallMayWrite distinguishes ordinary calls and mutating builtins from
// conversions and builtins that cannot modify their inputs.
func CallMayWrite(info *types.Info, call *ast.CallExpr) bool {
	tv := info.Types[call.Fun]
	if !tv.IsBuiltin() {
		return !tv.IsType()
	}

	switch BuiltinName(info, call) {
	case "copy", "clear", "delete", "append", "close":
		return true
	default:
		return false
	}
}

// HasCall reports whether evaluating expr calls a function. Calls inside a
// function literal run only when the literal is called, so they do not count.
func HasCall(expr ast.Expr) bool {
	found := false

	ast.Inspect(expr, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			found = true
		}

		return !found
	})

	return found
}

// UsedVar returns node, when it is an identifier, and the variable it uses,
// or nil for both.
func UsedVar(info *types.Info, node ast.Node) (*ast.Ident, *types.Var) {
	if expr, ok := node.(ast.Expr); ok {
		node = ast.Unparen(expr)
	}

	ident, ok := node.(*ast.Ident)
	if !ok {
		return nil, nil
	}

	variable, ok := info.Uses[ident].(*types.Var)
	if !ok {
		return nil, nil
	}

	return ident, variable
}

// Reported remembers findings by position, kind and message, so a check that
// reaches one finding twice reports it once.
type Reported struct {
	fset *token.FileSet
	keys map[string]struct{}
}

func NewReported(fset *token.FileSet) *Reported {
	return &Reported{fset: fset, keys: make(map[string]struct{})}
}

// First reports whether no finding with pos, kind and message came before.
func (r *Reported) First(pos token.Pos, kind, message string) bool {
	position := r.fset.PositionFor(pos, false)
	key := strings.Join([]string{
		position.Filename,
		strconv.Itoa(position.Line),
		strconv.Itoa(position.Column),
		kind,
		message,
	}, "\x00")

	return AddNew(r.keys, key)
}

// AddNew adds key to set and reports whether set lacked it.
func AddNew[K comparable](set map[K]struct{}, key K) bool {
	if _, exists := set[key]; exists {
		return false
	}

	set[key] = struct{}{}

	return true
}

var reversedOrder = map[token.Token]token.Token{
	token.GTR: token.LSS,
	token.GEQ: token.LEQ,
	token.LSS: token.GTR,
	token.LEQ: token.GEQ,
}

// ReverseOrderedOp preserves a comparison when the operands trade places.
func ReverseOrderedOp(op token.Token) token.Token {
	if reversed, ok := reversedOrder[op]; ok {
		return reversed
	}

	return op
}

// TestName applies the Go test driver's naming rule for a given prefix.
func TestName(name, prefix string) bool {
	suffix, ok := strings.CutPrefix(name, prefix)
	first, _ := utf8.DecodeRuneInString(suffix)

	return ok && !unicode.IsLower(first)
}

// TargetOperation detects constants whose value can change with word
// size. Unsigned complements use all bits. For folded array lengths the
// bound may come from a type declaration outside the expression.
func TargetOperation(info *types.Info, n ast.Node) bool {
	switch x := n.(type) {
	case *ast.UnaryExpr:
		tv := info.Types[x]
		if x.Op != token.XOR || tv.Value == nil {
			return false
		}

		b, ok := tv.Type.Underlying().(*types.Basic)

		return ok && (b.Kind() == types.Uint || b.Kind() == types.Uintptr)
	case *ast.CallExpr:
		if info.Types[x].Value == nil || len(x.Args) != 1 {
			return false
		}

		switch BuiltinName(info, x) {
		case "len", "cap":
			return hiddenArrayBound(info, x.Args[0])
		}
	}

	return false
}

// A literal array includes its bound and any inferred indexes in the
// expression walk. A value of an imported array type can hide them.
func hiddenArrayBound(info *types.Info, arg ast.Expr) bool {
	if _, text := info.TypeOf(arg).Underlying().(*types.Basic); text {
		return false
	}

	arg = ast.Unparen(arg)
	if address, ok := arg.(*ast.UnaryExpr); ok && address.Op == token.AND {
		arg = ast.Unparen(address.X)
	}

	lit, ok := arg.(*ast.CompositeLit)
	if !ok {
		return true
	}

	_, explicit := lit.Type.(*ast.ArrayType)

	return !explicit
}

// TargetDependent checks both direct operations and references to
// constants already known to depend on the target.
func TargetDependent(info *types.Info, expr ast.Node, depends func(types.Object) bool) bool {
	for n := range ast.Preorder(expr) {
		if TargetOperation(info, n) {
			return true
		}

		if id, ok := n.(*ast.Ident); ok && depends != nil && depends(info.Uses[id]) {
			return true
		}
	}

	return false
}

// ConstantValue keeps the type as well as the initializer. A const
// without expressions inherits both from the preceding specification.
type ConstantValue struct {
	Type, Expr ast.Expr
}

func ConstantValues(decl *ast.GenDecl) iter.Seq2[*ast.Ident, ConstantValue] {
	return func(yield func(*ast.Ident, ConstantValue) bool) {
		var init *ast.ValueSpec

		for _, spec := range decl.Specs {
			names := spec.(*ast.ValueSpec)
			if len(names.Values) > 0 {
				init = names
			}

			for i, name := range names.Names {
				if init != nil && i < len(init.Values) &&
					!yield(name, ConstantValue{init.Type, init.Values[i]}) {
					return
				}
			}
		}
	}
}
