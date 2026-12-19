package observe

import (
	"go/token"
	"go/types"
	"maps"

	"golang.org/x/tools/go/ssa"
)

// Struct assignments copy every field. Represent a zero initializer
// implicitly, since large records often set only a handful of fields.
func zeroFact(t types.Type) fact {
	if _, record := t.Underlying().(*types.Struct); record {
		return fact{zeroFields: true}
	}

	return fact{Input: zeroInput(t)}
}

func (v fact) field(index int, t types.Type) fact {
	if f, ok := v.fields[index]; ok {
		return f
	}

	if v.zeroFields {
		return zeroFact(t)
	}

	return fact{}
}

// Take a value snapshot at the load. Never attach these facts to a
// pointer argument: a callee or another alias could change the fields.
func (p bindings) load(read *ssa.UnOp) fact {
	switch addr := read.X.(type) {
	case *ssa.Alloc:
		return p.snapshot(addr, read, -1)
	case *ssa.FieldAddr:
		if a, ok := addr.X.(*ssa.Alloc); ok {
			return p.snapshot(a, read, addr.Field)
		}
	}

	return fact{}
}

// SSA spills struct parameters as well as literals to local memory.
// A whole-record write must dominate the read. A later write to a field
// overrides just that field, and ambiguous writes invalidate it.
type localRecord struct {
	base   *ssa.Store
	writes fieldWrites
}

func (p bindings) storage(a *ssa.Alloc) *localRecord {
	if r, ok := p.locals[a]; ok {
		return r
	}

	r := &localRecord{writes: make(fieldWrites)}

	p.locals[a] = nil
	for _, ref := range *a.Referrers() {
		switch x := ref.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil
			}
		case *ssa.Store:
			if x.Addr != a || r.base != nil {
				return nil
			}

			r.base = x
		case *ssa.FieldAddr:
			r.writes.collect(x)
		default:
			return nil
		}
	}

	p.locals[a] = r

	return r
}

// A field read needs only its own writer. Compute and copy the entire
// record only for a whole-value load, denoted by a negative field number.
func (p bindings) snapshot(a *ssa.Alloc, read *ssa.UnOp, field int) fact {
	r := p.storage(a)
	if r == nil || r.base != nil && !instructionBefore(r.base, read) {
		return fact{}
	}

	if _, changed := r.writes[field]; changed {
		return r.updated(p, field, read)
	}

	var value fact
	if r.base != nil {
		value = p.get(r.base.Val)
	} else {
		value = zeroFact(a.Type().Underlying().(*types.Pointer).Elem())
	}

	if field >= 0 {
		return value.field(field, read.Type())
	}

	if len(r.writes) == 0 {
		return value
	}

	value.fields = maps.Clone(value.fields)
	if value.fields == nil {
		value.fields = make(map[int]fact, len(r.writes))
	}

	for i := range r.writes {
		value.fields[i] = r.updated(p, i, read)
	}

	return value
}

func (r *localRecord) updated(p bindings, field int, read *ssa.UnOp) fact {
	store := r.writes[field]
	if store == nil || !instructionBefore(store, read) ||
		r.base != nil && !instructionBefore(r.base, store) {
		return fact{}
	}

	return p.get(store.Val)
}

// Multiple address instructions may refer to the same field. A nil
// entry denotes a possible mutation or escape, never an omitted field.
type fieldWrites map[int]*ssa.Store

func (w fieldWrites) collect(addr *ssa.FieldAddr) {
	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL {
				continue
			}
		case *ssa.Store:
			if _, seen := w[addr.Field]; !seen && x.Addr == addr {
				w[addr.Field] = x
				continue
			}
		case *ssa.FieldAddr:
			if readOnlyFields(x, nil) {
				continue
			}
		}

		w[addr.Field] = nil
	}
}
