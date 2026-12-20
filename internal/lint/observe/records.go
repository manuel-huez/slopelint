package observe

import (
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// Keep zero fields implicit so a large record, array or result tuple
// need not materialize every unused field or element.
func zeroFact(t types.Type) fact {
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array, *types.Tuple:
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

// An escaped slice can lose its elements, but it cannot change the
// header or independent fields in a record that was copied by value.
func (v fact) copied(t types.Type, budget int) fact {
	if _, slice := t.Underlying().(*types.Slice); slice || len(v.fields) > budget {
		return v.header()
	}

	if len(v.fields) == 0 {
		return v
	}

	v.fields = maps.Clone(v.fields)

	each := (budget - len(v.fields)) / len(v.fields)
	for i, x := range v.fields {
		part := partType(t, i)
		if part == nil {
			return v.header()
		}

		v.fields[i] = x.copied(part, each)
	}

	return v
}

// Storage reads need the value of an index or a writer, and enough
// information to check aliases. They do not update the evaluator or
// choose a path through its control flow.
type storage struct {
	get     func(ssa.Value) fact
	locals  map[*ssa.Alloc]*localRecord
	resolve callResolver
	replay  *replay
}

func (p bindings) memory() storage {
	m := storage{get: p.get, locals: p.locals}
	if p.returns != nil {
		m.resolve, m.replay = p.returns.resolve, p.returns.replay
	}

	return m
}

// A load can cross several nested array elements and fields. Stop at
// the slice header or local allocation that owns the indexed data.
func (p storage) load(read *ssa.UnOp) fact {
	root, path := p.addressPath(read.X)
	if a, ok := root.(*ssa.Alloc); ok {
		return p.snapshot(a, read, path)
	}

	if root == nil || len(path) == 0 {
		return fact{}
	}

	if _, ok := root.Type().Underlying().(*types.Slice); !ok {
		return fact{}
	}

	return p.get(root).selectPath(root.Type(), path)
}

func (p storage) addressPath(addr ssa.Value) (ssa.Value, []int) {
	var path []int

	for range collectionLimit {
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			path = append(path, x.Field)
			addr = x.X
		case *ssa.IndexAddr:
			i, ok := p.get(x.Index).index()
			if !ok {
				return nil, nil
			}

			path = append(path, i)
			addr = x.X
		default:
			slices.Reverse(path)

			return addr, path
		}
	}

	return nil, nil
}

func (v fact) selectPath(t types.Type, path []int) fact {
	for _, i := range path {
		if view, ok := t.Underlying().(*types.Slice); ok {
			if !v.contains(i) {
				return fact{}
			}

			t = view.Elem()
		} else {
			t = partType(t, i)
		}

		if t == nil {
			return fact{}
		}

		v = v.field(i, t)
	}

	return v
}

// A projected check needs an alias proof only when it indexes into
// shared storage. Reading a copied field or the slice header is safe.
func (p storage) stablePath(v ssa.Value, path []int) bool {
	if v == nil {
		return false
	}

	t := v.Type()
	for _, i := range path {
		if _, slice := t.Underlying().(*types.Slice); slice {
			return p.stableResult(v)
		}

		t = partType(t, i)
		if t == nil {
			return false
		}
	}

	return true
}

func partType(t types.Type, i int) types.Type {
	switch x := t.Underlying().(type) {
	case *types.Struct:
		if i >= 0 && i < x.NumFields() {
			return x.Field(i).Type()
		}
	case *types.Array:
		if int64(i) < x.Len() {
			return x.Elem()
		}
	}

	return nil
}

// SSA spills struct and array parameters as well as literals to local
// memory. Record a writer at each addressed path. A second writer makes
// that part ambiguous, while unrelated fields can still be read.
type localRecord struct {
	base      *ssa.Store
	writes    map[int]*localRecord
	ambiguous bool
	view      *ssa.Slice
}

func (p storage) record(a *ssa.Alloc) *localRecord {
	if r, ok := p.locals[a]; ok {
		return r
	}

	p.locals[a] = nil
	r := new(localRecord)

	remaining := instructionBudget
	if !r.collect(a, &remaining) {
		return nil
	}

	p.locals[a] = r

	return r
}

func (r *localRecord) collect(addr ssa.Value, remaining *int) bool {
	refs := *addr.Referrers()

	*remaining -= len(refs)
	if *remaining < 0 {
		return false
	}

	for _, ref := range refs {
		switch x := ref.(type) {
		case *ssa.UnOp:
			// An allocation is a pointer. Its only unary operation is a load.
		case *ssa.Store:
			if x.Addr != addr {
				return false
			}

			r.ambiguous = r.base != nil
			r.base = x
		case *ssa.FieldAddr:
			if !r.collectPart(x.Field, x, remaining) {
				return false
			}
		case *ssa.IndexAddr:
			if !r.collectIndex(x, remaining) {
				return false
			}
		default:
			if !r.localUse(addr, ref) {
				return false
			}
		}
	}

	return true
}

func (r *localRecord) localUse(addr ssa.Value, ref ssa.Instruction) bool {
	a, ok := addr.(*ssa.Alloc)
	if !ok {
		return false
	}

	switch x := ref.(type) {
	case *ssa.MakeClosure:
		return readsCapture(x, a)
	case *ssa.Slice:
		// Two views of the same backing array could affect one another.
		if r.view == nil && len(*a.Referrers()) <= collectionLimit+1 {
			r.view = x

			return true
		}
	}

	return false
}

func (r *localRecord) collectIndex(x *ssa.IndexAddr, remaining *int) bool {
	c, ok := x.Index.(*ssa.Const)
	if !ok {
		return model.ReadOnlyFields(x, nil)
	}

	i, ok := constantFact(c).index()
	if !ok {
		return false
	}

	return r.collectPart(i, x, remaining)
}

func (r *localRecord) collectPart(i int, addr ssa.Value, remaining *int) bool {
	part := r.writes[i]
	if part == nil {
		part = new(localRecord)
	}

	if !part.collect(addr, remaining) {
		return false
	}

	if part.base != nil || len(part.writes) > 0 {
		if r.writes == nil {
			r.writes = make(map[int]*localRecord)
		}

		r.writes[i] = part
	}

	return true
}

// A closure captures an address even when its body only reads the
// variable. Check the use of that exact binding inside the closure.
func readsCapture(c *ssa.MakeClosure, addr *ssa.Alloc) bool {
	fn := c.Fn.(*ssa.Function)
	if len(fn.Blocks) == 0 || len(c.Bindings) != len(fn.FreeVars) {
		return false
	}

	for i, v := range c.Bindings {
		if v == addr && !model.ReadOnlyFields(fn.FreeVars[i], nil) {
			return false
		}
	}

	return true
}

// A load can use the nearest dominating write on its address path. The
// remaining suffix selects the part of that write being read. Nested
// writes below the selected part must be overlaid for a whole-value read.
type recordSource struct {
	store   *ssa.Store
	path    []int
	updates map[int]*localRecord
}

func (r *localRecord) source(read ssa.Instruction, path []int) (recordSource, bool) {
	out := recordSource{path: path}

	for r != nil {
		if r.ambiguous || r.view != nil && r.view != read {
			return recordSource{}, false
		}

		if r.base != nil {
			if !orderedWrite(out.store, r.base, read) {
				return recordSource{}, false
			}

			out.store, out.path = r.base, path
		}

		if len(path) == 0 {
			out.updates = r.writes

			break
		}

		r, path = r.writes[path[0]], path[1:]
	}

	return out, true
}

func orderedWrite(base, store *ssa.Store, read ssa.Instruction) bool {
	return instructionBefore(store, read) && (base == nil || instructionBefore(base, store))
}

// Include the requested subfield before looking up its writer. A
// sibling initialized by a different store is irrelevant to this read.
func (p storage) loadOrigin(read *ssa.UnOp, selected []int) (ssa.Value, []int) {
	root, path := p.addressPath(read.X)
	path = append(path, selected...)

	if root == nil {
		return nil, nil
	}

	if _, slice := root.Type().Underlying().(*types.Slice); slice && p.stableResult(root) {
		// The actual length must also cover the index at each return.
		return root, path
	}

	a, ok := root.(*ssa.Alloc)
	if !ok {
		return nil, nil
	}

	src, ok := p.record(a).source(read, path)
	if !ok || src.store == nil || len(src.updates) != 0 {
		return nil, nil
	}

	return src.store.Val, src.path
}

// ValueOrigin follows a value or its selected fields back through local
// copies to the supplying value and remaining path. Aliased storage loses
// its origin. Pass the caller selection when crossing a helper return.
func ValueOrigin(v ssa.Value, selected ...int) (ssa.Value, []int) {
	return newBindings(nil).memory().supplier(v, selected, instructionBudget)
}

// CapturedValue follows a read-only closure binding to its single
// initializer. The closure must capture the same cell for its lifetime.
func CapturedValue(v ssa.Value) (ssa.Value, *ssa.MakeClosure) {
	read, ok := v.(*ssa.UnOp)
	if !ok {
		return nil, nil
	}

	free, ok := read.X.(*ssa.FreeVar)
	if !ok {
		return nil, nil
	}

	return capturedOrigin(free)
}

func capturedOrigin(free *ssa.FreeVar) (ssa.Value, *ssa.MakeClosure) {
	fn := free.Parent()

	uses := fn.Referrers()
	if uses == nil || len(*uses) != 1 {
		return nil, nil
	}

	binding, ok := (*uses)[0].(*ssa.MakeClosure)
	if !ok || binding.Fn != fn || len(binding.Bindings) != len(fn.FreeVars) {
		return nil, nil
	}

	cell, ok := binding.Bindings[slices.Index(fn.FreeVars, free)].(*ssa.Alloc)
	if !ok {
		return nil, nil
	}

	src, ok := newBindings(nil).memory().record(cell).source(binding, nil)
	if !ok || src.store == nil || len(src.updates) != 0 {
		return nil, nil
	}

	return src.store.Val, binding
}

// ExclusiveResult checks that the only read or view of a fresh record
// goes straight to the specified consumer. Looking only at the writes
// is insufficient for a field containing a pointer or a slice.
func ExclusiveResult(root ssa.Value, read, use ssa.Instruction) bool {
	a, local := root.(*ssa.Alloc)

	view, ok := read.(ssa.Value)
	if !local || !ok || use == nil || read.Block() != use.Block() {
		return false
	}

	refs := view.Referrers()
	if refs == nil || len(*refs) != 1 || (*refs)[0] != use {
		return false
	}

	budget := instructionBudget

	return onlyResultRead(a, read, &budget)
}

func onlyResultRead(addr ssa.Value, read ssa.Instruction, budget *int) bool {
	for _, ref := range *addr.Referrers() {
		*budget--
		if *budget < 0 {
			return false
		}

		if ref == read {
			continue
		}

		switch op := ref.(type) {
		case *ssa.Store:
			if op.Addr != addr {
				return false
			}
		case *ssa.FieldAddr, *ssa.IndexAddr:
			if !onlyResultRead(op.(ssa.Value), read, budget) {
				return false
			}
		default:
			return false
		}
	}

	return true
}

// AddressedResult recognizes a single initializer passed by address
// into an aggregate. It describes the value at that store only. The
// allocation must have no other reads, writes or aliases.
func AddressedResult(use *ssa.Store) ssa.Value {
	cell, ok := use.Val.(*ssa.Alloc)
	if !ok || cell.Block() != use.Block() || len(*cell.Referrers()) != 2 {
		return nil
	}

	for _, ins := range *cell.Referrers() {
		store, ok := ins.(*ssa.Store)
		if ok && store != use && store.Addr == cell && store.Block() == use.Block() &&
			instructionBefore(store, use) {
			return store.Val
		}
	}

	return nil
}

// ResultStores lists distinct writes that contribute to one aggregate
// load or to the only view of a fresh array. Aliased, ambiguous or
// overwritten storage cannot establish an output dependency.
func ResultStores(root ssa.Value, read ssa.Instruction) []*ssa.Store {
	a, ok := root.(*ssa.Alloc)
	if !ok {
		return nil
	}

	record := newBindings(nil).memory().record(a)
	if record == nil {
		return nil
	}

	return record.storesAt(read, nil, nil)
}

func (r *localRecord) storesAt(
	read ssa.Instruction,
	base *ssa.Store,
	out []*ssa.Store,
) []*ssa.Store {
	if r.ambiguous || r.view != nil && r.view != read {
		return out
	}

	if r.base != nil {
		if !orderedWrite(base, r.base, read) {
			return out
		}

		if len(r.writes) == 0 {
			return append(out, r.base)
		}

		base = r.base
	}

	for _, i := range slices.Sorted(maps.Keys(r.writes)) {
		out = r.writes[i].storesAt(read, base, out)
	}

	return out
}

// Never attach memory facts to a pointer. Copy them at a load, or at
// creation of the only checked slice view of a local array.
func (p storage) snapshot(a *ssa.Alloc, read ssa.Instruction, path []int) fact {
	r := p.record(a)
	if r == nil {
		return fact{}
	}

	src, ok := r.source(read, path)
	if !ok {
		return fact{}
	}

	t := a.Type().Underlying().(*types.Pointer).Elem()

	value := zeroFact(t)
	if src.store != nil {
		t, value = src.store.Val.Type(), p.get(src.store.Val)
	}

	for _, i := range src.path {
		t = partType(t, i)
		if t == nil {
			return fact{}
		}

		value = value.field(i, t)
	}

	return p.apply(src, read, value, t)
}

func (p storage) apply(src recordSource, read ssa.Instruction, value fact, t types.Type) fact {
	if len(src.updates) == 0 {
		return value
	}

	value.fields = maps.Clone(value.fields)
	if value.fields == nil {
		value.fields = make(map[int]fact, len(src.updates))
	}

	// Resolving a writer can request nested calls. Keep the order stable.
	for _, i := range slices.Sorted(maps.Keys(src.updates)) {
		part := partType(t, i)
		if part == nil {
			return fact{}
		}

		value.fields[i] = p.updatedField(
			src.updates[i],
			read,
			src.store,
			value.field(i, part),
			part,
		)
	}

	return value
}

func (p storage) updatedField(
	r *localRecord,
	read ssa.Instruction,
	base *ssa.Store,
	value fact,
	t types.Type,
) fact {
	if r.base != nil {
		if r.ambiguous || !orderedWrite(base, r.base, read) {
			return fact{}
		}

		base, value = r.base, p.get(r.base.Val)
	}

	return p.apply(recordSource{store: base, updates: r.writes}, read, value, t)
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
			if model.ReadOnlyFields(x, nil) {
				continue
			}
		}

		return nil, false
	}

	return store, true
}
