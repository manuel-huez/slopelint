package observe

import (
	"go/token"
	"go/types"
	"math"

	"golang.org/x/tools/go/ssa"
)

// Follow direct reads and writes to local cells. Closures may load a
// captured slice header and mutate its elements, but must never store a
// new header. A pointer to a cell that goes anywhere else is untracked.
func trackedCell(addr ssa.Value) bool {
	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.Store:
			if x.Addr != addr {
				return false
			}
		case *ssa.UnOp:
			// A unary operation on an address is a load.
		case *ssa.FieldAddr, *ssa.IndexAddr:
			if !trackedCell(ref.(ssa.Value)) {
				return false
			}
		case *ssa.Slice:
			if _, root := addr.(*ssa.Alloc); !root {
				return false
			}
		case *ssa.MakeClosure:
			if _, root := addr.(*ssa.Alloc); !root {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func onlyLoads(addr ssa.Value) bool {
	for _, ref := range *addr.Referrers() {
		if op, ok := ref.(*ssa.UnOp); !ok || op.Op != token.MUL {
			return false
		}
	}

	return true
}

func (f *frame) allocate(a *ssa.Alloc) {
	track, known := f.query.cells[a]
	if !known {
		track = trackedCell(a)
		f.query.cells[a] = track
	}

	if track {
		f.values[a] = integer(0)
	}
}

func (f *frame) load(addr ssa.Value) shape {
	switch x := addr.(type) {
	case *ssa.Alloc:
		if f.query.cells[x] {
			return f.values[x]
		}
	case *ssa.FieldAddr:
		return f.load(x.X).field(x.Field)
	case *ssa.IndexAddr:
		index := f.get(x.Index)
		if !index.numeric() {
			return shape{}
		}

		source := f.get(x.X)
		if source.base != nil && f.query.changed[source.base] {
			return shape{}
		}

		return source.field(index.n)
	}

	return shape{}
}

func (f *frame) assign(a *ssa.Alloc, v shape) {
	if !f.query.cells[a] {
		f.invalidate(v)
		return
	}

	if f.query.views[a] {
		f.query.changed[a] = true
		f.invalidate(f.values[a])
		f.invalidate(v)
	}

	f.values[a] = v
}

func (f *frame) store(addr ssa.Value, v shape) {
	switch x := addr.(type) {
	case *ssa.Alloc:
		f.assign(x, v)
	case *ssa.FieldAddr:
		f.storeField(x.X, x.Field, v)
	case *ssa.IndexAddr:
		if a, ok := x.X.(*ssa.Alloc); ok {
			index := f.get(x.Index)
			if index.numeric() {
				f.storeField(a, index.n, v)
			} else {
				f.query.changed[a] = true
				f.invalidate(v)
				f.invalidate(f.load(a))
			}
		} else {
			f.invalidate(f.get(x.X))
			f.invalidate(v)
		}
	default:
		f.invalidate(v)
	}
}

func (f *frame) storeField(addr ssa.Value, index int, v shape) {
	parent := f.load(addr)

	f.query.steps -= len(parent.fields)
	if f.query.steps >= 0 {
		f.store(addr, parent.with(index, v))
	}
}

// Forget element facts on escape, including through a containing struct.
// Lengths are copied by value. Invalidation across paths may lose a proof,
// but cannot give a later read facts from a different branch.
func (f *frame) invalidate(v shape) {
	f.query.steps--
	if f.query.steps < 0 {
		return
	}

	if v.base != nil {
		f.query.changed[v.base] = true
	}

	for _, part := range v.fields {
		f.invalidate(part)
	}
}

func (f *frame) slice(x *ssa.Slice) shape {
	source := f.get(x.X)
	if a, ok := x.X.(*ssa.Alloc); ok {
		array, ok := a.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Array)
		if !ok || array.Len() > math.MaxInt32 {
			return shape{}
		}

		f.query.views[a] = true
		source = shape{kind: list, n: int(array.Len())}
		// Restrict element facts to the test's own straight-line fixture.
		if f.block == nil {
			source.base = a
			source.fields = f.load(a).fields
		} else {
			f.invalidate(f.load(a))
		}
	}

	low, high := integer(0), source.length()
	if x.Low != nil {
		low = f.get(x.Low)
	}

	if x.High != nil {
		high = f.get(x.High)
	}

	result := sliceShape(source, low, high)
	if result.kind == unknown {
		f.invalidate(source)
	}

	return result
}

func (f *frame) builtin(call *ssa.Call, name string) shape {
	args := call.Call.Args

	if v := lengthOperand(call); v != nil {
		return f.get(v).length()
	}

	if f.query.trial != nil {
		f.query.trial.invalid = true
	}

	f.escape(args)

	const variadicArgs = 2
	if name == "append" && len(args) == variadicArgs {
		return appendShape(f.get(args[0]), f.get(args[1]))
	}

	return shape{}
}

func (f *frame) escape(args []ssa.Value) {
	for _, arg := range args {
		f.invalidate(f.get(arg))
	}
}

func (f *frame) forgetOperands(ins ssa.Instruction) {
	for _, ptr := range ins.Operands(nil) {
		if ptr != nil {
			f.invalidate(f.get(*ptr))
		}
	}
}
