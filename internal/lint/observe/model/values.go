package model

import (
	"go/constant"
	"go/token"
	"go/types"

	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// For booleans, integers and packed records, data is exact. Other values
// carry origin tags. Equal tags guarantee equal values, but unequal tags
// do NOT imply Go inequality (two pointers might alias, for example).
// A nil value has tag zero. Size is stable only on a copied header.
type value struct {
	data word
	size word
	text word
}

func (c *circuit) selectValue(cond z.Lit, yes, no value) value {
	return value{
		data: c.selectBits(cond, yes.data, no.data),
		size: c.selectBits(cond, yes.size, no.size),
		text: c.selectBits(cond, yes.text, no.text),
	}
}

func (c *circuit) distinct(x, y value) z.Lit {
	return c.Or(c.different(x.data, y.data), c.different(x.size, y.size))
}

func (p *program) shared(v ssa.Value) value {
	if s, ok := p.symbols[v]; ok {
		return s
	}

	x := p.symbol(v)
	p.symbols[v] = x

	return x
}

func (p *program) symbol(v ssa.Value) value {
	t := v.Type()

	k, _ := v.(*ssa.Const)
	if w := p.dataWidth(t); w > 0 {
		if k == nil {
			return value{data: p.variable(w)}
		}

		if k.Value == nil {
			// A zero-valued aggregate has no go/constant representation.
			return value{data: p.literal(0, w)}
		}

		n, ok := number(k.Value, w, t)
		if !ok {
			p.invalid = true
		}

		return value{data: p.literal(n, w)}
	}

	tag := len(p.symbols) + 1
	if tag >= 1<<shortBits {
		p.invalid = true
	}

	id := p.literal(uint64(tag), shortBits)

	nilBit := p.F
	if k != nil && k.IsNil() {
		nilBit = p.T
	} else if v.Parent() != nil && nilable(t) {
		// Global addresses, functions and builtins are never nil. Only
		// values supplied or computed at run time can have either state.
		nilBit = p.Lit()
	}

	if nilBit != p.F {
		id = p.selectBits(nilBit, p.literal(0, shortBits), id)
	}

	v0 := value{data: id, size: p.length(t, k, nilBit)}
	if t.Underlying() == types.Typ[types.String] {
		return p.stringValue(v0, k)
	}

	return v0
}

func nilable(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Chan, *types.Signature:
		return true
	}

	return t.Underlying() == types.Typ[types.UnsafePointer]
}

func (p *program) length(t types.Type, k *ssa.Const, nilBit z.Lit) word {
	_, slice := t.Underlying().(*types.Slice)
	if !slice && t.Underlying() != types.Typ[types.String] {
		return nil
	}

	p.native = true

	if k != nil {
		if k.IsNil() {
			return p.literal(0, p.intBits)
		}

		return p.literal(uint64(len(constant.StringVal(k.Value))), p.intBits)
	}
	// A nil slice has length zero. A zero length alone never forces nil.
	size := append(p.variable(p.intBits-1), p.F)

	return p.selectBits(nilBit, p.literal(0, p.intBits), size)
}

func (f *frame) get(v ssa.Value) value {
	if x, ok := f.values[v]; ok {
		return x
	}

	if v.Parent() != nil {
		// A local value must have a definition in this version. Never
		// substitute an original value for a missing changed definition.
		f.program.invalid = true
	}

	return f.program.shared(v)
}

func (f *frame) operation(ins ssa.Instruction) value {
	p := f.program

	switch x := ins.(type) {
	case *ssa.BinOp:
		return value{data: f.calculate(x)}
	case *ssa.UnOp:
		return value{data: f.unary(x)}
	case *ssa.ChangeType:
		if p.dataWidth(x.Type()) == p.dataWidth(x.X.Type()) {
			return f.get(x.X)
		}
	case *ssa.Convert:
		from, w := p.width(x.X.Type()), p.width(x.Type())
		if from > 1 && w > 1 {
			return value{data: p.convert(f.get(x.X).data, w, signed(x.X.Type()))}
		}
	case *ssa.Extract:
		if tuple := f.tuples[x.Tuple]; tuple != nil {
			return tuple[x.Index]
		}
	case *ssa.Field:
		return f.project(x.X, x.Field, x)
	}

	return value{}
}

func (f *frame) unary(x *ssa.UnOp) word {
	p := f.program
	if p.width(x.X.Type()) == 0 {
		return nil
	}

	a := f.get(x.X).data
	if x.Op == token.SUB {
		return p.sum(p.literal(0, len(a)), a, x.Op)
	}

	if x.Op == token.NOT || x.Op == token.XOR {
		return complement(a)
	}

	return nil
}

