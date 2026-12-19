package observe

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
)

// InputConsequence reports checks on the original parameter value. A
// later assignment to the same Go variable has a different SSA value.
func (c *Constants) InputConsequence(
	body Body,
	param *types.Var,
	fset *token.FileSet,
) string {
	fn := body.Function
	if fn == nil || body.TargetDependent {
		return ""
	}

	for _, v := range fn.Params {
		if v.Object() == param {
			msg, arm := c.consequence(v, fset, body.Info)
			return msg + arm
		}
	}

	return ""
}

// A bare boolean has no comparison position in SSA. Recover the exact
// declaration and keep it only if all uses are reads in conditions.
func (d decision) booleanUse(info *types.Info, facts map[token.Pos]bool) token.Pos {
	fn := d.source.Parent()
	if fn.Syntax() == nil {
		return token.NoPos
	}

	obj := d.binding(info)
	if obj == nil {
		return token.NoPos
	}

	var positions []token.Pos

	valid := true

	ast.PreorderStack(fn.Syntax(), nil, func(n ast.Node, stack []ast.Node) bool {
		if !valid {
			return false
		}

		id, ok := n.(*ast.Ident)
		if !ok || info.Uses[id] != obj {
			return true
		}

		_, i := astutil.UnwrapParentParens(id, stack)
		valid = i >= 0 && booleanRead(stack[i])

		positions = append(positions, id.Pos())

		return false
	})

	if !valid || len(positions) == 0 {
		return token.NoPos
	}

	for _, pos := range positions {
		facts[pos] = d.value
	}

	return positions[0]
}

func booleanRead(parent ast.Node) bool {
	switch x := parent.(type) {
	case *ast.IfStmt:
		return true
	case *ast.UnaryExpr:
		return x.Op == token.NOT
	case *ast.BinaryExpr:
		return x.Op == token.LAND || x.Op == token.LOR
	default:
		return false
	}
}

func (d decision) binding(info *types.Info) types.Object {
	if param, ok := d.source.(*ssa.Parameter); ok {
		return param.Object()
	}

	item, ok := d.source.(*ssa.Extract)
	if !ok {
		return nil
	}

	call, ok := item.Tuple.(*ssa.Call)
	if !ok {
		return nil
	}

	for node := range ast.Preorder(item.Parent().Syntax()) {
		a, ok := node.(*ast.AssignStmt)
		if !ok || len(a.Rhs) != 1 || item.Index >= len(a.Lhs) {
			continue
		}

		rhs, ok := ast.Unparen(a.Rhs[0]).(*ast.CallExpr)
		if ok && rhs.Lparen == call.Pos() {
			id, _ := a.Lhs[item.Index].(*ast.Ident)
			return info.Defs[id]
		}
	}

	return nil
}

// CallSite keeps the caller's own file set. Repository packages need not
// share token positions, even when they share one SSA program.
type CallSite struct {
	Call  *ssa.Call
	Files *token.FileSet
	Info  *types.Info
}

// ResultConsequence uses the same branch decisions as the proof of the
// caller's return values. Never infer a decision from a variable's name.
func (c *Constants) ResultConsequence(fn *ssa.Function, slot int, calls []CallSite) string {
	var partial string

	for _, site := range calls {
		call := site.Call

		obj := staticFunc(call)
		if obj == nil || c.lookup(obj).Function != fn {
			continue
		}

		msg, arm := c.consequence(resultValue(call, slot), site.Files, site.Info)
		if arm != "" {
			return msg + arm
		}

		if partial == "" {
			partial = msg
		}
	}

	return partial
}

func (c *Constants) consequence(
	v ssa.Value,
	files *token.FileSet,
	info *types.Info,
) (string, string) {
	if v == nil {
		return "", ""
	}

	fn := v.Parent()

	paths := c.normalExits(fn)
	if paths == nil || len(paths.decisions[v]) == 0 {
		return "", ""
	}

	checks := paths.decisions[v]
	restricted := !c.lookup.stableCaller(fn)

	var first decision

	facts := make(map[token.Pos]bool, len(checks))
	for _, d := range checks {
		if restricted && !d.targetFree {
			continue
		}

		if !d.pos.IsValid() {
			d.pos = d.booleanUse(info, facts)
			if !d.pos.IsValid() {
				continue
			}
		}

		if !first.pos.IsValid() || d.pos < first.pos {
			first = d
		}

		facts[d.pos] = d.value
	}

	if !first.pos.IsValid() {
		return "", ""
	}

	loc := files.PositionFor(first.pos, false)
	msg := fmt.Sprintf(
		". The %s at %s:%d:%d evaluates to %t when reached",
		first.operation,
		filepath.Base(loc.Filename),
		loc.Line,
		loc.Column,
		first.value,
	)

	return msg, unreachableArm(fn, facts, files)
}

// A closure inherits its declaration's build dependencies. Entry points
// and other unindexed callers can still check a known boolean or nil.
func (lookup Lookup) stableCaller(fn *ssa.Function) bool {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}

	obj, ok := fn.Object().(*types.Func)

	return ok && lookup.Stable(obj) == fn
}

// An operand being constant does not make the entire arm unreachable.
// Use only the checks proved from this value, and keep the condition's
// effects even if its final truth is fixed.
func unreachableArm(fn *ssa.Function, facts map[token.Pos]bool, files *token.FileSet) string {
	if fn.Syntax() == nil {
		return ""
	}

	for node := range ast.Preorder(fn.Syntax()) {
		stmt, ok := node.(*ast.IfStmt)
		if !ok {
			continue
		}

		truth, known := forced(stmt.Cond, facts)
		if !known {
			continue
		}

		var arm ast.Stmt = stmt.Body
		if truth {
			arm = stmt.Else
		}

		if arm == nil {
			continue
		}

		if detail := unreachableRange(files, arm); detail != "" {
			return detail
		}
	}

	return ""
}

func unreachableRange(fset *token.FileSet, arm ast.Stmt) string {
	start, end := arm.Pos(), arm.End()
	if block, ok := arm.(*ast.BlockStmt); ok {
		if len(block.List) == 0 {
			return ""
		}

		start = block.List[0].Pos()
		end = block.List[len(block.List)-1].End()
	}

	a := fset.PositionFor(start, false)
	b := fset.PositionFor(end, false)

	label := fmt.Sprintf("%s:%d", filepath.Base(a.Filename), a.Line)
	if a.Line != b.Line {
		label += fmt.Sprintf("-%d", b.Line)
	}

	return ". The branch body at " + label + " cannot run"
}

func forced(expr ast.Expr, facts map[token.Pos]bool) (bool, bool) {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		value, ok := facts[x.Pos()]
		return value, ok
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			value, ok := forced(x.X, facts)
			return !value, ok
		}
	case *ast.CallExpr:
		value, ok := facts[x.Lparen]
		return value, ok
	case *ast.BinaryExpr:
		if x.Op != token.LOR && x.Op != token.LAND {
			value, ok := facts[x.OpPos]
			return value, ok
		}

		decisive := x.Op == token.LOR
		if left, known := forced(x.X, facts); known {
			if left == decisive {
				return decisive, true
			}

			return forced(x.Y, facts)
		}

		right, known := forced(x.Y, facts)

		return decisive, known && right == decisive
	}

	return false, false
}
