package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Find the last write on each predecessor path to the read. A write to a
// sibling does not kill the value. No write on a path means the Go zero
// value. Passing the address to unmodeled code is a separate open input.
type definition struct {
	store *ssa.Store
	path  *projection
}

type cell struct {
	writes  map[*ssa.Store]*projection
	exposed []alias
}

func (c *cell) collect(addr ssa.Value, path *projection) {
	for _, use := range *addr.Referrers() {
		switch x := use.(type) {
		case *ssa.FieldAddr:
			if path == nil {
				c.exposed = append(c.exposed, alias{value: addr, path: path, use: x})
			} else if x.Field == path.part {
				c.collect(x, path.rest)
			}
		case *ssa.Store:
			if x.Addr == addr {
				c.writes[x] = path
			}

			if x.Val == addr {
				c.exposed = append(c.exposed, alias{value: addr, path: path, use: x})
			}
		case *ssa.UnOp:
			if x.Op != token.MUL {
				c.exposed = append(c.exposed, alias{value: addr, path: path, use: x})
			}
		case *ssa.DebugRef, *ssa.BinOp:
		default:
			c.exposed = append(c.exposed, alias{value: addr, path: path, use: use})
		}
	}
}

func (c cell) reaching(a *ssa.Alloc, read ssa.Instruction) []definition {
	if !before(a, read) {
		return nil
	}

	var out []definition

	walkInstructions(read, backward, func(op ssa.Instruction) boundary {
		if op == a {
			out = append(out, definition{})
			return stopPath
		}

		if w, ok := op.(*ssa.Store); ok {
			if tail, found := c.writes[w]; found {
				out = append(out, definition{w, tail})
				return stopPath
			}
		}

		return nextInstruction
	})

	return out
}

func (s *stream) allocation(q demand, a *ssa.Alloc) {
	if q.path == nil || q.path.part != indirect {
		s.unknown(q, "untracked pointer")
		return
	}

	q.path = q.path.rest
	if s.collection(q, a) {
		return
	}

	// A checked field of the same aggregate can exclude an error-only
	// carrier. It must still be the same copy at the check and at the load.
	q.filter = s.flow.fieldCondition(q, a)
	if s.flow.excluded(q, a) {
		return
	}

	for _, d := range s.definitions(q, a) {
		next := q
		if q.filter.field != nil && !s.flow.carriesCondition(q, a, d) {
			next.filter.field, next.filter.subject = nil, nil
		}

		if d.store == nil {
			s.zeroAllocation(next, a)
			continue
		}

		next.value, next.at, next.path = d.store.Val, d.store, d.path
		// A store from a previous iteration can reach the load while the
		// current iteration supplies the checked status. Require this write
		// on every path before pairing the load with another result.
		if before(d.store, q.at) {
			next.filter = s.flow.refine(next, q.at)
		} else {
			next.filter = condition{}
		}

		s.follow(next)
	}
}

func (s *stream) definitions(q demand, a *ssa.Alloc) []definition {
	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, q.path)

	if !c.stableUntilRead(s.flow.index.loops, a, q.at) {
		s.unknown(q, "the value may change before the pointer is read")
		return nil
	}

	for _, escape := range c.exposed {
		if !s.readOnly(q.in, escape) {
			s.unknown(q.from(a, escape.use), "address may be written through another reference")
		}
	}

	defs := c.reaching(a, q.at)
	if len(defs) == 0 {
		s.unknown(q, "unresolved storage")
	}

	return defs
}

// A direct load fixes the read position. When we traced a pointer back
// through a call, channel or alias, we know when it was passed, but the
// dereference can be arbitrarily later. Require fixed contents then.
func (c cell) stableUntilRead(loops loopIndex, a *ssa.Alloc, binding ssa.Instruction) bool {
	if read, ok := binding.(*ssa.UnOp); ok && read.Op == token.MUL && fieldBase(read.X) == a {
		return true
	}

	for store := range c.writes {
		if !before(store, binding) || loops.repeats(store.Block()) {
			return false
		}
	}

	return true
}

func fieldBase(addr ssa.Value) ssa.Value {
	for {
		x, ok := addr.(*ssa.FieldAddr)
		if !ok {
			return addr
		}

		addr = x.X
	}
}

// Forward a checked sibling only when the entire record came from this
// definition. An intervening write to the tag or status breaks the pair.
func (p *propagation) carriesCondition(q demand, a *ssa.Alloc, d definition) bool {
	path := p.sibling(q.path, q.filter)
	if path == nil {
		return true
	}

	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, path)
	other := c.reaching(a, q.at)

	return len(c.exposed) == 0 && c.stableUntilRead(p.index.loops, a, q.at) && len(other) == 1 &&
		other[0].store == d.store
}

func (p *propagation) sibling(path *projection, c condition) *projection {
	if path == c.subject {
		return c.field
	}

	if path == nil || path.part < 0 {
		return nil
	}

	if tail := p.sibling(path.rest, c); tail != nil {
		return p.part(path.part, tail)
	}

	return nil
}

func (s *stream) zeroAllocation(q demand, a *ssa.Alloc) {
	q.value = ssa.NewConst(nil, a.Type().Underlying().(*types.Pointer).Elem())
	s.zero(q)
}

