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

// Facts are immutable, so a struct assignment copies its fields even when a
// fork later writes to one of them. The zero fact is unknown. A Go zero value
// is different: its omitted fields are known zeros, including slice lengths.
type shape struct {
	upper  int
	kind   shapeKind
	n      int
	fields map[int]shape
	base   *ssa.Alloc
	method *ssa.Function
	item   int
}

type shapeKind uint8

const (
	unknown shapeKind = iota
	zero
	scalar
	list
	record
	boundedList
	partial
	boundMethod
	interval
)

func integer(n int) shape {
	if n == 0 {
		return shape{kind: zero}
	}

	return shape{kind: scalar, n: n}
}

func boolean(value bool) shape {
	if value {
		return integer(1)
	}

	return integer(0)
}

func (v shape) numeric() bool { return v.kind == scalar || v.kind == zero }

func (v shape) field(index int) shape {
	if field, ok := v.fields[index]; ok {
		return field
	}

	if v.kind == zero || v.kind == record {
		return shape{kind: zero}
	}

	return shape{}
}

func (v shape) with(index int, field shape) shape {
	if v.kind == zero {
		v.kind = record
	}

	if v.kind == unknown {
		v.kind = partial
	}

	v.item = 0

	v.fields = maps.Clone(v.fields)
	if v.fields == nil {
		v.fields = make(map[int]shape)
	}

	v.fields[index] = field

	return v
}

func (v shape) length() shape {
	if v.kind == boundedList {
		return shape{kind: interval, n: v.n, upper: v.upper}
	}

	if v.kind == list || v.kind == zero {
		return integer(v.n)
	}

	return shape{}
}

func constantShape(c *ssa.Const) shape {
	if c.Value == nil || (c.Value.Kind() == constant.String && constant.StringVal(c.Value) == "") {
		return shape{kind: zero}
	}

	if c.Value.Kind() == constant.Bool {
		return boolean(constant.BoolVal(c.Value))
	}

	if c.Value.Kind() == constant.Int {
		n, ok := constant.Int64Val(c.Value)
		if ok && math.MinInt32 <= n && n <= math.MaxInt32 {
			return integer(int(n))
		}
	}

	return shape{}
}

func comparisonOp(op token.Token) bool {
	comparisons := []token.Token{token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ}
	return slices.Contains(comparisons, op)
}

func compare(op token.Token, x, y shape) shape {
	if !x.numeric() || !y.numeric() {
		return shape{}
	}

	if !comparisonOp(op) {
		return shape{}
	}

	return boolean(
		constant.Compare(constant.MakeInt64(int64(x.n)), op, constant.MakeInt64(int64(y.n))),
	)
}

// Limit arithmetic to Go int and values that fit even on 32-bit targets.
func binary(op *ssa.BinOp, x, y shape) shape {
	if op.Op != token.ADD && op.Op != token.SUB {
		return compare(op.Op, x, y)
	}

	if !x.numeric() || !y.numeric() || op.Type().Underlying() != types.Typ[types.Int] {
		return shape{}
	}

	n := int64(x.n)
	if op.Op == token.ADD {
		n += int64(y.n)
	} else {
		n -= int64(y.n)
	}

	if n < math.MinInt32 || n > math.MaxInt32 {
		return shape{}
	}

	return integer(int(n))
}

func sliceShape(source shape, low, high shape) shape {
	if !source.length().numeric() || !low.numeric() || !high.numeric() ||
		low.n < 0 || low.n > high.n || high.n > source.n {
		return shape{}
	}

	out := shape{kind: list, n: high.n - low.n, base: source.base}
	if len(source.fields) > 0 {
		out.fields = make(map[int]shape)
		for i, element := range source.fields {
			if i >= low.n && i < high.n {
				out.fields[i-low.n] = element
			}
		}
	}

	return out
}

func (v shape) bounds() (int, int, bool) {
	if v.kind == interval {
		return v.n, v.upper, true
	}

	return v.n, v.n, v.numeric()
}

// Capping a range with a positive lower bound produces exactly one.
// In particular, keep the possibility of zero if the scorer can return it.
func (v shape) capAtOne() shape {
	lo, hi, ok := v.bounds()
	switch {
	case !ok:
		// Even an opaque int is at most one after the cap. A negative
		// value is still possible.
		return shape{kind: interval, n: math.MinInt, upper: 1}
	case lo >= 1:
		return integer(1)
	case hi <= 1:
		return v
	default:
		return shape{kind: interval, n: lo, upper: 1}
	}
}

func (v shape) containsIndex(index shape) bool {
	return v.kind == list && index.numeric() && index.n >= 0 && index.n < v.n
}

// Join alternative return paths. A length bound is enough to disprove an
// equality in a test. It is not an exact length for unrolling another loop.
func (f *frame) join(a, b shape) shape {
	f.query.steps--
	if f.query.steps < 0 {
		return shape{}
	}

	if a.container() && b.container() && (a.kind != zero || b.kind != zero) {
		return f.joinFields(a, b)
	}

	// Merging two possible backings loses their identities. An escape
	// of the joined value could mutate either, even through another alias.
	f.invalidate(a)
	f.invalidate(b)

	x, y, aNum := a.bounds()

	u, v, bNum := b.bounds()
	if aNum && bNum {
		lo, hi := min(x, u), max(y, v)
		if lo == hi {
			return integer(lo)
		}

		return shape{kind: interval, n: lo, upper: hi}
	}

	return joinLengths(a, b)
}

func joinLengths(a, b shape) shape {
	x, y, ok := a.length().bounds()

	u, v, other := b.length().bounds()
	if !ok || !other {
		return shape{}
	}

	lo, hi := min(x, u), max(y, v)
	if lo == hi {
		return shape{kind: list, n: lo}
	}

	return shape{kind: boundedList, n: lo, upper: hi}
}

func (f *frame) joinFields(a, b shape) shape {
	out := shape{kind: record, fields: make(map[int]shape)}
	if a.kind == partial || b.kind == partial {
		out.kind = partial
	}

	for i, elem := range a.fields {
		out.fields[i] = f.join(elem, b.field(i))
	}

	for i, elem := range b.fields {
		if _, ok := out.fields[i]; !ok {
			out.fields[i] = f.join(a.field(i), elem)
		}
	}

	return out
}

func (v shape) container() bool { return v.kind == zero || v.kind == record || v.kind == partial }

func appendShape(dst, src shape) shape {
	if !dst.length().numeric() || !src.length().numeric() || dst.n > math.MaxInt32-src.n {
		return shape{}
	}
	// An append can reuse either shared storage or a fresh array. The length
	// survives in both cases. Avoid inferring anything about shared elements.
	return shape{kind: list, n: dst.n + src.n}
}
