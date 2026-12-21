package observe

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

const nilLiteral = "nil"

// Constants follows one result at a time through all normal returns.
// A missing literal means an unknown result, including a cycle.
type Constants struct {
	zeroField ZeroField
	lookup    Lookup
	inputs    Arguments
	original  Arguments
	before    *Constants
	skipped   map[*ast.FuncDecl][]Exclusion
	proven    map[resultSlot]Input
	results   map[resultSlot]Input
	exits     map[*ssa.Function]*exits
}

// After applies the cumulative cuts and newly fixed inputs. Each edit
// gets fresh exit, result and recursion caches, even within one chain.
func (c *Constants) After(
	inputs Arguments,
	skipped map[*ast.FuncDecl][]Exclusion,
	redirect Lookup,
	zeroField ZeroField,
) *Constants {
	next := NewConstants(c.lookup, inputs)
	next.before, next.skipped, next.zeroField = c, skipped, zeroField

	// A redirected call can change inputs and results anywhere the
	// survivor forwards a value. Use old facts only to detect changes.
	if redirect != nil {
		next.lookup = redirect
		return next
	}

	next.original = c.inputs
	// Dropping an impossible arm retains every result proved for the
	// original callers. A replacement can change intermediate values,
	// even if no observer can tell. Never reuse that proof for a rewrite.
	for _, cuts := range skipped {
		for _, cut := range cuts {
			if cut.replacement {
				return next
			}
		}
	}

	next.proven = c.proven

	return next
}

func (c *Constants) input(param *types.Var) Input {
	value, fixed := c.inputs.Fixed(param)
	if !fixed && c.original != nil {
		value, _ = c.original.Fixed(param)
	}

	return value
}

func NewConstants(lookup Lookup, inputs Arguments) *Constants {
	return &Constants{
		lookup:  lookup,
		inputs:  inputs,
		proven:  make(map[resultSlot]Input),
		results: make(map[resultSlot]Input),
		exits:   make(map[*ssa.Function]*exits),
	}
}

// Lookup maps an imported function to its original declaration.
type Lookup func(*types.Func) Body

// Body describes the indexed declaration, including values folded by
// the Go compiler that may differ on another build target.
type Body struct {
	Function        *ssa.Function
	Files           *token.FileSet
	Info            *types.Info
	TargetDependent bool
}

// For an uncertain build target, allow only an unnamed slot explicitly
// returned as nil on every source path. Check even paths removed by SSA.
// The ordinary return analysis must independently agree.
func (body Body) permits(index int) bool {
	fn := body.Function
	if fn == nil || fn.Signature.Results().Len() <= index {
		return false
	}

	if !body.TargetDependent {
		return true
	}

	if fn.Syntax() == nil || fn.Signature.Results().At(index).Name() != "" {
		return false
	}

	seen, valid := false, true

	ast.Inspect(fn.Syntax(), func(node ast.Node) bool {
		if !valid {
			return false
		}

		switch x := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			seen = true

			if len(x.Results) != fn.Signature.Results().Len() {
				valid = false
				return false
			}

			id, ok := ast.Unparen(x.Results[index]).(*ast.Ident)
			valid = ok && body.Info.Uses[id] == types.Universe.Lookup("nil")
		}

		return true
	})

	return seen && valid
}

func (lookup Lookup) Stable(obj *types.Func) *ssa.Function {
	body := lookup(obj)
	if body.TargetDependent {
		return nil
	}

	return body.Function
}

type resultSlot struct {
	fn    *ssa.Function
	index int
}

// Fixed describes a common result of a function that does other work.
// A declaration that just names a constant is useful as is.
func (c *Constants) Fixed(body Body, index int) string {
	fn := body.Function
	if fn == nil || len(fn.Blocks) == 0 ||
		(len(fn.Blocks) == 1 && len(fn.Blocks[0].Instrs) == 1 && fn.Signature.Results().Len() == 1) {
		return ""
	}

	// Compare complete strings, including in callers, without copying
	// large literals into every diagnostic.
	value := c.result(body, index).literal
	if len(value) > 0 && value[0] == '"' && value != `""` {
		return "the same string"
	}

	return value
}

