package model

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Pack integer and boolean fields in declaration order. There is no padding
// in this representation: only field selection, never byte access, is allowed.
// The last offset is the total width. A nil layout rejects an unsupported type.
type layout []int

func (p *program) supports(t types.Type) bool {
	if p.layouts == nil {
		return p.width(t) != 0
	}

	if tuple, ok := t.(*types.Tuple); ok {
		if tuple.Len() == 0 || tuple.Len() > decisionLimit {
			return false
		}

		for result := range tuple.Variables() {
			if !p.supports(result.Type()) {
				return false
			}
		}

		return true
	}

	return p.dataWidth(t) != 0 || t.Underlying() == types.Typ[types.String] || nilable(t)
}

func (p *program) dataWidth(t types.Type) int {
	if n := p.width(t); n != 0 {
		return n
	}

	offsets := p.layoutOf(t)
	if offsets == nil {
		return 0
	}

	return offsets[len(offsets)-1]
}

func (p *program) layoutOf(t types.Type) layout {
	record, ok := t.Underlying().(*types.Struct)
	if !ok || p.layouts == nil {
		return nil
	}

	if offsets, ok := p.layouts[record]; ok {
		return offsets
	}

	if record.NumFields() == 0 || record.NumFields() > decisionLimit ||
		len(p.layouts) >= decisionLimit {
		return nil
	}

	// Bound nested products before expanding them, including repeated
	// occurrences of the same (potentially large) value type.
	p.layouts[record] = nil

	offsets := make(layout, record.NumFields()+1)

	for i := range record.NumFields() {
		part := record.Field(i)

		n := p.dataWidth(part.Type())
		if n == 0 || part.Name() == "_" || offsets[i]+n > decisionLimit*largeBits {
			return nil
		}

		offsets[i+1] = offsets[i] + n
	}

	p.layouts[record] = offsets

	return offsets
}

func (p *program) field(t types.Type, bits word, index int) word {
	offsets := p.layoutOf(t)
	if offsets == nil || len(bits) != offsets[len(offsets)-1] {
		return nil
	}

	return bits[offsets[index]:offsets[index+1]]
}

// A by-value parameter and a composite literal may be spilled to a private
// stack slot. Track only addresses rooted at a known local allocation. Never
// expose them as SSA values: passing, returning or comparing one fails closed.
func (f *frame) local(ins ssa.Instruction) bool {
	p := f.program

	switch x := ins.(type) {
	case *ssa.Alloc:
		t := x.Type().Underlying().(*types.Pointer).Elem()
		if x.Heap {
			return false
		}

		return f.slot(x, p.literal(0, p.dataWidth(t)))
	case *ssa.FieldAddr:
		t := x.X.Type().Underlying().(*types.Pointer).Elem()
		return f.slot(x, p.field(t, f.slots[x.X], x.Field))
	case *ssa.UnOp:
		if x.Op != token.MUL || f.slots[x.X] == nil {
			return false
		}

		// A later write must not change a value already read.
		f.values[x] = value{data: slices.Clone(f.slots[x.X])}
	case *ssa.Store:
		dst := f.slots[x.Addr]
		if dst == nil {
			return false
		}

		src := f.get(x.Val).data
		if len(src) != len(dst) {
			return false
		}

		// Blocks are visited once in topological order. Writes on a
		// different path must preserve the contents for this path.
		copy(dst, p.selectBits(f.reached[x.Block().Index], src, dst))
	default:
		return false
	}

	return true
}

func (f *frame) slot(v ssa.Value, bits word) bool {
	if len(bits) == 0 {
		return false
	}

	if f.slots == nil {
		f.slots = make(map[ssa.Value]word)
	}

	f.slots[v] = bits

	return true
}