// Select fields copied by value, stopping before any indirection.
func (p *projection) fields(t types.Type) (types.Type, *projection) {
	for p != nil && p.part >= 0 {
		record, ok := t.Underlying().(*types.Struct)
		if !ok || p.part >= record.NumFields() {
			return nil, nil
		}

		t = record.Field(p.part).Type()
		p = p.rest
	}

	return t, p
}

// A slice starts empty, including when nested in a local record. Count
// all writers through callbacks and helper parameters. Arrays also have
// initial elements whose zero values can be read.
func (s *stream) collection(q demand, a *ssa.Alloc) bool {
	t, p := q.path.fields(a.Type().Underlying().(*types.Pointer).Elem())
	if p == nil || p.part != element {
		return false
	}

	if _, ok := t.Underlying().(*types.Slice); ok {
		q.path = s.flow.part(indirect, q.path)
		s.mutations(q)

		return true
	}

	if p != q.path {
		return false
	}

	if array, ok := t.Underlying().(*types.Array); ok {
		s.array(q, a, array)
	} else {
		s.unknown(q, "unresolved collection")
	}

	return true
}

func (s *stream) array(q demand, a *ssa.Alloc, t *types.Array) {
	initialized := make(map[int]bool)
	// A temporary list of queue field addresses does not own the
	// referenced storage. The owner walk already checks all its users.
	borrowed := q.addressTable() && s.flow.index.fixedReceiver(q.in.choice)

	for _, use := range *a.Referrers() {
		switch x := use.(type) {
		case *ssa.IndexAddr:
			local := s.flow.elementStores(s, q, x, initialized)
			borrowed = borrowed && local
		case *ssa.Slice:
			borrowed = borrowed && onlyReadsElements(x)
		case *ssa.DebugRef:
		default:
			s.unknown(q, "aliased array")
		}
	}

	if int64(len(initialized)) < t.Len() {
		s.zeroAllocation(q, a)
	}

	if !borrowed {
		q.path = s.flow.part(indirect, q.path)
		s.mutations(q)
	}
}

func (q demand) addressTable() bool {
	step := q.path.rest

	return step != nil && step.part == indirect && step.rest != nil &&
		(step.rest.part == element || step.rest.part == receive)
}

func (p *propagation) elementStores(
	s *stream,
	q demand,
	x *ssa.IndexAddr,
	initialized map[int]bool,
) bool {
	local := true

	for _, ref := range *x.Referrers() {
		store, ok := ref.(*ssa.Store)
		if !ok || store.Addr != x {
			local = false
			continue
		}

		addr, member := store.Val.(*ssa.FieldAddr)

		local = local && member && unbox(addr.X) == q.in.choice.root
		if local && q.addressTable() {
			next := q.from(store.Val, store)
			next.path = q.path.rest
			s.follow(next)
		}

		if i := constantIndex(x.Index); i >= 0 && before(store, q.at) {
			initialized[i] = true
		}
	}

	return local
}

func onlyReadsElements(view *ssa.Slice) bool {
	for _, ref := range *view.Referrers() {
		switch x := ref.(type) {
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); !ok || b.Name() != lenBuiltin {
				return false
			}
		case *ssa.IndexAddr:
			for _, use := range *x.Referrers() {
				if op, ok := use.(*ssa.UnOp); !ok || op.Op != token.MUL {
					return false
				}
			}
		default:
			return false
		}
	}

	return true
}

func before(first, last ssa.Instruction) bool {
	if first.Parent() != last.Parent() {
		return false
	}

	if first.Block() != last.Block() {
		return first.Block().Dominates(last.Block())
	}

	ins := first.Block().Instrs

	return slices.Index(ins, first) < slices.Index(ins, last)
}

// A tag check can use a previous load of an unchanged scalar. Reject
// escapes, joins with distinct writes and loads before initialization.
func stored(read *ssa.UnOp) ssa.Value {
	root, ok := read.X.(*ssa.Alloc)
	if !ok || read.Op != token.MUL {
		return nil
	}

	if d := localDefinition(root, read, nil); d.store != nil {
		return d.store.Val
	}

	return nil
}

func localDefinition(root *ssa.Alloc, read *ssa.UnOp, path *projection) definition {
	local := cell{writes: make(map[*ssa.Store]*projection)}
	local.collect(root, path)

	if !onlyCapturedReads(local.exposed) {
		return definition{}
	}

	defs := local.reaching(root, read)
	if len(defs) != 1 || defs[0].store == nil || !before(defs[0].store, read) {
		return definition{}
	}

	return defs[0]
}

func onlyCapturedReads(refs []alias) bool {
	for _, ref := range refs {
		if !captureRead(ref) {
			return false
		}
	}

	return true
}

func captureRead(e alias) bool {
	binding, ok := e.use.(*ssa.MakeClosure)
	if !ok {
		return false
	}

	fn := binding.Fn.(*ssa.Function)
	for i, b := range binding.Bindings {
		if b != e.value {
			continue
		}

		for _, u := range *fn.FreeVars[i].Referrers() {
			if read, ok := u.(*ssa.UnOp); !ok || read.Op != token.MUL {
				return false
			}
		}
	}

	return true
}