func (c *Constants) result(body Body, index int) Input {
	slot := resultSlot{body.Function, index}
	if value := c.proven[slot]; value.literal != "" {
		return value
	}

	if value, ok := c.results[slot]; ok {
		return value
	}

	c.results[slot] = Input{}

	if !body.permits(index) {
		return Input{}
	}

	paths := c.normalExits(slot.fn)
	if paths == nil {
		return Input{}
	}

	var value Input
	for _, ret := range paths.returns {
		next := c.value(ret.Results[slot.index])
		if next.literal == "" || (value.literal != "" && value.literal != next.literal) {
			return Input{}
		}

		value = next
	}

	c.results[slot] = value

	return value
}

// ZeroField identifies the declared field assumed zero in one simulation.
// Package imports may have distinct go/types objects for the same field.
type ZeroField func(owner types.Type, name string) bool

// A field assumption concerns one declared field, through either form
// of SSA selection. Loading a local copy preserves that origin. Writing
// an unrelated field with the same name does not.
func fieldInput(v ssa.Value, field ZeroField) Input {
	if field == nil {
		return Input{}
	}

	switch x := v.(type) {
	case *ssa.Field:
		return selectedZero(x.X.Type(), x.Field, field)
	case *ssa.UnOp:
		if addr, ok := x.X.(*ssa.FieldAddr); ok && x.Op == token.MUL {
			ptr, ok := addr.X.Type().Underlying().(*types.Pointer)
			if ok {
				return selectedZero(ptr.Elem(), addr.Field, field)
			}
		}
	case *ssa.ChangeType:
		return fieldInput(x.X, field)
	case *ssa.Call:
		if arg := sizeArgument(x); arg != nil && fieldInput(arg, field).literal != "" {
			return zeroInput(v.Type())
		}
	}

	return Input{}
}

func selectedZero(t types.Type, index int, field ZeroField) Input {
	if record, ok := t.Underlying().(*types.Struct); ok {
		selected := record.Field(index)
		if field(t, selected.Name()) {
			// A numeric zero can decide a direct comparison. Keep floating
			// and complex values out of the exact-literal and signature joins.
			if b, basic := selected.Type().Underlying().(*types.Basic); basic {
				switch {
				case b.Info()&types.IsFloat != 0:
					return Input{Value: constant.MakeFloat64(0)}
				case b.Info()&types.IsComplex != 0:
					return Input{Value: constant.MakeImag(constant.MakeInt64(0))}
				}
			}

			return zeroInput(selected.Type())
		}
	}

	return Input{}
}

func sizeArgument(call *ssa.Call) ssa.Value {
	fn, ok := call.Call.Value.(*ssa.Builtin)
	if !ok || (fn.Name() != "len" && fn.Name() != "cap") {
		return nil
	}

	arg := call.Call.Args[0]
	switch arg.Type().Underlying().(type) {
	case *types.Map, *types.Slice, *types.Chan, *types.Basic:
		return arg
	}

	// The length of a pointer to an array is independent of nilness.
	return nil
}

func (c *Constants) knownInput(v ssa.Value) Input {
	if p, ok := v.(*ssa.Parameter); ok {
		param, _ := p.Object().(*types.Var)
		return c.input(param)
	}

	if call, ok := v.(*ssa.Call); ok {
		if arg := sizeArgument(call); arg != nil {
			x := c.knownInput(arg)
			if x.IsNil() || x.literal == `""` {
				return zeroInput(v.Type())
			}
		}
	}

	return fieldInput(v, c.zeroField)
}

func (c *Constants) value(v ssa.Value) Input {
	switch x := v.(type) {
	case *ssa.Const:
		if x.IsNil() {
			return Input{literal: nilLiteral}
		}

		return scalarInput(x.Value)
	case *ssa.ChangeType:
		return c.value(x.X)
	case *ssa.Phi:
		return c.join(x)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			return c.forwarded(call, x.Index)
		}
	case *ssa.Call:
		if sizeArgument(x) == nil {
			return c.forwarded(x, 0)
		}
	}

	if value := c.knownInput(v); !value.aggregate() {
		return value
	}

	// In particular, MakeInterface can turn a typed nil into a non-nil error.
	return Input{}
}

func scalarLiteral(value constant.Value) string {
	if value != nil &&
		(value.Kind() == constant.Bool || value.Kind() == constant.Int || value.Kind() == constant.String) {
		return value.ExactString()
	}

	return ""
}

