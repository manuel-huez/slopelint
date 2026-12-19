package observe

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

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

// A bare boolean has no comparison position in SSA. Index its declaration
// and all reads together. Rewalking a function for each "ok" in a sequence
// of checked calls would cost quadratic time.
type booleanUses struct {
	assignments map[token.Pos][]ast.Expr
	reads       map[types.Object][]token.Pos
}

func (uses *booleanUses) positions(d decision, info *types.Info) []token.Pos {
	if d.pos.IsValid() {
		return []token.Pos{d.pos}
	}

	if uses.reads == nil {
		syntax := d.source.Parent().Syntax()
		if syntax == nil {
			return nil
		}

		uses.index(syntax, info)
	}

	return uses.reads[uses.binding(d.source, info)]
}

func (uses *booleanUses) index(body ast.Node, info *types.Info) {
	uses.assignments = make(map[token.Pos][]ast.Expr)
	uses.reads = make(map[types.Object][]token.Pos)

	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				if call, ok := ast.Unparen(x.Rhs[0]).(*ast.CallExpr); ok {
					uses.assignments[call.Lparen] = x.Lhs
				}
			}
		case *ast.Ident:
			obj, ok := info.Uses[x].(*types.Var)
			if ok && obj.Type().Underlying() == types.Typ[types.Bool] {
				uses.record(obj, x, stack)
			}
		}

		return true
	})
}

