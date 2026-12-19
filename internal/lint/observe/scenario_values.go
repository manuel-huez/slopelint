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

// Preserve facts about copied values only. A slice's length is copied by
// value. A map's size, array contents behind a pointer and field writes
// through aliases are not stable across calls.
type fact struct {
	Input
	length     int64 // length + 1, or zero if unknown
	fields     map[int]fact
	zeroFields bool
}

func exactFact(v constant.Value) fact {
	return fact{Input: scalarInput(v)}
}

func truth(b bool) fact { return exactFact(constant.MakeBool(b)) }

func (v fact) known() bool {
	return v.literal != "" || v.NonNil || v.length != 0 || v.zeroFields || len(v.fields) > 0
}

func (v fact) same(other fact) bool {
	// A helper can return two copies of the same nested record at
	// each level. Bound the work even when comparing cached inputs.
	remaining := instructionBudget
	return v.equal(other, &remaining)
}

func (v fact) equal(other fact, remaining *int) bool {
	if *remaining == 0 {
		return false
	}

	*remaining--

	return v.literal == other.literal && v.NonNil == other.NonNil && v.length == other.length &&
		v.zeroFields == other.zeroFields &&
		maps.EqualFunc(
			v.fields,
			other.fields,
			func(a, b fact) bool { return a.equal(b, remaining) },
		)
}

// A disagreement in one result field must not hide an independent
// guarantee on another. Missing fields are implicit zeroes only when
// both incoming records have that guarantee.
func (v fact) common(other fact) fact {
	if v.same(other) {
		return v
	}

	out := fact{
		NonNil:     v.NonNil && other.NonNil,
		zeroFields: v.zeroFields && other.zeroFields,
	}
	if v.length == other.length {
		out.length = v.length
	}

	if len(v.fields)+len(other.fields) > 0 {
		out.fields = make(map[int]fact)
		if out.zeroFields {
			for i := range other.fields {
				out.fields[i] = fact{}
			}
		}

		// A large nested value must not consume a sibling's allowance
		// depending on the iteration order of this map.
		for i, x := range v.fields {
			remaining := instructionBudget / len(v.fields)
			if x.known() && x.equal(other.fields[i], &remaining) {
				out.fields[i] = x
			} else if out.zeroFields {
				out.fields[i] = fact{}
			}
		}
	}

	return out
}

func (v fact) boolean() (bool, bool) {
	if v.Value == nil || v.Value.Kind() != constant.Bool {
		return false, false
	}

	return constant.BoolVal(v.Value), true
}

func (v fact) size() fact {
	switch {
	case v.IsNil():
		return exactFact(constant.MakeInt64(0))
	case v.length > 0:
		return exactFact(constant.MakeInt64(v.length - 1))
	case v.Value != nil && v.Value.Kind() == constant.String:
		return exactFact(constant.MakeInt64(int64(len(constant.StringVal(v.Value)))))
	}

	return fact{}
}

func (v fact) integer() (int64, bool) {
	if v.Value == nil || v.Value.Kind() != constant.Int {
		return 0, false
	}

	return constant.Int64Val(v.Value)
}

// Repeated concatenation can grow exponentially in a short function.
// A larger intermediate loses precision instead of becoming a new literal.
const stringBudget = 4096

func (v fact) text() (string, bool) {
	if v.Value == nil || v.Value.Kind() != constant.String {
		return "", false
	}

	s := constant.StringVal(v.Value)

	return s, len(s) <= stringBudget
}

func textFact(s string) fact { return exactFact(constant.MakeString(s)) }

func (p bindings) stringIndex(x *ssa.Index) fact {
	if x.X.Type().Underlying() != types.Typ[types.String] {
		return fact{}
	}

	text, ok := p.get(x.X).text()
	if !ok {
		return fact{}
	}

	i, ok := p.get(x.Index).integer()
	if !ok || i < 0 || i >= int64(len(text)) {
		return fact{}
	}

	return exactFact(constant.MakeInt64(int64(text[i])))
}

func concat(a, b fact) fact {
	s, ok := a.text()

	t, valid := b.text()
	if !ok || !valid || len(s)+len(t) > stringBudget {
		return fact{}
	}

	return textFact(s + t)
}

type arguments []fact