func (c *Constants) join(phi *ssa.Phi) Input {
	paths := c.exits[phi.Parent()]
	if v, ok := paths.joins[phi]; ok {
		return v
	}

	if paths.joins == nil {
		paths.joins = make(map[*ssa.Phi]Input)
	}

	paths.joins[phi] = Input{}

	var value Input

	for i, edge := range phi.Edges {
		pred := phi.Block().Preds[i]
		if paths.visited != nil &&
			(!paths.visited[pred.Index] || paths.omitted[pred] == phi.Block()) {
			continue
		}

		next := c.value(edge)
		if next.literal == "" || (value.literal != "" && value.literal != next.literal) {
			return Input{}
		}

		value = next
	}

	paths.joins[phi] = value

	return value
}

func (c *Constants) forwarded(call *ssa.Call, slot int) Input {
	obj := staticFunc(call)
	if obj == nil {
		return Input{}
	}

	return c.result(c.lookup(obj), slot)
}

// Collect every possible normal exit once, regardless of the number of
// routes to it. An unknown condition keeps both edges. A deferred function
// can introduce another return through the synthetic recovery block.
type exits struct {
	joins     map[*ssa.Phi]Input
	visited   []bool
	omitted   map[*ssa.BasicBlock]*ssa.BasicBlock
	returns   []*ssa.Return
	decisions map[ssa.Value][]decision
	bools     booleanUses
	repeated  map[decision]bool
}

type decision struct {
	source     ssa.Value
	operation  string
	pos        token.Pos
	value      bool
	known      bool
	targetFree bool
}

func (c *Constants) normalExits(fn *ssa.Function) *exits {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}

	if out := c.exits[fn]; out != nil {
		// A recursive call must not depend on a partial set of returns.
		if out.visited == nil {
			return nil
		}

		return out
	}

	out := &exits{}
	c.exits[fn] = out
	decl, _ := Enclosing(fn).Syntax().(*ast.FuncDecl)
	skipped := c.skipped[decl]
	cuts := c.cuts(fn, skipped)
	// One merge may fix a guard that feeds another merge. Each new
	// walk must rule out at least one more edge. Use only a completed
	// walk for incoming-edge facts and give every walk fresh joins.
	for remaining := instructionBudget; ; remaining -= len(fn.Blocks) {
		next := &exits{}
		c.collect(fn, next, cuts, skipped)

		c.exits[fn] = next
		if remaining <= len(fn.Blocks) || len(out.joins) == 0 || !next.refines(out) {
			return next
		}

		out = next
	}
}

func (out *exits) refines(prior *exits) bool {
	for pred, succ := range out.omitted {
		if prior.omitted[pred] != succ {
			return true
		}
	}

	return false
}

func (c *Constants) collect(
	fn *ssa.Function,
	out *exits,
	cuts map[*ssa.If]outcome,
	skipped []Exclusion,
) {
	out.visited = walkBlocks(fn, nil, func(last ssa.Instruction) outcome {
		switch x := last.(type) {
		case *ssa.Return:
			if skippedInstruction(x, skipped) {
				return 0
			}

			out.returns = append(out.returns, x)
		case *ssa.If:
			return c.edge(out, x, cuts[x])
		}

		return either
	})
}

// Both predecessors of a join can be live even when one edge directly
// into the join is impossible. Retain the edge, not just block, evidence.
func (c *Constants) edge(out *exits, b *ssa.If, choice outcome) outcome {
	if choice == 0 {
		d := c.decide(b.Cond)
		if d.known {
			out.remember(d)
		}

		choice = branchOutcome(d.value, d.known)
	}

	succ := b.Block().Succs
	if choice != either && succ[0] != succ[1] {
		if out.omitted == nil {
			out.omitted = make(map[*ssa.BasicBlock]*ssa.BasicBlock)
		}

		drop := 0
		if choice == takesTrue {
			drop = 1
		}

		out.omitted[b.Block()] = succ[drop]
	}

	return choice
}

// A block needs one visit when all facts depend on the incoming function
// arguments, not on the route through the function. Unknown keeps both arms.
func walkBlocks(
	fn *ssa.Function,
	stop *ssa.BasicBlock,
	decide func(ssa.Instruction) outcome,
) []bool {
	pending := []*ssa.BasicBlock{fn.Blocks[0]}
	if fn.Recover != nil {
		pending = append(pending, fn.Recover)
	}

	return walkFrom(pending, stop, decide)
}

