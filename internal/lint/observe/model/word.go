// Package model checks Go branch edits by asking for an input on which
// two copies of the same SSA function disagree.
package model

import (
	"go/constant"
	"go/token"
	"go/types"
	"math/bits"
	"slices"
	"strconv"

	"github.com/go-air/gini/logic"
	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Bits are indexed from the least significant bit. Never use mathematical
// integer identities across a conversion or a possible machine overflow.
type word []z.Lit

type circuit struct {
	*logic.C
	intBits int
	native  bool
	inputs  []word
}

const (
	byteBits  = 8
	shortBits = 16
	smallBits = 32
	largeBits = 64
)

func (c *circuit) width(t types.Type) int {
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return 0
	}

	if b.Info()&types.IsBoolean != 0 {
		return 1
	}

	if b.Info()&types.IsInteger == 0 || b.Info()&types.IsUntyped != 0 {
		return 0
	}

	if b.Kind() == types.Int || b.Kind() == types.Uint || b.Kind() == types.Uintptr {
		c.native = true
		return c.intBits
	}

	return byteBits * int(types.SizesFor("gc", "amd64").Sizeof(b))
}

func signed(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0 && b.Info()&types.IsUnsigned == 0
}

// A constant must be representable before it enters the circuit. Only
// run-time conversions can discard high bits in Go.
func number(v constant.Value, width int, t types.Type) (uint64, bool) {
	if v == nil || width == 0 {
		return 0, false
	}

	if width == 1 && v.Kind() == constant.Bool {
		if constant.BoolVal(v) {
			return 1, true
		}

		return 0, true
	}

	if v.Kind() != constant.Int || width == 1 {
		return 0, false
	}

	if signed(t) {
		n, ok := constant.Int64Val(v)
		shift := largeBits - width

		return uint64(n), ok && n<<shift>>shift == n
	}

	n, ok := constant.Uint64Val(v)

	return n, ok && n>>width == 0
}

func (c *circuit) literal(n uint64, width int) word {
	out := make(word, width)
	for i := range out {
		out[i] = c.F
		if n&(1<<i) != 0 {
			out[i] = c.T
		}
	}

	return out
}

func (c *circuit) variable(width int) word {
	out := make(word, width)
	for i := range out {
		out[i] = c.Lit()
	}

	if width > 1 {
		c.inputs = append(c.inputs, out)
	}

	return out
}

func (c *circuit) convert(v word, width int, extend bool) word {
	if width <= len(v) {
		return v[:width]
	}

	fill := c.F
	if extend {
		fill = v[len(v)-1]
	}

	out := make(word, width)
	copy(out, v)

	for i := len(v); i < width; i++ {
		out[i] = fill
	}

	return out
}

func (c *circuit) selectBits(cond z.Lit, yes, no word) word {
	if cond == c.T || slices.Equal(yes, no) {
		return yes
	}

	if cond == c.F {
		return no
	}

	out := make(word, len(yes))
	for i, y := range yes {
		if y == no[i] {
			out[i] = y
		} else {
			out[i] = c.Choice(cond, y, no[i])
		}
	}

	return out
}

func (c *circuit) different(a, b word) z.Lit {
	if len(a) != len(b) {
		return c.T
	}

	diff := c.F

	for i, x := range a {
		if x != b[i] {
			diff = c.Or(diff, c.Xor(x, b[i]))
		}
	}

	return diff
}

func (c *circuit) less(a, b word, signed bool) z.Lit {
	less := c.F

	for i, x := range a {
		y := b[i]
		if signed && i == len(a)-1 {
			x, y = x.Not(), y.Not()
		}

		if x != y {
			less = c.Choice(c.Xor(x, y), y, less)
		}
	}

	return less
}

// Ripple carries are discarded exactly at the Go operand width.
func (c *circuit) sum(a, b word, op token.Token) word {
	carry := c.F
	if op == token.SUB {
		carry = c.T
	}

	out := make(word, len(a))
	for i, x := range a {
		y := b[i]
		if op == token.SUB {
			y = y.Not()
		}

		xy := c.Xor(x, y)
		out[i] = c.Xor(xy, carry)
		carry = c.Or(c.And(x, y), c.And(xy, carry))
	}

	return out
}

func (c *circuit) binary(x *ssa.BinOp, a, b word) word {
	// Only integer and comparison operators can reach this expression.
	//exhaustive:ignore
	switch x.Op {
	case token.ADD, token.SUB:
		return c.sum(a, b, x.Op)
	case token.MUL:
		if _, ok := x.X.(*ssa.Const); ok {
			a, b = b, a
		}

		return c.product(a, b)
	case token.QUO, token.REM:
		return c.division(x, a)
	case token.EQL, token.NEQ:
		diff := c.different(a, b)
		if x.Op == token.EQL {
			diff = diff.Not()
		}

		return word{diff}
	case token.GTR, token.LEQ:
		return c.ordered(b, a, x)
	case token.LSS, token.GEQ:
		return c.ordered(a, b, x)
	default:
		return c.bitwise(x.Op, a, b)
	}
}