func (f *frame) calculate(x *ssa.BinOp) word {
	p := f.program

	a, b := f.get(x.X), f.get(x.Y)
	if p.width(x.X.Type()) != 0 {
		if x.Op == token.SHL || x.Op == token.SHR {
			return p.shift(x, a.data, b.data)
		}

		if len(a.data) == len(b.data) {
			return p.binary(x, a.data, b.data)
		}
	}

	if x.Op != token.EQL && x.Op != token.NEQ {
		return nil
	}

	if p.layoutOf(x.X.Type()) != nil {
		return p.binary(x, a.data, b.data)
	}
	// Compare only to literal nil. Comparing two interface values can panic.
	if IsNilConstant(x.X) || IsNilConstant(x.Y) {
		return p.binary(x, a.data, b.data)
	}

	return f.textComparison(x, a, b)
}

// IsNilConstant distinguishes a literal nil from an interface value
// that may contain a typed nil at run time.
func IsNilConstant(v ssa.Value) bool {
	k, ok := v.(*ssa.Const)
	return ok && k.IsNil()
}

func (f *frame) call(call *ssa.Call) bool {
	if fn, ok := call.Call.Value.(*ssa.Builtin); ok {
		v := f.builtin(call, fn.Name())
		if v.data == nil {
			return false
		}

		f.values[call] = v

		return true
	}

	results := f.inline(call)
	switch len(results) {
	case 0:
		return false
	case 1:
		f.values[call] = results[0]
	default:
		// Keep each component's origin, nil state and length until Extract.
		if f.tuples == nil {
			f.tuples = make(map[ssa.Value][]value)
		}

		f.tuples[call] = results
	}

	return true
}

func (f *frame) builtin(call *ssa.Call, name string) value {
	p := f.program
	args := call.Call.Args

	switch name {
	case "len":
		return value{data: f.get(args[0]).size}
	case "min", "max":
		if p.width(call.Type()) == 0 {
			return value{}
		}

		a := f.get(args[0]).data
		for _, arg := range args[1:] {
			b := f.get(arg).data

			// Keep the first integer on ties. Use the same comparison
			// as an explicit update on a strictly better candidate.
			x, y := b, a
			if name == "max" {
				x, y = a, b
			}

			a = p.selectBits(p.less(x, y, signed(call.Type())), b, a)
		}

		return value{data: a}
	}

	return value{}
}

// The SSA builder spills a by-value parameter when the body addresses
// one of its fields. Require an immediate initialization in the entry
// block. The pointer must be local and all later uses read-only.
func parameterCopies(fn *ssa.Function) map[ssa.Value]*ssa.Parameter {
	var out map[ssa.Value]*ssa.Parameter

	if len(fn.Blocks) == 0 {
		return nil
	}

	ops := fn.Blocks[0].Instrs
	for i, op := range ops {
		store, ok := op.(*ssa.Store)
		if !ok || i == 0 {
			continue
		}

		a, ok := ops[i-1].(*ssa.Alloc)
		if !ok || a.Heap || store.Addr != a {
			continue
		}

		param, ok := store.Val.(*ssa.Parameter)
		if !ok || !ReadOnlyFields(a, store) {
			continue
		}

		if out == nil {
			out = make(map[ssa.Value]*ssa.Parameter)
		}

		out[a] = param
	}

	return out
}

func (f *frame) copiedField(ins ssa.Instruction) bool {
	switch x := ins.(type) {
	case *ssa.Alloc:
		return f.copies[x] != nil
	case *ssa.Store:
		return f.copies[x.Addr] != nil
	case *ssa.FieldAddr:
		if f.copies[x.X] != nil {
			// A deeper address can still be an opaque operation.
			f.values[x] = f.program.shared(x)
			return true
		}
	case *ssa.UnOp:
		if arg := f.copies[x.X]; arg != nil {
			f.values[x] = f.get(arg)
			return true
		}

		if addr, ok := x.X.(*ssa.FieldAddr); ok {
			if arg := f.copies[addr.X]; arg != nil {
				f.values[x] = f.project(arg, addr.Field, x)
				return true
			}
		}
	}

	return false
}

// ReadOnlyFields reports whether all references use only field selection
// and loads, apart from the optional initializing store.
func ReadOnlyFields(addr ssa.Value, store *ssa.Store) bool {
	for _, ref := range *addr.Referrers() {
		if ref == store {
			continue
		}

		switch x := ref.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
		case *ssa.FieldAddr:
			if !ReadOnlyFields(x, store) {
				return false
			}
		default:
			return false
		}
	}

	return true
}