func (a arguments) same(other arguments) bool {
	return slices.EqualFunc(a, other, fact.same)
}

// Each invocation reuses its bindings across reachable blocks.
// Only instructions whose inputs are immutable can have a nonempty fact.
// An unknown Phi edge (including a loop backedge) vetoes an exact join.
type bindings struct {
	values  map[ssa.Value]fact
	locals  map[*ssa.Alloc]*localRecord
	returns *returnFacts
	depth   int
	oneUse  bool // A replacement may apply to only one execution of an instruction.
}

func newBindings(returns *returnFacts) bindings {
	return bindings{
		values:  make(map[ssa.Value]fact),
		locals:  make(map[*ssa.Alloc]*localRecord),
		returns: returns,
	}
}

func (p bindings) get(v ssa.Value) fact {
	if v == nil {
		return fact{}
	}

	if value, ok := p.values[v]; ok {
		return value
	}

	if p.depth >= instructionBudget {
		return fact{}
	}

	p.depth++
	p.values[v] = fact{}
	value := p.compute(v)
	p.values[v] = value

	return value
}

func (p bindings) compute(v ssa.Value) fact {
	switch x := v.(type) {
	case *ssa.Const:
		return constantFact(x)
	case *ssa.ChangeType:
		return p.get(x.X)
	case *ssa.Convert:
		return portableInteger(p.get(x.X).Value, x.Type())
	case *ssa.BinOp:
		return evaluateBinary(x, p.get(x.X), p.get(x.Y))
	case *ssa.Field:
		return p.get(x.X).field(x.Field, x.Type())
	case *ssa.Index:
		return p.stringIndex(x)
	case *ssa.UnOp:
		return p.unary(x)
	case *ssa.Call, *ssa.Extract:
		return p.result(v)
	case *ssa.Phi:
		return p.join(x)
	default:
		return p.reference(v)
	}
}

func (p bindings) unary(x *ssa.UnOp) fact {
	if x.Op == token.MUL {
		return p.load(x)
	}

	if x.Op == token.SUB {
		if v := p.get(x.X).Value; v != nil && v.Kind() == constant.Int {
			return portableInteger(constant.UnaryOp(token.SUB, v, 0), x.Type())
		}
	}

	if x.Op == token.NOT {
		if b, ok := p.get(x.X).boolean(); ok {
			return truth(!b)
		}
	}

	return fact{}
}

func constantFact(c *ssa.Const) fact {
	if c.IsNil() {
		return fact{literal: nilLiteral}
	}

	if c.Value == nil {
		return zeroFact(c.Type())
	}

	if scalarLiteral(c.Value) != "" {
		return exactFact(c.Value)
	}

	return fact{}
}

func (p bindings) join(phi *ssa.Phi) fact {
	// A backedge can read the previous iteration's result. The current
	// replacement cannot describe that result. The forward use walk
	// binds an incoming value explicitly when it crosses a Phi.
	if p.oneUse {
		return fact{}
	}

	var value fact

	first := true

	for i, v := range phi.Edges {
		if !p.possibleEdge(phi.Block().Preds[i], phi.Block()) {
			continue
		}

		if first {
			value = p.get(v)
			first = false
		} else {
			value = value.common(p.get(v))
		}

		if !value.known() {
			break
		}
	}

	return value
}

// A short-circuit expression often has more than two incoming values.
// Only exclude an edge contradicted by a known decision on every path
// into it. Stop at a merge. Unclassified and cyclic paths remain possible.
func (p bindings) possibleEdge(from, to *ssa.BasicBlock) bool {
	for range len(from.Parent().Blocks) {
		if b, ok := from.Instrs[len(from.Instrs)-1].(*ssa.If); ok {
			take, known := p.decide(b)
			if known && from.Succs[0] != from.Succs[1] && take != (from.Succs[0] == to) {
				return false
			}
		}

		if len(from.Preds) != 1 {
			break
		}

		from, to = from.Preds[0], from
	}

	return true
}

func (p bindings) decide(b *ssa.If) (bool, bool) {
	v, known := p.get(b.Cond).boolean()
	if p.returns != nil && p.returns.replay != nil {
		return p.returns.replay.decision(b, v, known)
	}

	return v, known
}