func (uses *booleanUses) record(obj *types.Var, id *ast.Ident, stack []ast.Node) {
	positions, seen := uses.reads[obj]
	if seen && positions == nil {
		return
	}
	// Any other use, including a reassignment, invalidates the association.
	_, i := astutil.UnwrapParentParens(id, stack)
	if i < 0 || !booleanRead(stack[i]) {
		uses.reads[obj] = nil
		return
	}

	uses.reads[obj] = append(positions, id.Pos())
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

func (uses *booleanUses) binding(value ssa.Value, info *types.Info) types.Object {
	if param, ok := value.(*ssa.Parameter); ok {
		return param.Object()
	}

	slot := 0
	if item, ok := value.(*ssa.Extract); ok {
		value, slot = item.Tuple, item.Index
	}

	call, ok := value.(*ssa.Call)
	if !ok {
		return nil
	}

	left := uses.assignments[call.Pos()]
	if slot >= len(left) {
		return nil
	}

	id, _ := left[slot].(*ast.Ident)

	return info.Defs[id]
}

// CallSite keeps the caller's own file set. Repository packages need not
// share token positions, even when they share one SSA program.
type CallSite struct {
	TargetDependent bool
	Direct          []Input
	observed        bool
	Test            bool // The call is defined in a test or test support file.
	TestPath        bool // The enclosing function is reachable from tests.
	Production      bool // The enclosing function is live in production.
	Rows            [][]Input
	Call            *ssa.Call
	Files           *token.FileSet
	Info            *types.Info
}

// ResultConsequence uses the same branch decisions as the proof of the
// caller's return values. Never infer a decision from a variable's name.
func (c *Constants) ResultConsequence(fn *ssa.Function, slot int, calls []CallSite) string {
	var partial string

	for _, site := range calls {
		if site.Test {
			continue
		}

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

		for _, pos := range paths.bools.positions(d, info) {
			if !first.pos.IsValid() || pos < first.pos {
				first = d
				first.pos = pos
			}

			facts[pos] = d.value
		}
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

	excluded := ExcludedBy(fn.Syntax(), files, func(expr ast.Expr) (bool, bool) {
		value, ok := facts[conditionPos(expr)]
		return value, ok
	})

	return msg, excluded.Message("")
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

// Exclusion identifies one range of statements skipped under a set of
// assumptions. The span includes comments and whitespace between them.
type Exclusion struct {
	Start, End token.Pos
	Lines      int
	detail     string
}

func (e Exclusion) Message(scope string) string {
	if e.Lines == 0 {
		return ""
	}

	return e.detail + scope
}

// ExcludedBy reports the largest block a known condition rules out.
// Keep the condition's effects. A constant operand need not determine
// the whole expression.
func ExcludedBy(root ast.Node, files *token.FileSet, known func(ast.Expr) (bool, bool)) Exclusion {
	var largest Exclusion

	exclusions(
		root,
		files,
		decisions(known),
		func(_ token.Pos, _ ast.Expr, _ bool, skipped Exclusion) {
			if skipped.Lines > largest.Lines {
				largest = skipped
			}
		},
	)

	return largest
}

func decisions(known func(ast.Expr) (bool, bool)) func(ast.Expr) (bool, bool) {
	return func(expr ast.Expr) (bool, bool) { return forced(expr, known) }
}

func exclusions(
	root ast.Node,
	files *token.FileSet,
	known func(ast.Expr) (bool, bool),
	yield func(token.Pos, ast.Expr, bool, Exclusion),
) {
	if root == nil {
		return
	}

	tails := make(returnTails)

	ast.PreorderStack(root, nil, func(node ast.Node, path []ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.IfStmt:
			if value, ok := known(stmt.Cond); ok {
				what, stmts := tails.excludedArm(stmt, path, value)
				yield(stmt.Pos(), stmt.Cond, value, unreachableRange(files, what, stmts))
			}
		case *ast.ForStmt:
			if value, ok := known(stmt.Cond); ok && !value {
				yield(
					stmt.Pos(),
					stmt.Cond,
					value,
					unreachableRange(files, "loop body", stmt.Body.List),
				)
			}
		}

		return true
	})
}

// The syntax walk visits guards in source order. The first forced return
// after the last label excludes the longest remaining tail in its block.
// Remember the cutoff to avoid rescanning long sequences of guards.
type returnTails map[*ast.BlockStmt]token.Pos

func (tails returnTails) excludedArm(
	stmt *ast.IfStmt,
	path []ast.Node,
	truth bool,
) (string, []ast.Stmt) {
	const branch = "branch body"
	if !truth {
		return branch, stmt.Body.List
	}

	switch other := stmt.Else.(type) {
	case nil:
		return "code", tails.afterReturn(stmt, path)
	case *ast.BlockStmt:
		return branch, other.List
	default:
		return branch, []ast.Stmt{other}
	}
}

// If the taken arm returns, its following siblings cannot run. A label
// can provide an independent way into that sequence.
func (tails returnTails) afterReturn(stmt *ast.IfStmt, path []ast.Node) []ast.Stmt {
	body := stmt.Body.List
	if len(body) == 0 || len(path) == 0 {
		return nil
	}

	if _, ok := body[len(body)-1].(*ast.ReturnStmt); !ok {
		return nil
	}

	block, ok := path[len(path)-1].(*ast.BlockStmt)
	if !ok || stmt.Pos() < tails[block] {
		return nil
	}

	for i, s := range slices.Backward(block.List) {
		if s == stmt {
			tails[block] = block.End()
			return block.List[i+1:]
		}

		if _, label := s.(*ast.LabeledStmt); label {
			tails[block] = s.End()
			return nil
		}
	}

	return nil
}

func unreachableRange(fset *token.FileSet, what string, stmts []ast.Stmt) Exclusion {
	if len(stmts) == 0 {
		return Exclusion{}
	}

	start, end := stmts[0].Pos(), stmts[len(stmts)-1].End()
	a := fset.PositionFor(start, false)
	b := fset.PositionFor(end, false)

	label := fmt.Sprintf("%s:%d", filepath.Base(a.Filename), a.Line)
	if a.Line != b.Line {
		label += fmt.Sprintf("-%d", b.Line)
	}

	return Exclusion{
		Start: start, End: end,
		Lines:  b.Line - a.Line + 1,
		detail: ". The " + what + " at " + label + " cannot run",
	}
}

func conditionPos(expr ast.Expr) token.Pos {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Pos()
	case *ast.SelectorExpr:
		return x.Sel.Pos()
	case *ast.IndexExpr:
		return x.Lbrack
	case *ast.CallExpr:
		return x.Lparen
	case *ast.BinaryExpr:
		return x.OpPos
	}

	return token.NoPos
}

func forced(expr ast.Expr, known func(ast.Expr) (bool, bool)) (bool, bool) {
	switch x := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			value, ok := forced(x.X, known)
			return !value, ok
		}
	case *ast.BinaryExpr:
		if x.Op != token.LOR && x.Op != token.LAND {
			return known(x)
		}

		decisive := x.Op == token.LOR
		if left, ok := forced(x.X, known); ok {
			if left == decisive {
				return decisive, true
			}

			return forced(x.Y, known)
		}

		right, ok := forced(x.Y, known)

		return decisive, ok && right == decisive
	}

	return known(ast.Unparen(expr))
}

// FixedArms records the source decisions proved by the production
// analyses. A test-only exclusion cannot justify a production deletion.
type FixedArms map[ast.Expr]Arm

type Arm struct {
	Pos  token.Pos
	Kind string
	Keep bool
}

// Record retains the actual proof site, not a reconstruction from a
// diagnostic message. Conflicting decisions cannot justify either cut.
func (a FixedArms) Record(expr ast.Expr, pos token.Pos, kind string, keep bool) {
	if a == nil || expr == nil {
		return
	}

	if before, found := a[expr]; found {
		if before.Keep != keep {
			a[expr] = Arm{}
		}

		return
	}

	a[expr] = Arm{Pos: pos, Kind: kind, Keep: keep}
}

// Excluded visits only the statements that can be skipped. The init
// clause and the condition itself still execute.
func (a FixedArms) Excluded(fn *ast.FuncDecl, files *token.FileSet, yield func(Arm, Exclusion)) {
	known := func(expr ast.Expr) (bool, bool) {
		arm := a[expr]
		return arm.Keep, arm.Pos.IsValid()
	}
	exclusions(fn, files, known, func(_ token.Pos, expr ast.Expr, _ bool, skip Exclusion) {
		if skip.Lines > 0 {
			yield(a[expr], skip)
		}
	})
}
