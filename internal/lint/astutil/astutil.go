// Package astutil holds Go syntax queries that several check packages share.
package astutil

import (
	"go/ast"
	"go/token"
	"go/types"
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
	position := r.fset.Position(pos)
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
