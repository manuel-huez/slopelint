package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Backward tracing finds where an object was created. To close the set
// of possible writers, follow its references in the opposite direction.
// Carry the path through containers, but stop at independent value copies.
type alias struct {
	value ssa.Value
	path  *projection
	use   ssa.Instruction
}

type references struct {
	out      *stream
	plan     *queuePlan
	queue    *queueLife
	snapshot ssa.Instruction
	root     demand
	seen     map[demand]bool
	callback func(*frame, ssa.CallInstruction)
	readonly bool
	unsafe   bool
	depth    int
}

func (s *stream) mutations(q demand) {
	refs := references{out: s, root: q, seen: make(map[demand]bool)}
	refs.walk(q.in, q.value, q.path)
}

func (s *stream) readOnly(f *frame, ref alias) bool {
	if captureRead(ref) {
		return true
	}

	r := references{out: s, seen: make(map[demand]bool), readonly: true}
	r.use(f, ref.value, s.flow.part(indirect, ref.path), ref.use)

	return !r.unsafe
}

func (r *references) escape(f *frame, ref ssa.Instruction, reason string) {
	r.unsafe = true
	if !r.readonly {
		r.out.unknown(demand{in: f, at: ref}, reason)
	}
}

func (r *references) walk(f *frame, v ssa.Value, path *projection) {
	const maxReferenceDepth = 256
	if r.depth >= maxReferenceDepth || r.out.flow.failed {
		r.out.flow.failed = true
		r.unsafe = true

		return
	}

	if !aliases(path) {
		return
	}

	key := demand{in: f, value: v, path: path, at: r.snapshot}
	if r.seen[key] {
		return
	}

	r.seen[key] = true

	r.depth++
	defer func() { r.depth-- }()

	r.out.flow.budget--
	if r.out.flow.budget <= 0 || v.Referrers() == nil {
		r.unsafe = true
		r.out.flow.failed = true

		return
	}

	for _, ref := range *v.Referrers() {
		r.use(f, v, path, ref)
	}
}

func aliases(p *projection) bool {
	for ; p != nil; p = p.rest {
		if p.part < 0 {
			return true
		}
	}

	return false
}

func (r *references) use(f *frame, v ssa.Value, path *projection, ref ssa.Instruction) {
	switch x := ref.(type) {
	case *ssa.UnOp:
		r.read(f, path, x)
	case *ssa.FieldAddr:
		r.address(f, x, path, x.Field)
	case *ssa.Field:
		r.member(f, x, path, x.Field)
	case *ssa.IndexAddr:
		r.address(f, x, path, element)
	case *ssa.Index:
		r.member(f, x, path, element)
	case *ssa.Store:
		r.store(f, v, path, x)
	case *ssa.Slice, *ssa.Phi, *ssa.ChangeType:
		r.view(f, ref.(ssa.Value), path)
	case *ssa.DebugRef, *ssa.BinOp:
	default:
		r.transfer(f, v, path, ref)
	}
}

func (r *references) member(f *frame, v ssa.Value, path *projection, field int) {
	if path.part == field {
		r.walk(f, v, path.rest)
	}
}

func (r *references) address(f *frame, v ssa.Value, path *projection, field int) {
	if path.part == indirect {
		path = path.rest
	}

	if path != nil && path.part == field {
		r.walk(f, v, r.out.flow.part(indirect, path.rest))
	}
}

func (r *references) view(f *frame, v ssa.Value, path *projection) {
	switch x := v.(type) {
	case *ssa.Slice:
		if !r.out.flow.index.withinLength(x) {
			r.escape(f, x, "slice can expose its backing capacity")
		}

		if path.part == indirect {
			path = path.rest
		}
	case *ssa.Phi:
		if r.snapshot != nil && !r.out.flow.index.stableInstance(x) {
			r.escape(f, x, "queue reference carried across iterations")
			return
		}
	}

	r.walk(f, v, path)
}

func (r *references) read(f *frame, path *projection, x *ssa.UnOp) {
	if x.Op == token.ARROW && path.part == receive {
		if x.CommaOk {
			r.received(f, x, 0, path.rest)
		} else {
			r.walk(f, x, path.rest)
		}

		return
	}

	if x.Op != token.MUL || path.part != indirect {
		r.escape(f, x, "unknown alias read")
		return
	}

	if r.readonly {
		return
	}

	if r.queue != nil {
		if path.rest == r.queue.contents && r.snapshot == nil {
			r.snapshot = x
			defer func() { r.snapshot = nil }()
		}

		if !aliases(path.rest) {
			r.queue.observe(f, r.snapshot, x)
		}
	}

	r.walk(f, x, path.rest)
}