func (p bindings) reference(v ssa.Value) fact {
	value := fact{NonNil: true}

	switch x := v.(type) {
	case *ssa.MakeInterface:
		// In the generic body, T can itself be instantiated by a nil interface.
		if types.IsInterface(x.X.Type()) {
			return fact{}
		}
	case *ssa.Alloc,
		*ssa.Function,
		*ssa.MakeClosure,
		*ssa.MakeChan,
		*ssa.MakeMap,
		*ssa.Global:
	case *ssa.MakeSlice:
		if n, ok := p.get(x.Len).integer(); ok && n >= 0 && n < math.MaxInt64 {
			value.length = n + 1
		}
	case *ssa.Slice:
		return p.slice(x)
	default:
		return fact{}
	}

	return value
}

func (p bindings) slice(x *ssa.Slice) fact {
	v := p.get(x.X)
	hi := v.size()

	if ptr, ok := x.X.Type().Underlying().(*types.Pointer); ok {
		if a, ok := ptr.Elem().Underlying().(*types.Array); ok {
			hi = exactFact(constant.MakeInt64(a.Len()))
			v.NonNil = true
		}
	}

	out := fact{NonNil: v.NonNil}
	if v.IsNil() {
		return v
	}

	if x.High != nil {
		hi = p.get(x.High)
	}

	low := int64(0)

	if x.Low != nil {
		n, ok := p.get(x.Low).integer()
		if !ok || n < 0 {
			return out
		}

		low = n
	}

	n, ok := hi.integer()
	if !ok || n < low || n == math.MaxInt64 {
		return out
	}

	return v.subslice(low, n)
}

func (v fact) subslice(low, high int64) fact {
	if text, ok := v.text(); ok {
		if high > int64(len(text)) {
			return fact{}
		}

		return textFact(text[low:high])
	}

	return fact{NonNil: v.NonNil || high > 0, length: high - low + 1}
}

func evaluateBinary(x *ssa.BinOp, a, b fact) fact {
	op := x.Op
	if a.IsNil() || b.IsNil() {
		return nilComparison(op, a, b)
	}

	if a.Value == nil || b.Value == nil || a.Value.Kind() != b.Value.Kind() {
		return fact{}
	}

	if comparisonOp(op) {
		return truth(constant.Compare(a.Value, op, b.Value))
	}

	if op == token.ADD && a.Value.Kind() == constant.String {
		return concat(a, b)
	}

	return intArithmetic(x, a, b)
}

func nilComparison(op token.Token, a, b fact) fact {
	if op != token.EQL && op != token.NEQ {
		return fact{}
	}

	if a.IsNil() && b.IsNil() {
		return truth(op == token.EQL)
	}

	if a.NonNil || b.NonNil {
		return truth(op == token.NEQ)
	}

	return fact{}
}

// Fold integer arithmetic and conversions only when the exact result
// fits the destination on every Go target. Truncation and overflow lose
// precision instead of silently adopting the analyzer's word size.
func intArithmetic(x *ssa.BinOp, a, b fact) fact {
	op := x.Op
	if a.Value.Kind() != constant.Int || op == token.SHL || op == token.SHR {
		return fact{}
	}

	if op == token.QUO || op == token.REM {
		if constant.Sign(b.Value) == 0 {
			return fact{}
		}

		if op == token.QUO {
			op = token.QUO_ASSIGN
		}
	}

	return portableInteger(constant.BinaryOp(a.Value, op, b.Value), x.Type())
}

var narrowWords = types.SizesFor("gc", "386")

func portableInteger(value constant.Value, typ types.Type) fact {
	b, ok := typ.Underlying().(*types.Basic)
	if !ok || b.Info()&types.IsInteger == 0 || value == nil || value.Kind() != constant.Int {
		return fact{}
	}

	const bitsPerByte = 8

	bits := int(narrowWords.Sizeof(b)) * bitsPerByte
	magnitude := value

	if b.Info()&types.IsUnsigned == 0 {
		bits--
		// A negative signed value fits when its complement fits in the
		// remaining bits. This includes the smallest signed value.
		if constant.Sign(value) < 0 {
			magnitude = constant.UnaryOp(token.XOR, value, 0)
		}
	}

	if constant.Sign(magnitude) < 0 || constant.BitLen(magnitude) > bits {
		return fact{}
	}

	return exactFact(value)
}
