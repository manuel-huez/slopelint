package observe

import (
	"go/types"
	"maps"
	"slices"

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
			// An allocation is a pointer. Its only unary operation is a load.
		case *ssa.Store:
			if x.Addr != a || r.base != nil {
				return nil
			}

			r.base = x
		case *ssa.FieldAddr:
			if !r.writes.collect(x) {
				return nil
			}
		case *ssa.MakeClosure:
			if !readsCapture(x, a) {
				return nil
			}
		default:
			return nil
		}
	}

	p.locals[a] = r

	return r
}

// A closure captures an address even when its body only reads the
// variable. Check the use of that exact binding inside the closure.
func readsCapture(c *ssa.MakeClosure, addr *ssa.Alloc) bool {
	fn := c.Fn.(*ssa.Function)
	if len(fn.Blocks) == 0 || len(c.Bindings) != len(fn.FreeVars) {
		return false
	}

	for i, v := range c.Bindings {
		if v == addr && !readOnlyFields(fn.FreeVars[i], nil) {
			return false
		}
	}

	return true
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

	// Reading a field may request a nested call. Visit fields in a
	// stable order even if the bounded comparison runs out of work.
	for _, i := range slices.Sorted(maps.Keys(r.writes)) {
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
// entry denotes ambiguous writes. An escaping address invalidates
// the whole record, including fields that were never addressed.
type fieldWrites map[int]*ssa.Store

func (w fieldWrites) collect(addr *ssa.FieldAddr) bool {
	store, local := fieldStore(addr)
	if store == nil {
		return local
	}

	if _, seen := w[addr.Field]; seen {
		store = nil
	}

	w[addr.Field] = store

	return true
}

// Account for every use of a field address. A pointer to a sibling
// field can expose the whole allocation if it escapes to unknown code.
func fieldStore(addr *ssa.FieldAddr) (*ssa.Store, bool) {
	var store *ssa.Store

	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.UnOp:
			continue // A load from this field address.
		case *ssa.Store:
			if store == nil && x.Addr == addr {
				store = x
				continue
			}
		case *ssa.FieldAddr:
			if readOnlyFields(x, nil) {
				continue
			}
		}

		return nil, false
	}

	return store, true
}
