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

// Consequences reports only guards that were not already fixed before
// the edit. A newly fixed normal result can constrain the caller too.
// Keep the call itself: producing the result can still have effects.
func (c *Constants) Consequences(d Routine, yield func(Arm, Exclusion)) bool {
	paths := c.normalExits(d.Function)
	before := c.before.normalExits(d.Function)

	if paths == nil || before == nil {
		return false
	}

	if len(paths.decisions) > 0 {
		current, original := paths.conditions(d.Info), before.conditions(d.Info)
		known := func(expr ast.Expr) (bool, bool) {
			if _, checked := d.Arms[expr]; checked {
				return false, false
			}

			value, fixed := current(expr)
			_, existed := original(expr)

			return value, fixed && !existed
		}
		exclusions(
			d.Function.Syntax(),
			d.Files,
			known,
			func(_ token.Pos, expr ast.Expr, keep bool, skip Exclusion) {
				if skip.Lines > 0 {
					yield(Arm{Pos: expr.Pos(), Kind: "redundant_condition", Keep: keep}, skip)
				}
			},
		)
	}

	for i := range d.Function.Signature.Results().Len() {
		if c.result(d.Body, i) != "" && c.before.result(d.Body, i) == "" {
			return true
		}
	}

	return false
}

// One SSA value can control several guards. Intersect the decisions at
// each source position and keep conflicting or missing evidence unknown.
func (paths *exits) conditions(info *types.Info) func(ast.Expr) (bool, bool) {
	facts := make(map[token.Pos]outcome)

	for _, checks := range paths.decisions {
		for _, check := range checks {
			for _, pos := range paths.bools.positions(check, info) {
				facts[pos] |= branchOutcome(check.value, check.known)
			}
		}
	}

	return decisions(func(expr ast.Expr) (bool, bool) {
		value := facts[conditionPos(expr)]
		return value == takesTrue, value == takesTrue || value == takesFalse
	})
}

// A bare boolean has no comparison position in SSA. Index its declaration
// and all reads together. Rewalking a function for each "ok" in a sequence
// of checked calls would cost quadratic time.
type booleanUses struct {
	assignments map[token.Pos][]ast.Expr
	reads       map[types.Object][]token.Pos
	soleRead    map[token.Pos]token.Pos
}

func (uses *booleanUses) positions(d decision, info *types.Info) []token.Pos {
	if d.pos.IsValid() {
		// The same boolean result can be checked directly or assigned to
		// a fresh local and checked later. A comparison has its own token.
		call, ok := d.source.(*ssa.Call)
		if !ok || d.pos != call.Pos() {
			return []token.Pos{d.pos}
		}
	}

	if uses.reads == nil {
		syntax := d.source.Parent().Syntax()
		if syntax == nil {
			return nil
		}

		uses.index(syntax, info)
	}

	// A lifted Phi carries the original local allocation's position.
	// An assignment makes the variable unsafe to propagate to every
	// use. Require one source read and one SSA guard of that merge.
	if phi, ok := d.source.(*ssa.Phi); ok {
		if pos := uses.soleRead[phi.Pos()]; pos.IsValid() && len(*phi.Referrers()) == 1 {
			if _, branch := (*phi.Referrers())[0].(*ssa.If); branch {
				return []token.Pos{pos}
			}
		}

		return nil
	}

	reads := uses.reads[uses.binding(d.source, info)]
	if d.pos.IsValid() {
		return append([]token.Pos{d.pos}, reads...)
	}

	return reads
}

func (uses *booleanUses) index(body ast.Node, info *types.Info) {
	uses.assignments = make(map[token.Pos][]ast.Expr)
	uses.reads = make(map[types.Object][]token.Pos)
	uses.soleRead = make(map[token.Pos]token.Pos)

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
				expr, parent := booleanRead(x, stack, info)
				uses.observeRead(obj, expr, parent)
				uses.record(obj, expr, parent)
			}
		}

		return true
	})
}