func (r *references) received(f *frame, tuple ssa.Value, slot int, path *projection) {
	if !aliases(path) {
		return
	}

	for _, ref := range *tuple.Referrers() {
		if x, ok := ref.(*ssa.Extract); ok && x.Index == slot {
			r.walk(f, x, path)
		}
	}
}

func (r *references) transfer(f *frame, v ssa.Value, path *projection, ref ssa.Instruction) {
	if r.queue != nil && outlivesCall(ref) {
		r.escape(f, ref, "queue reference outlives its owner")
		return
	}

	switch x := ref.(type) {
	case *ssa.MakeClosure:
		r.capture(f, v, path, x)
	case ssa.CallInstruction:
		r.argument(f, v, path, x)
	case *ssa.Send:
		r.send(f, v, path, x, x.Chan, x.X)
	case *ssa.Select:
		r.selected(f, v, path, x)
	case *ssa.Return:
		r.returned(f, v, path, x)
	case *ssa.MakeInterface:
		if !r.diagnosticCopy(f, x, path) {
			r.escape(f, x, "reference converted to an interface")
		}
	default:
		r.escape(f, ref, "reference escapes the tracked object")
	}
}

func (r *references) selected(f *frame, v ssa.Value, path *projection, x *ssa.Select) {
	slot := firstReceive

	for _, c := range x.States {
		r.send(f, v, path, x, c.Chan, c.Send)

		if c.Dir != types.RecvOnly {
			continue
		}

		if c.Chan == v && path.part == receive {
			r.received(f, x, slot, path.rest)
		}

		slot++
	}
}

type sendSite struct {
	in            *frame
	at            ssa.Instruction
	channel, data ssa.Value
	path          *projection
}

func (r *references) send(
	f *frame,
	v ssa.Value,
	path *projection,
	at ssa.Instruction,
	ch, data ssa.Value,
) {
	if data == v {
		// This lookup depends on the active trace, not just this field.
		if r.plan != nil {
			r.plan.open = true
		}

		if !r.out.flow.sends[sendSite{f, at, ch, data, path}] {
			r.escape(f, at, "message alias sent to an untracked channel")
		}
	}

	if ch == v && data != nil && path.part == receive {
		filter := r.root.filter
		filter.received = false
		r.input(demand{in: f, value: data, path: path.rest, at: at, filter: filter}, ch)
	}
}

// A field walk can record its writes before a specific consumer is bound.
func (r *references) input(q demand, channel ssa.Value) {
	if r.plan != nil {
		r.plan.writes = append(r.plan.writes, transfer{q, channel})
		return
	}

	r.out.flow.deliver(r.out, q, channel)
}

func (p *propagation) deliver(s *stream, q demand, ch ssa.Value) {
	if ch != nil {
		p.through[q.at] = true
		if p.sends == nil {
			p.sends = make(map[sendSite]bool)
		}

		p.sends[sendSite{q.in, q.at, ch, q.value, q.path}] = true
	}

	s.follow(q)
}

func (r *references) store(f *frame, v ssa.Value, path *projection, x *ssa.Store) {
	if x.Val == v {
		r.container(f, path, x)
	}

	if x.Addr != v || path.part != indirect {
		return
	}

	if r.readonly {
		r.unsafe = true
		return
	}
	// Storing a reference in a temporary cell does not send anything on
	// the channel or invoke the function that the cell points to.
	if path.contains(invoke) || path.contains(receive) {
		r.channelStore(f, path.rest, x)
		return
	}

	if inPlace(x) || r.copiedHeader(x, path.rest) {
		return
	}

	if r.queue != nil && r.queue.write(f, path, x) {
		return
	}

	r.input(r.out.flow.inputAtStore(r.root, f, path.rest, x), nil)
}

