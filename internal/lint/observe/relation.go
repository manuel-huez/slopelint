package observe

import (
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"math"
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
	values map[ssa.Value]fact
	calls  map[ssa.Value]linearDelta
	left   int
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
			v = arg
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

func singleUse(v ssa.Value, x fact, inputs map[ssa.Value]fact) bindings {
	p := newBindings(nil)
	p.oneUse = true
	maps.Copy(p.values, inputs)
	p.values[v] = x

	return p
}

func onEdge(b *ssa.If, taken bool) relation {
	p := singleUse(b.Cond, truth(taken), nil)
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

// len describes a fixed string or slice header. An empty slice
// may still be non-nil. Map and channel lengths are mutable.
func (p bindings) assume(v ssa.Value, x fact) {
	p.values[v] = x

	call, ok := v.(*ssa.Call)
	if !ok {
		return
	}

	arg := lengthOperand(call)

	n, known := x.integer()
	if arg == nil || !known || n < 0 || n == math.MaxInt64 {
		return
	}

	if n == 0 && arg.Type().Underlying() == types.Typ[types.String] {
		p.values[arg] = textFact("")
		return
	}

	p.values[arg] = fact{length: n + 1}
}

func (r *relation) delta(x, y ssa.Value) (linearDelta, bool) {
	if sameValue(x, y) || (results{r.values.get(x), r.values.get(y)}).identical() {
		return nil, true
	}

	d, ok := r.algebra.subtract(x, y)
	if !ok || len(d) == 0 || len(r.equation) == 0 || !types.Identical(x.Type(), r.operandType) {
		return d, ok
	}

	if maps.Equal(d, r.equation) {
		return nil, true
	}

	if len(d) == len(r.equation) {
		for v, k := range d {
			if r.equation[v] != -k {
				return d, true
			}
		}

		return nil, true
	}

	return d, true
}

func (a alternative) preserves(keep int) bool {
	r := onEdge(a.branch, keep == 1)
	changes := make(changedValues)

	for _, value := range a.values {
		d, ok := r.delta(value.sides[0], value.sides[1])
		if !ok {
			return false
		}

		if len(d) == 0 {
			continue
		}

		if value.join == nil {
			return false
		}

		changes[value.join] = d
	}

	return len(changes) == 0 || changes.converge(a.values[0].join.Block())
}

// Phi values are assigned together at a join. An intermediate difference
// is harmless only if it disappears before every effect, branch, possible
// panic or use outside this block. Do not equate different loop iterations.
type changedValues map[ssa.Value]linearDelta

func (c changedValues) converge(join *ssa.BasicBlock) bool {
	if len(join.Instrs) > maxOperands {
		return false
	}

	pending := make(map[ssa.Instruction]bool)
	for v := range c {
		if !queueUses(v, join, pending) {
			return false
		}
	}

	for _, ins := range join.Instrs {
		if !pending[ins] {
			continue
		}

		v, ok := ins.(ssa.Value)
		if !ok {
			return false
		}

		d, known := c.propagate(v)
		if !known {
			return false
		}

		if len(d) > 0 {
			if !queueUses(v, join, pending) {
				return false
			}

			c[v] = d
		}
	}

	return true
}

func queueUses(v ssa.Value, b *ssa.BasicBlock, pending map[ssa.Instruction]bool) bool {
	if v.Referrers() == nil || len(*v.Referrers()) > maxOperands {
		return false
	}

	for _, use := range *v.Referrers() {
		if _, phi := use.(*ssa.Phi); phi || use.Block() != b {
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

// Follow the continuation only while the original edge implies a single
// path. This includes the zero-iteration path of a range. Every instruction
// we add to that execution must terminate without an effect or a panic.
type continuation struct {
	relation
	aliases map[ssa.Value]ssa.Value
}

func (a alternative) bypass(d Routine, edits *choices) Gap {
	if a.guard.switchCase || len(a.early.Block().Preds) != 1 {
		return Gap{}
	}

	keep := 0
	if a.branch.Block().Succs[0] == a.early.Block() {
		keep = 1
	}

	path := continuation{relation: onEdge(a.branch, keep == 1)}
	if !path.repeats(a, keep) {
		return Gap{}
	}

	edits.record(keep, equivalentProof)

	return d.equalResults(a, keep)
}

func (p *continuation) repeats(a alternative, keep int) bool {
	origin := a.branch.Block()
	prev, b := origin, origin.Succs[keep]
	remaining := maxOperands

	visited := map[*ssa.BasicBlock]bool{origin: true}
	for !visited[b] && origin.Dominates(b) {
		visited[b] = true

		remaining -= len(b.Instrs) + len(b.Preds)
		if remaining < 0 || !p.enter(prev, b) {
			return false
		}

		last := b.Instrs[len(b.Instrs)-1]
		switch x := last.(type) {
		case *ssa.Return:
			return p.matches(a.early, x)
		case *ssa.If:
			take, known := p.values.decide(x)
			if !known {
				return false
			}

			prev = b

			b = b.Succs[0]
			if !take {
				b = prev.Succs[1]
			}
		case *ssa.Jump:
			prev, b = b, b.Succs[0]
		default:
			return false
		}
	}

	return false
}

// A Phi on the first visit denotes its incoming value, even if the
// value is opaque. Never apply this to an edge that may be a backedge.
func (p *continuation) enter(prev, b *ssa.BasicBlock) bool {
	edge := slices.Index(b.Preds, prev)
	for _, ins := range b.Instrs[:len(b.Instrs)-1] {
		phi, ok := ins.(*ssa.Phi)
		if !ok {
			if totalOperation(ins) == nil {
				return false
			}

			continue
		}

		if edge < 0 {
			return false
		}

		if p.aliases == nil {
			p.aliases = make(map[ssa.Value]ssa.Value)
		}

		from := p.source(phi.Edges[edge])
		p.aliases[phi] = from
		p.values.assume(phi, p.values.get(from))
	}

	return true
}

func (p *continuation) source(v ssa.Value) ssa.Value {
	if from := p.aliases[v]; from != nil {
		return from
	}

	return v
}

func (p *continuation) matches(orig, alt *ssa.Return) bool {
	for i, v := range orig.Results {
		diff, ok := p.delta(v, p.source(alt.Results[i]))
		if !ok || len(diff) != 0 {
			return false
		}
	}

	return true
}
