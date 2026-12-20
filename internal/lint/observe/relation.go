package observe

import (
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"math/bits"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// The two executions start with the same SSA values. Compare their
// difference, keeping one independent symbol per unknown evaluation.
// Go integer addition, subtraction and multiplication wrap. An identity
// modulo 2^64 is also an identity at every narrower Go integer width.
// Never apply that argument to order, division or floating point.
type linearDelta map[ssa.Value]uint64

const negative = ^uint64(0)

func integerType(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func word(x constant.Value) (uint64, bool) {
	if x == nil || x.Kind() != constant.Int {
		return 0, false
	}

	if n, ok := constant.Int64Val(x); ok {
		return uint64(n), true
	}

	return constant.Uint64Val(x)
}

func (d linearDelta) add(v ssa.Value, k uint64) {
	d[v] += k
	if d[v] == 0 {
		delete(d, v)
	}
}

func (d linearDelta) include(other linearDelta, scale uint64) {
	for v, n := range other {
		d.add(v, n*scale)
	}
}

type algebra struct {
	values  map[ssa.Value]fact
	calls   map[ssa.Value]linearDelta
	aliases map[ssa.Value]ssa.Value
	left    int
}

func (a *algebra) source(v ssa.Value) ssa.Value {
	if from := a.aliases[v]; from != nil {
		return from
	}

	return v
}

func (p bindings) arithmetic() algebra {
	return algebra{values: p.values, calls: p.formulas, left: maxOperands}
}

func (a *algebra) number(v ssa.Value) (uint64, bool) {
	if c, ok := v.(*ssa.Const); ok {
		return word(c.Value)
	}

	return word(a.values[v].Value)
}

func (a *algebra) expand(d linearDelta, v ssa.Value, scale uint64) bool {
	a.left--
	if a.left < 0 {
		return false
	}

	v = a.source(v)
	if n, ok := a.number(v); ok {
		d.add(nil, scale*n)
		return true
	}

	if terms := a.calls[v]; terms != nil {
		a.left -= len(terms)
		if a.left < 0 {
			return false
		}

		d.include(terms, scale)

		return true
	}

	switch x := v.(type) {
	case *ssa.BinOp:
		if a.linear(d, x, scale) {
			return true
		}
	case *ssa.UnOp:
		if x.Op == token.SUB {
			return a.expand(d, x.X, -scale)
		}
	case *ssa.Call:
		if arg := lengthOperand(x); arg != nil {
			// A copied string or slice header has one stable length.
			v = a.source(arg)
		}
	}

	d.add(v, scale)

	return a.left >= 0
}

func additiveScale(op token.Token) (uint64, bool) {
	if op == token.SUB {
		return negative, true
	}

	return 1, op == token.ADD
}

func (a *algebra) linear(d linearDelta, op *ssa.BinOp, scale uint64) bool {
	if k, ok := additiveScale(op.Op); ok {
		return a.expand(d, op.X, scale) && a.expand(d, op.Y, k*scale)
	}

	if op.Op == token.MUL {
		if n, ok := a.number(op.X); ok {
			return a.expand(d, op.Y, n*scale)
		}

		if n, ok := a.number(op.Y); ok {
			return a.expand(d, op.X, n*scale)
		}
	}

	return false
}

func (a *algebra) subtract(x, y ssa.Value) (linearDelta, bool) {
	if !integerType(x.Type()) || !types.Identical(x.Type(), y.Type()) {
		return nil, false
	}

	d := make(linearDelta)

	return d, a.expand(d, x, 1) && a.expand(d, y, negative)
}

// Compare the pair on the only edge the simplification changes. Bind
// that edge's constraints in both versions, without using any condition
// that is evaluated only inside one arm.
type relation struct {
	values      bindings
	equation    linearDelta
	operandType types.Type
	algebra     algebra
}

func onEdge(b *ssa.If, taken bool, args arguments) relation {
	p := newBindings(nil).bind(b.Parent(), args)
	p.oneUse = true
	p.assume(b.Cond, truth(taken))
	r := relation{values: p, algebra: p.arithmetic()}

	if cmp, ok := b.Cond.(*ssa.BinOp); ok {
		for _, v := range []ssa.Value{cmp.X, cmp.Y} {
			if x := guardValue(cmp, v, taken); x.known() {
				p.assume(v, x)
			}
		}

		if cmp.Op == token.EQL && taken || cmp.Op == token.NEQ && !taken {
			// A zero difference in uint8 can be 256 in int. Preserve
			// the original domain even if all the variables cancel.
			if diff, ok := r.algebra.subtract(cmp.X, cmp.Y); ok {
				r.equation, r.operandType = diff, cmp.X.Type()
			}
		}
	}

	return r
}

func (r *relation) delta(x, y ssa.Value) (linearDelta, bool) {
	x, y = r.algebra.source(x), r.algebra.source(y)
	if sameValue(x, y) ||
		(results{original: r.values.get(x), modified: r.values.get(y)}).identical() {
		return nil, true
	}

	d, ok := r.algebra.subtract(x, y)
	if ok && len(d) == 0 || r.sameOperation(x, y) {
		return nil, true
	}

	if !ok {
		return nil, false
	}

	if len(r.equation) != 0 && types.Identical(x.Type(), r.operandType) &&
		d.multipleOf(r.equation) {
		return nil, true
	}

	return d, true
}

// Compare the operands of deterministic operations. An opaque evaluation
// has identity only through its original SSA value, even if another call
// has the same target and arguments.
func (r *relation) sameOperation(x, y ssa.Value) bool {
	if r.algebra.left <= 0 || !types.Identical(x.Type(), y.Type()) {
		return false
	}

	r.algebra.left--

	switch a := x.(type) {
	case *ssa.ChangeType:
		b, ok := y.(*ssa.ChangeType)
		return ok && r.agree(a.X, b.X)
	case *ssa.Field:
		b, ok := y.(*ssa.Field)
		return ok && a.Field == b.Field && r.agree(a.X, b.X)
	case *ssa.Call:
		b, ok := y.(*ssa.Call)

		return ok && totalOperation(a) != nil && a.Call.Value == b.Call.Value &&
			slices.EqualFunc(a.Call.Args, b.Call.Args, r.agree)
	}

	return r.sameCalculation(x, y)
}

func (r *relation) agree(x, y ssa.Value) bool {
	d, ok := r.delta(x, y)
	return ok && len(d) == 0
}

func (r *relation) sameCalculation(x, y ssa.Value) bool {
	// Arithmetic on floats can be fused or rounded differently. Even
	// equal concatenations may expose different string backing stores.
	if !totalScalar(x) || !totalScalar(y) ||
		!integerType(x.Type()) && x.Type().Underlying() != types.Typ[types.Bool] {
		return false
	}

	switch a := x.(type) {
	case *ssa.BinOp:
		b, ok := y.(*ssa.BinOp)
		return ok && r.sameBinary(a, b)
	case *ssa.UnOp:
		b, ok := y.(*ssa.UnOp)
		return ok && a.Op == b.Op && r.agree(a.X, b.X)
	case *ssa.Convert:
		b, ok := y.(*ssa.Convert)
		return ok && r.agree(a.X, b.X)
	}

	return false
}

func (r *relation) sameBinary(a, b *ssa.BinOp) bool {
	if a.Op != b.Op {
		return false
	}

	if r.agree(a.X, b.X) && r.agree(a.Y, b.Y) {
		return true
	}

	commutative := []token.Token{
		token.ADD,
		token.MUL,
		token.AND,
		token.OR,
		token.XOR,
		token.EQL,
		token.NEQ,
	}

	return slices.Contains(commutative, a.Op) && r.agree(a.X, b.Y) && r.agree(a.Y, b.X)
}

// Any integer multiple of an equality vanishes at the same word width.
// Solve for the multiplier only when a unit coefficient makes it exact.
func (d linearDelta) multipleOf(eq linearDelta) bool {
	if len(d) != len(eq) {
		return false
	}

	if maps.Equal(d, eq) {
		return true
	}

	// With no unit coefficient, still try the reversed equation.
	factor := negative
	for v, k := range eq {
		if k == 1 || k == negative {
			factor = k * d[v]
			break
		}
	}

	for v, k := range eq {
		if n, present := d[v]; !present || n != k*factor {
			return false
		}
	}

	return true
}

// The direct return can be inside the if or after it. Redirect only
// toward the continuation, since skipping it could discard effects.
func (a alternative) canKeep(keep int) bool {
	return a.direct == nil || !a.guard.switchCase && len(a.direct.Block().Preds) == 1 &&
		a.branch.Block().Succs[keep] != a.direct.Block()
}

// Both versions start on the edge that the redirect changes. The same
// value pairs feed all-input proofs and checks of individual callers.
func (a alternative) compare(
	keep int,
	args arguments,
	visit func(*relation, branchValue) bool,
) bool {
	if !a.canKeep(keep) || len(a.values) > maxOperands {
		return false
	}

	r := onEdge(a.branch, keep == 1, args)
	if a.direct == nil {
		for _, v := range a.values {
			if !visit(&r, v) {
				return false
			}
		}

		return true
	}

	origin := a.branch.Block()
	p := continuation{
		origin:    origin,
		active:    map[*ssa.BasicBlock]bool{origin: true},
		remaining: maxOperands,
		returned: func(r *relation, ret *ssa.Return) bool {
			for i, v := range ret.Results {
				pair := branchValue{result: i}
				pair.sides[1-keep], pair.sides[keep] = a.direct.Results[i], r.algebra.source(v)

				if !visit(r, pair) {
					return false
				}
			}

			return true
		},
	}

	return p.walk(r, origin, origin.Succs[keep])
}

// All paths share a budget. A cycle, an effect or a possible panic on
// any path defeats the comparison, even if all known returns agree.
type continuation struct {
	origin    *ssa.BasicBlock
	active    map[*ssa.BasicBlock]bool
	remaining int
	returned  func(*relation, *ssa.Return) bool
}

func (p *continuation) walk(r relation, prev, b *ssa.BasicBlock) bool {
	p.remaining -= len(b.Instrs) + len(b.Preds)
	if p.remaining < 0 || p.active[b] || !p.origin.Dominates(b) || !r.enter(prev, b) {
		return false
	}

	p.active[b] = true
	defer delete(p.active, b)

	switch last := b.Instrs[len(b.Instrs)-1].(type) {
	case *ssa.Return:
		p.remaining -= len(last.Results)
		return p.remaining >= 0 && p.returned(&r, last)
	case *ssa.Jump:
		return p.walk(r, b, b.Succs[0])
	case *ssa.If:
		take, known := r.values.decide(last)
		if !known {
			return p.walk(r.fork(), b, b.Succs[0]) && p.walk(r, b, b.Succs[1])
		}

		if take {
			return p.walk(r, b, b.Succs[0])
		}

		return p.walk(r, b, b.Succs[1])
	}

	return false
}

func (r relation) fork() relation {
	parent := r.algebra
	r.values = r.values.fork()
	r.algebra = r.values.arithmetic()
	r.algebra.left = parent.left
	r.algebra.aliases = maps.Clone(parent.aliases)

	return r
}

// On a first visit each Phi denotes its incoming value. A backedge
// never reaches this point, so no alias can refer to an older visit.
func (r *relation) enter(prev, b *ssa.BasicBlock) bool {
	edge := slices.Index(b.Preds, prev)
	if edge < 0 {
		return false
	}

	for _, ins := range b.Instrs[:len(b.Instrs)-1] {
		if phi, ok := ins.(*ssa.Phi); ok {
			r.alias(phi, phi.Edges[edge])
		} else if !r.total(ins) {
			return false
		}
	}

	return true
}

// Check the effects of the instructions newly reached on this path.
// A string or map iterator over an empty value cannot enter the loop.
func (r *relation) total(ins ssa.Instruction) bool {
	switch x := ins.(type) {
	case *ssa.Range:
		return r.empty(x.X)
	case *ssa.Next:
		iter, ok := x.Iter.(*ssa.Range)
		if !ok || !r.empty(iter.X) {
			return false
		}

		// Exhaustion defines only ok. The key and value are unspecified.
		r.values.assume(x, fact{fields: map[int]fact{0: zeroFact(types.Typ[types.Bool])}})

		return true
	case *ssa.Lookup:
		return r.nilLookup(x)
	case *ssa.Call:
		return totalOperation(x) != nil || r.emptyCopy(x) || r.nilSize(x)
	}

	return totalOperation(ins, r.values) != nil
}

// Map and channel lengths generally change between reads. A nil
// handle is the exception. A nil pointer to an array still has the
// size of its array type.
func (r *relation) nilSize(call *ssa.Call) bool {
	if !builtinNamed(call, lengthBuiltin) && !builtinNamed(call, "cap") {
		return false
	}

	arg := call.Call.Args[0]
	switch arg.Type().Underlying().(type) {
	case *types.Map, *types.Chan, *types.Slice:
	default:
		return false
	}

	if !r.values.get(arg).IsNil() {
		return false
	}

	r.values.assume(call, zeroFact(call.Type()))

	return true
}

// A nil map always misses, but hashing an interface key can still panic
// if the dynamic value is not comparable. This includes nested fields.
func (r *relation) nilLookup(x *ssa.Lookup) bool {
	m, ok := x.X.Type().Underlying().(*types.Map)
	if !ok || !r.values.get(x.X).IsNil() {
		return false
	}

	switch m.Key().Underlying().(type) {
	case *types.Basic, *types.Chan, *types.Pointer:
	default:
		return false
	}

	r.values.assume(x, zeroFact(x.Type()))

	return true
}

func (r *relation) alias(v, from ssa.Value) {
	if r.algebra.aliases == nil {
		r.algebra.aliases = make(map[ssa.Value]ssa.Value)
	}

	from = r.algebra.source(from)
	r.algebra.aliases[v] = from
	r.values.assume(v, r.values.get(from))
}

func (r *relation) empty(v ssa.Value) bool {
	n, known := r.values.get(v).size().integer()
	return known && n == 0
}

// Appending zero elements preserves the entire destination header.
// Copying zero elements never writes through either slice.
func (r *relation) emptyCopy(call *ssa.Call) bool {
	const operands = 2

	args := call.Call.Args
	if len(args) != operands {
		return false
	}

	if builtinNamed(call, "append") && r.empty(args[1]) {
		r.alias(call, args[0])
		return true
	}

	if builtinNamed(call, "copy") && (r.empty(args[0]) || r.empty(args[1])) {
		r.values.assume(call, zeroFact(call.Type()))
		return true
	}

	return false
}

// Phi values are assigned together at a join. Follow their differences
// in dominance order so that all operands are ready before each use.
// A difference must disappear before an effect, branch, possible panic
// or another Phi, which could read a previous loop iteration.
type changedValues map[ssa.Value]linearDelta

func (c changedValues) converge(join *ssa.BasicBlock) bool {
	pending := make(map[ssa.Instruction]bool)
	for v := range c {
		if !queueUses(v, pending) {
			return false
		}
	}

	remaining := maxOperands

	blocks := []*ssa.BasicBlock{join}
	for len(pending) > 0 && len(blocks) > 0 {
		b := blocks[len(blocks)-1]
		blocks = blocks[:len(blocks)-1]
		remaining -= len(b.Instrs)

		if remaining < 0 || !c.advance(b, pending) {
			return false
		}

		if len(pending) > 0 {
			if len(blocks)+len(b.Dominees()) > remaining {
				return false
			}

			blocks = append(blocks, b.Dominees()...)
		}
	}

	return len(pending) == 0
}

func (c changedValues) advance(b *ssa.BasicBlock, pending map[ssa.Instruction]bool) bool {
	for _, ins := range b.Instrs {
		if !pending[ins] {
			continue
		}

		delete(pending, ins)

		v, ok := ins.(ssa.Value)
		if !ok {
			return false
		}

		d, known := c.propagate(v)
		if !known {
			return false
		}

		if len(d) > 0 {
			if !queueUses(v, pending) {
				return false
			}

			c[v] = d
		}
	}

	return true
}

func queueUses(v ssa.Value, pending map[ssa.Instruction]bool) bool {
	if v.Referrers() == nil || len(*v.Referrers()) > maxOperands-len(pending) {
		return false
	}

	for _, use := range *v.Referrers() {
		if _, phi := use.(*ssa.Phi); phi {
			return false
		}

		pending[use] = true
	}

	return true
}

func (c changedValues) propagate(v ssa.Value) (linearDelta, bool) {
	d := make(linearDelta)

	switch x := v.(type) {
	case *ssa.UnOp:
		if x.Op == token.SUB {
			d.include(c[x.X], negative)
			return d, true
		}
	case *ssa.BinOp:
		if k, ok := additiveScale(x.Op); ok {
			d.include(c[x.X], 1)
			d.include(c[x.Y], k)

			return d, true
		}

		if x.Op == token.EQL || x.Op == token.NEQ {
			return nil, maps.Equal(c[x.X], c[x.Y])
		}

		return c.scaled(x)
	}

	return nil, false
}

func (c changedValues) scaled(x *ssa.BinOp) (linearDelta, bool) {
	arg, k := x.X, x.Y
	if _, ok := arg.(*ssa.Const); ok {
		arg, k = k, arg
	}

	literal, ok := k.(*ssa.Const)
	if !ok {
		return nil, false
	}

	n, known := word(literal.Value)
	if !known {
		return nil, false
	}

	if x.Op == token.MUL {
		d := make(linearDelta)
		d.include(c[arg], n)

		return d, true
	}

	if x.Op == token.AND {
		// If every coefficient is divisible by 2^k then the low k
		// bits agree for every substitution, even across a wrap.
		for _, term := range c[arg] {
			if bits.TrailingZeros64(term) < bits.Len64(n) {
				return nil, false
			}
		}

		return nil, true
	}

	return nil, false
}

// A formula crossing a call boundary may mention only its own scalar
// parameters. Two invocations must never share a symbol for an opaque
// call, an address, a capture or a previous iteration inside the callee.
func (p bindings) returnFormula(v ssa.Value) linearDelta {
	if !integerType(v.Type()) {
		return nil
	}

	a := p.arithmetic()

	form := make(linearDelta)
	if !a.expand(form, v, 1) || len(form) == 0 {
		return nil
	}

	for x := range form {
		if x == nil {
			continue
		}

		param, ok := x.(*ssa.Parameter)
		if !ok || param.Parent() != v.Parent() || !integerType(x.Type()) {
			return nil
		}
	}

	return form
}

// Rebind each coefficient to this call's actual expression. A formal
// parameter reused at a different call has no identity in the caller.
func (p bindings) applyFormula(
	v ssa.Value,
	call *ssa.Call,
	fn *ssa.Function,
	form linearDelta,
) fact {
	a := p.arithmetic()
	out := make(linearDelta)
	out.add(nil, form[nil])

	for i, param := range fn.Params {
		if k := form[param]; k != 0 && !a.expand(out, call.Call.Args[i], k) {
			return fact{}
		}
	}

	if x := out.literal(v.Type()); x.known() {
		return x
	}

	p.formulas[v] = out

	return fact{}
}

func (d linearDelta) literal(t types.Type) fact {
	n, constantTerm := d[nil]
	if len(d) > 1 || len(d) == 1 && !constantTerm {
		return fact{}
	}

	if t.Underlying().(*types.Basic).Info()&types.IsUnsigned != 0 {
		return portableInteger(constant.MakeUint64(n), t)
	}

	return portableInteger(constant.MakeInt64(int64(n)), t)
}

func (p bindings) binary(x *ssa.BinOp) fact {
	left, right := p.get(x.X), p.get(x.Y)

	value := evaluateBinary(x, left, right)
	if value.known() || !integerType(x.X.Type()) {
		return value
	}

	a := p.arithmetic()
	if comparisonOp(x.Op) {
		return a.compare(x)
	}

	d := make(linearDelta)
	if !a.linear(d, x, 1) {
		return fact{}
	}

	return d.literal(x.Type())
}

// Subtraction preserves equality modulo the operand width. The sign of
// the difference cannot establish ordering when either input can wrap.
func (a *algebra) compare(x *ssa.BinOp) fact {
	diff, ok := a.subtract(x.X, x.Y)
	if !ok {
		return fact{}
	}

	if len(diff) == 0 {
		return truth(x.Op == token.EQL || x.Op == token.LEQ || x.Op == token.GEQ)
	}

	if (x.Op == token.EQL || x.Op == token.NEQ) && diff.literal(x.X.Type()).Value != nil {
		return truth(x.Op == token.NEQ)
	}

	return fact{}
}