func walkFrom(
	pending []*ssa.BasicBlock,
	stop *ssa.BasicBlock,
	decide func(ssa.Instruction) outcome,
) []bool {
	seen := make([]bool, len(pending[0].Parent().Blocks))
	for len(pending) > 0 {
		block := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		if seen[block.Index] {
			continue
		}

		seen[block.Index] = true
		if block == stop {
			break
		}

		switch decide(block.Instrs[len(block.Instrs)-1]) {
		case takesTrue:
			pending = append(pending, block.Succs[0])
		case takesFalse:
			pending = append(pending, block.Succs[1])
		case either:
			pending = append(pending, block.Succs...)
		}
	}

	return seen
}

func (out *exits) remember(d decision) {
	if d.source == nil {
		return
	}

	if out.decisions == nil {
		out.decisions = make(map[ssa.Value][]decision)
	}

	// A bare boolean can fan out to many branches. Its one decision
	// already covers every read of the binding. Comparisons have their
	// own positions and can differ even when they read the same value.
	if !d.pos.IsValid() || d.pos == d.source.Pos() {
		if out.repeated == nil {
			out.repeated = make(map[decision]bool)
		}

		if out.repeated[d] {
			return
		}

		out.repeated[d] = true
	}

	out.decisions[d.source] = append(out.decisions[d.source], d)
}

func (c *Constants) decide(v ssa.Value) decision {
	switch x := v.(type) {
	case *ssa.BinOp:
		return c.comparison(x)
	case *ssa.Call:
		if d := c.zeroPredicate(x); d.known {
			return d
		}
	case *ssa.Parameter, *ssa.Extract, *ssa.Phi, *ssa.Field, *ssa.UnOp:
	default:
		return decision{}
	}

	outcome := c.value(v).literal
	if outcome != "true" && outcome != "false" {
		return decision{}
	}

	d := decision{
		source:     v,
		operation:  "condition",
		value:      outcome == "true",
		known:      true,
		targetFree: true,
	}
	switch x := v.(type) {
	case *ssa.Call:
		d.pos, d.operation = x.Pos(), "call"
	case *ssa.Field, *ssa.UnOp:
		d.pos = x.Pos()
	}

	return d
}

func (c *Constants) comparison(x *ssa.BinOp) decision {
	lhs, rhs, op := x.X, x.Y, x.Op

	k, ok := rhs.(*ssa.Const)
	if !ok {
		k, ok = lhs.(*ssa.Const)
		if !ok {
			return decision{}
		}

		lhs = rhs
	}

	known := decision{source: lhs, pos: x.Pos(), operation: "comparison", known: true}
	if op == token.EQL || op == token.NEQ {
		left, right := c.value(lhs).literal, c.value(k).literal
		if left != "" && right != "" {
			known.targetFree = k.IsNil()
			known.value = (left == right) == (op == token.EQL)

			return known
		}
	}

	value := c.knownInput(lhs)
	if value.Value == nil || k.Value == nil || value.Value.Kind() != k.Value.Kind() {
		return decision{}
	}

	a, b := value.Value, k.Value
	if lhs == x.Y {
		a, b = b, a
	}

	known.value = constant.Compare(a, op, b)

	return known
}

// A zero struct can reach a guard through an embedded field and a value
// method. Check the actual predicate body, never its name.
func (c *Constants) zeroPredicate(call *ssa.Call) decision {
	obj := staticFunc(call)
	if obj == nil || len(call.Call.Args) != 1 {
		return decision{}
	}

	param := c.zeroAggregate(call.Call.Args[0])
	if param == nil {
		return decision{}
	}

	fn := c.lookup.Stable(obj)
	if fn == nil || len(fn.Blocks) != 1 || len(fn.Params) != 1 {
		return decision{}
	}

	// This fact applies only after the call returns. Keep the call and its effects.
	block := fn.Blocks[0]

	exit, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
	if !ok || len(exit.Results) != 1 {
		return decision{}
	}

	env := newBindings(nil)
	env.values[fn.Params[0]] = zeroFact(fn.Params[0].Type())

	value, known := env.get(exit.Results[0]).boolean()
	if !known {
		return decision{}
	}

	return decision{
		source:    param,
		pos:       call.Pos(),
		operation: "call",
		value:     value,
		known:     true,
	}
}

func (c *Constants) zeroAggregate(value ssa.Value) *ssa.Parameter {
	for {
		switch x := value.(type) {
		case *ssa.Field:
			value = x.X
		case *ssa.Parameter:
			param, _ := x.Object().(*types.Var)
			if c.input(param).aggregate() {
				return x
			}

			return nil
		default:
			return nil
		}
	}
}