// A conversion can disappear in SSA. Count bool(b) as a separate read
// so an optimized-away guard on b cannot claim the remaining branch.
func booleanRead(expr ast.Expr, stack []ast.Node, info *types.Info) (ast.Expr, ast.Node) {
	for {
		_, i := astutil.UnwrapParentParens(expr, stack)
		if i < 0 {
			return expr, nil
		}

		call, ok := stack[i].(*ast.CallExpr)
		if !ok || !info.Types[call.Fun].IsType() {
			return expr, stack[i]
		}

		expr, stack = call, stack[:i]
	}
}

func (uses *booleanUses) observeRead(obj *types.Var, expr ast.Expr, parent ast.Node) {
	if !obj.Pos().IsValid() {
		return
	}

	if x, ok := parent.(*ast.AssignStmt); ok && expr.Pos() < x.TokPos {
		return
	}

	if _, seen := uses.soleRead[obj.Pos()]; seen {
		uses.soleRead[obj.Pos()] = token.NoPos
		return
	}

	uses.soleRead[obj.Pos()] = conditionPos(expr)
}

func (uses *booleanUses) record(obj *types.Var, expr ast.Expr, parent ast.Node) {
	positions, seen := uses.reads[obj]
	if seen && positions == nil {
		return
	}

	// Passing, returning or comparing the value does not reassign it.
	// Writes and address-taking invalidate the association.
	var guard bool

	switch x := parent.(type) {
	case *ast.CallExpr, *ast.ReturnStmt:
		return
	case *ast.IfStmt, *ast.ForStmt:
		guard = true
	case *ast.UnaryExpr:
		guard = x.Op == token.NOT
	case *ast.BinaryExpr:
		if x.Op == token.EQL || x.Op == token.NEQ {
			return
		}

		guard = x.Op == token.LAND || x.Op == token.LOR
	}

	if guard {
		uses.reads[obj] = append(positions, conditionPos(expr))
	} else {
		uses.reads[obj] = nil
	}
}

func (uses *booleanUses) binding(value ssa.Value, info *types.Info) types.Object {
	if param, ok := value.(*ssa.Parameter); ok {
		return param.Object()
	}

	call, slot := resultCallSlot(value)
	if call == nil {
		return nil
	}

	left := uses.assignments[call.Pos()]
	if slot >= len(left) {
		return nil
	}

	id, _ := left[slot].(*ast.Ident)

	return info.Defs[id]
}

// Go SSA represents a single result as the call itself and a selected
// result of a tuple as an Extract whose index is the result slot.
func resultCallSlot(value ssa.Value) (*ssa.Call, int) {
	slot := 0
	if item, ok := value.(*ssa.Extract); ok {
		value, slot = item.Tuple, item.Index
	}

	call, _ := value.(*ssa.Call)

	return call, slot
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
	decision   token.Pos
	outcome    outcome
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
				skip := unreachableRange(files, what, stmts)
				// Bind a single source comparison or call to its own
				// instruction. A short-circuit expression has several.
				expr, negated := unnegated(stmt.Cond)
				skip.decision = conditionPos(expr)
				skip.outcome = chosenEdge(value != negated)
				yield(stmt.Pos(), stmt.Cond, value, skip)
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

// A decision belongs to an occurrence of a condition. Bare boolean
// reads in particular share an SSA value but can have different edits.
func (c *Constants) cuts(fn *ssa.Function, skipped []Exclusion) map[*ssa.If]outcome {
	if len(skipped) == 0 {
		return nil
	}

	var uses booleanUses

	guards := guardPositions(fn)
	obj, _ := fn.Object().(*types.Func)
	info := c.lookup(obj).Info
	edits := make(map[*ssa.If]outcome)

	for _, block := range fn.Blocks {
		b, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		pos := b.Cond.Pos()
		if guards[pos].cond == nil && info != nil {
			pos = guards.readPosition(b, info, &uses)
		}

		for _, cut := range skipped {
			if pos.IsValid() && cut.decision == pos {
				edits[b] = cut.outcome
				break
			}
		}
	}

	return edits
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