// Copying a slice header into another local gives us more aliases to
// audit. Assigning to the copy does not change the original header.
// Element writes go through IndexAddr and must still be checked.
func (r *references) copiedHeader(x *ssa.Store, path *projection) bool {
	dst, ok := fieldBase(x.Addr).(*ssa.Alloc)
	if !ok || r.root.value == nil || r.root.value == dst {
		return false
	}

	t, step := path.fields(x.Val.Type())
	if step == nil || step.part != element {
		return false
	}

	_, slice := t.Underlying().(*types.Slice)

	return slice
}

// A caller can check the error paired with a batch before passing its
// address on. That check applies to the batch initializer. It cannot
// constrain later mutations or writes through a borrowed view.
func (p *propagation) inputAtStore(q demand, f *frame, path *projection, x *ssa.Store) demand {
	next := demand{in: f, at: x, value: x.Val, path: path}

	root, ok := q.value.(*ssa.Alloc)
	if !ok || f != q.in || !before(x, q.at) || !p.index.stableInstance(root) {
		return next
	}

	addr := fieldBase(x.Addr)
	if elem, ok := addr.(*ssa.IndexAddr); ok {
		addr = elem.X
	}

	if addr == root && !p.index.loops.repeats(x.Block()) {
		next.filter.status, next.filter.positive = q.filter.status, q.filter.positive
		next.filter = p.refine(next, q.at)
	}

	return next
}

func (r *references) channelStore(f *frame, path *projection, x *ssa.Store) {
	if path == nil || path.part != receive || f.choice.root == nil {
		return
	}

	if ch, ok := x.Val.(*ssa.MakeChan); !ok || len(*ch.Referrers()) != 1 {
		r.escape(f, x, "shared channel storage")
	}
}

func (r *references) container(f *frame, path *projection, x *ssa.Store) {
	if r.readonly {
		r.unsafe = true
		return
	}

	addr := x.Addr
	for {
		switch a := addr.(type) {
		case *ssa.Parameter, *ssa.FreeVar:
			parent, outer := f.outer(addr)
			if outer == nil {
				if !r.localUpdate(f, x) {
					r.escape(f, x, "unbound container")
				}

				return
			}

			f, addr = parent, outer
		case *ssa.FieldAddr:
			path = r.out.flow.part(a.Field, path)
			addr = a.X
		case *ssa.IndexAddr:
			if _, ok := a.X.Type().Underlying().(*types.Pointer); !ok {
				r.escape(f, x, "alias stored in another slice")
				return
			}

			path = r.out.flow.part(element, path)
			addr = a.X
		case *ssa.Alloc:
			r.walk(f, a, r.out.flow.part(indirect, path))
			return
		default:
			r.escape(f, x, "alias stored outside its owner")
			return
		}
	}
}

// A local queue can be passed to a helper, but retaining the reference
// defeats the ordering used to exclude later cleanup writes.
func outlivesCall(ref ssa.Instruction) bool {
	switch ref.(type) {
	case *ssa.Go, *ssa.Defer, *ssa.MakeClosure, *ssa.Return:
		return true
	}

	return false
}

func (r *references) returned(f *frame, v ssa.Value, path *projection, x *ssa.Return) {
	if ch, ok := v.Type().Underlying().(*types.Chan); ok && ch.Dir() == types.RecvOnly &&
		!aliases(path.rest) {
		return
	}

	if f.call == nil || f.call.Value() == nil {
		r.escape(f, x, "returned alias has no closed caller")
		return
	}

	call := f.call.Value()
	if len(x.Results) == 1 {
		r.walk(f.caller, call, path)
		return
	}

	for _, u := range *call.Referrers() {
		part, ok := u.(*ssa.Extract)
		if ok && x.Results[part.Index] == v {
			r.walk(f.caller, part, path)
		}
	}
}

func (r *references) argument(f *frame, v ssa.Value, path *projection, site ssa.CallInstruction) {
	c := site.Common()
	if path.part == invoke && c.Value == v && r.callback != nil {
		r.callback(f, site)

		if !slices.Contains(c.Args, v) {
			return
		}
	}

	if r.builtinUse(f, v, path, site) {
		return
	}

	child := r.out.flow.callee(f, site)
	if child == nil {
		r.escape(f, site, "unresolved call can write the message")
		return
	}

	for i, arg := range c.Args {
		if arg != v {
			continue
		}

		if i >= len(child.fn.Params) {
			r.escape(f, site, "unsupported method adapter")
			return
		}

		r.walk(child, child.fn.Params[i], path)
	}
}