// Keep only the low Go-width bits of every partial product. A wide product
// of two unknown words would consume most of a circuit on its own.
func (c *circuit) product(a, b word) word {
	out := c.literal(0, len(a))
	for i, bit := range b {
		if bit == c.F {
			continue
		}

		if bit != c.T && len(a) > shortBits {
			return nil
		}

		part := make(word, len(a)-i)
		for j := range part {
			part[j] = c.And(bit, a[j])
		}

		copy(out[i:], c.sum(out[i:], part, token.ADD))
	}

	return out
}

// Division by a fixed power of two cannot panic. For negative dividends,
// add the discarded-bit mask before the shift so Go truncates toward zero.
func (c *circuit) division(x *ssa.BinOp, a word) word {
	k, ok := x.Y.(*ssa.Const)
	if !ok {
		return nil
	}

	n, ok := number(k.Value, len(a), k.Type())
	if !ok {
		return nil
	}

	negative := constant.Sign(k.Value) < 0
	if negative {
		n = -n
	}

	if bits.OnesCount64(n) != 1 {
		return nil
	}

	adjusted := a
	if signed(x.X.Type()) {
		bias := c.selectBits(a[len(a)-1], c.literal(n-1, len(a)), c.literal(0, len(a)))
		adjusted = c.sum(a, bias, token.ADD)
	}

	d := bits.TrailingZeros64(n)

	q := c.shifted(adjusted, d, token.SHR, x.X.Type())
	if x.Op == token.REM {
		return c.sum(a, c.shifted(q, d, token.SHL, x.X.Type()), token.SUB)
	}

	if negative {
		return c.sum(c.literal(0, len(a)), q, token.SUB)
	}

	return q
}

func (c *circuit) shift(x *ssa.BinOp, a, count word) word {
	t := x.X.Type()

	if k, ok := x.Y.(*ssa.Const); ok {
		n, valid := constant.Uint64Val(k.Value)
		if !valid {
			return nil
		}

		return c.shifted(a, int(min(n, uint64(len(a)))), x.Op, t)
	}

	// A negative shift panics. Unsigned counts can exceed the word width
	// and must never wrap around modulo that width.
	if c.width(x.Y.Type()) == 0 || signed(x.Y.Type()) {
		return nil
	}

	for i, bit := range count {
		if 1<<i >= len(a) {
			return c.selectBits(c.Ors(count[i:]...), c.shifted(a, len(a), x.Op, t), a)
		}

		a = c.selectBits(bit, c.shifted(a, 1<<i, x.Op, t), a)
	}

	return a
}

func (c *circuit) shifted(a word, d int, op token.Token, t types.Type) word {
	if op == token.SHL {
		return append(c.literal(0, d), a[:len(a)-d]...)
	}

	fill := c.F
	if signed(t) {
		fill = a[len(a)-1]
	}

	out := make(word, len(a))

	copied := copy(out, a[d:])
	for i := copied; i < len(out); i++ {
		out[i] = fill
	}

	return out
}

func (c *circuit) ordered(a, b word, x *ssa.BinOp) word {
	less := c.less(a, b, signed(x.X.Type()))
	if x.Op == token.GEQ || x.Op == token.LEQ {
		less = less.Not()
	}

	return word{less}
}

var gates = map[token.Token]func(*logic.C, z.Lit, z.Lit) z.Lit{
	token.AND: (*logic.C).And, token.OR: (*logic.C).Or, token.XOR: (*logic.C).Xor,
}

func (c *circuit) bitwise(op token.Token, a, b word) word {
	if op == token.AND_NOT {
		op, b = token.AND, complement(b)
	}

	gate := gates[op]
	if gate == nil {
		return nil
	}

	out := make(word, len(a))
	for i, x := range a {
		out[i] = gate(c.C, x, b[i])
	}

	return out
}

func complement(a word) word {
	out := make(word, len(a))
	for i, x := range a {
		out[i] = x.Not()
	}

	return out
}

func (v word) read(value func(z.Lit) bool) uint64 {
	var n uint64

	for i, x := range v {
		if value(x) {
			n |= 1 << i
		}
	}

	return n
}

func (v word) format(value func(z.Lit) bool, t types.Type) string {
	if len(v) == 1 {
		return strconv.FormatBool(value(v[0]))
	}

	n := v.read(value)
	if !signed(t) {
		return strconv.FormatUint(n, 10)
	}

	shift := largeBits - len(v)

	return strconv.FormatInt(int64(n<<shift)>>shift, 10)
}
