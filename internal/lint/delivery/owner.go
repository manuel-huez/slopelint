package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"golang.org/x/tools/go/ssa"
)

// The shared graph represents one arbitrary object, not all allocations
// at a constructor site. Its receiver may be chosen at runtime, but it
// must be fixed before the object escapes. Track queue fields separately.
type ownership struct {
	open      bool
	immutable map[int]bool
}

func (g *Index) ownerType(t types.Type) *types.Named {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return nil
	}

	typ := g.Named(types.Unalias(ptr.Elem()))
	if typ == nil || !astutil.PackageType(typ) || typ.TypeArgs().Len() != 0 {
		return nil
	}

	return typ
}

// Index pointer uses once. A queue type can have many independent consumers.
func (g *Index) indexPointer(v ssa.Value) {
	if typ := g.ownerType(v.Type()); typ != nil && g.Packages[typ.Obj().Pkg().Path()] != nil {
		g.pointers[typ] = append(g.pointers[typ], v)
	}
}

func (g *Index) owner(t types.Type) *ownership {
	typ := g.ownerType(t)
	if typ == nil || len(g.pointers[typ]) == 0 {
		return nil
	}

	if prior := g.owners[typ]; prior != nil {
		return prior
	}

	info := &ownership{immutable: make(map[int]bool)}

	g.owners[typ] = info
	for _, v := range g.pointers[typ] {
		if v.Referrers() == nil || !g.confined(typ, v) {
			info.open = true
			break
		}
	}

	return info
}

func (g *Index) confined(typ *types.Named, v ssa.Value) bool {
	for _, use := range *v.Referrers() {
		switch x := use.(type) {
		case *ssa.FieldAddr, *ssa.DebugRef, *ssa.BinOp, *ssa.Phi, *ssa.MakeClosure, *ssa.Return:
			continue
		case *ssa.Store:
			if x.Val == v && capturedLocal(x) {
				continue
			}
		case ssa.CallInstruction:
			if g.knownOwnerCall(x.Common(), v, typ) {
				continue
			}
		}

		return false
	}

	return true
}

// SSA moves captured parameters to a local cell. Its copies are still
// indexed by their concrete pointer type. A persistent alias is different.
func capturedLocal(write *ssa.Store) bool {
	a, ok := write.Addr.(*ssa.Alloc)
	if !ok {
		return false
	}

	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, nil)

	return len(c.writes) == 1 && onlyCapturedReads(c.exposed)
}

func (g *Index) knownOwnerCall(c *ssa.CallCommon, v ssa.Value, t *types.Named) bool {
	fn := g.calls.definition(c.StaticCallee())
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}

	for i, a := range c.Args {
		if a != v {
			continue
		}

		if i >= len(fn.Params) ||
			!types.Identical(g.Canonical(fn.Params[i].Type()), types.NewPointer(t)) {
			return false
		}
	}

	return true
}

func (g *Index) fixedReceiver(r recipient) bool {
	if r.root == nil || r.field < 0 || !g.stableInstance(r.root) {
		return false
	}

	info := g.owner(r.root.Type())
	if info == nil || info.open {
		return false
	}

	if result, seen := info.immutable[r.field]; seen {
		return result
	}

	refs := g.fields[deadcode.FieldKey(r.root.Type(), []int{r.field})]

	good := len(refs) > 0
	for _, ref := range refs {
		if !initializedField(ref) {
			good = false
			break
		}
	}

	info.immutable[r.field] = good

	return good
}

func initializedField(addr *ssa.FieldAddr) bool {
	written := false

	for _, use := range *addr.Referrers() {
		switch x := use.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			a, ok := addr.X.(*ssa.Alloc)
			if written || !ok || x.Addr != addr || !initialStore(a, x, addr) {
				return false
			}

			written = true
		case *ssa.DebugRef:
		default:
			return false
		}
	}

	return true
}

func initialStore(a *ssa.Alloc, store *ssa.Store, addr *ssa.FieldAddr) bool {
	// Only direct initialization of fresh storage. A setter, a loop-carried
	// write or a second write through another address loses the relation.
	if a.Block() != store.Block() {
		return false
	}

	for _, ref := range *a.Referrers() {
		if field, ok := ref.(*ssa.FieldAddr); ok {
			if field.Field == addr.Field && field != addr && !before(store, field) {
				return false
			}

			continue
		}

		if !before(store, ref) {
			return false
		}
	}

	return true
}

func (q demand) queueField() *projection {
	r := q.in.choice
	if r.root != q.value || r.field < 0 || q.path == nil || q.path.part != indirect {
		return nil
	}

	p := q.path.rest
	if p == nil || p.part < 0 || p.rest == nil {
		return nil
	}

	if p.rest.part != element && p.rest.part != receive {
		return nil
	}

	return p
}

func (s *stream) shared(q demand) bool {
	p := q.queueField()
	if p == nil {
		return false
	}

	s.flow.queued = true
	r := q.in.choice
	key := deadcode.FieldKey(r.root.Type(), []int{p.part})

	refs := s.flow.index.fields[key]
	if len(refs) == 0 || !s.flow.index.fixedReceiver(r) {
		s.unknown(q, "receiver or queue ownership is open")
		return true
	}

	field := queueField{key, r.field, p.rest, q.filter, q.in.test}
	selected := s.flow.index.queueRefs(refs, r)

	plan, ok := s.flow.index.queues[field]
	if ok && slices.Equal(plan.refs, selected) {
		// Sharing the traversal must not let one worker pass a limit
		// just because another worker was checked first.
		s.flow.budget -= plan.cost
		if s.flow.budget <= 0 {
			s.flow.failed = true
			return true
		}
	} else {
		before := s.flow.budget

		plan = s.flow.queueWriters(s, q, field, selected)
		if !plan.open && !s.flow.failed {
			plan.cost = before - s.flow.budget
			s.flow.index.queues[field] = plan
		}
	}

	s.flow.applyQueue(s, plan.writes, r.target)

	return true
}

// Literal recipients can exclude a writer for just one worker. Only
// share the plan between workers with the same set of references.
func (g *Index) queueRefs(refs []*ssa.FieldAddr, r recipient) []*ssa.FieldAddr {
	selected := make([]*ssa.FieldAddr, 0, len(refs))
	for _, ref := range refs {
		r.root = unbox(ref.X)
		if g.possibleOwner(r) {
			selected = append(selected, ref)
		}
	}

	return selected
}

// The storage, projection and checked receive determine the transport.
// Inputs remain symbolic until they are applied to a particular worker.
type queueField struct {
	key      string
	receiver int
	path     *projection
	filter   condition
	test     bool
}

type transfer struct {
	input   demand
	channel ssa.Value
}

type queuePlan struct {
	refs   []*ssa.FieldAddr
	writes []transfer
	cost   int
	open   bool
}

func (p *propagation) queueWriters(
	s *stream,
	q demand,
	field queueField,
	refs []*ssa.FieldAddr,
) queuePlan {
	var life *queueLife
	if field.path.part == element {
		life = &queueLife{index: p.index, key: field.key, contents: field.path}
	}

	plan := queuePlan{refs: refs}
	w := references{
		out:   s,
		plan:  &plan,
		queue: life,
		root:  demand{filter: field.filter},
		seen:  make(map[demand]bool),
	}

	for _, ref := range refs {
		choice := recipient{root: unbox(ref.X), field: field.receiver}
		f := p.scope(
			frame{
				fn:     ref.Parent(),
				choice: choice,
				test:   field.test || p.index.calls.testSite(ref),
			},
		)
		w.walk(f, ref, p.part(indirect, field.path))
	}

	clears, closed := life.visibleClears()
	if !closed {
		s.unknown(q, "a borrowed queue may observe cleared storage")
	}

	for _, clear := range clears {
		w.input(clear, nil)
	}

	plan.open = plan.open || !closed || w.unsafe

	return plan
}

// Bind the consumer only now. Nested closures can share their lexical
// scope and caller. Reuse those frames within this application.
func (p *propagation) applyQueue(s *stream, writes []transfer, target *ssa.Function) {
	bound := make(map[*frame]*frame)

	var bind func(*frame) *frame

	bind = func(f *frame) *frame {
		if f == nil || bound[f] != nil {
			return bound[f]
		}

		next := *f
		if next.choice.root != nil {
			next.choice.target = target
		}

		next.caller = bind(f.caller)
		next.lexical = bind(f.lexical)
		bound[f] = p.scope(next)

		return bound[f]
	}

	for _, w := range writes {
		w.input.in = bind(w.input.in)
		p.deliver(s, w.input, w.channel)
	}
}

// A caller can create a second instance with a different implementation.
// The same constructor and field address do not make those queues aliases.
func (g *Index) possibleOwner(choice recipient) bool {
	switch v := choice.root.(type) {
	case *ssa.Alloc:
		return g.initialRecipient(v, nil, choice)
	case *ssa.Call:
		callee := g.calls.definition(v.Call.StaticCallee())
		if callee == nil || callee.Recover != nil || len(callee.Blocks) == 0 {
			return true
		}

		for _, b := range callee.Blocks {
			ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
			if !ok || len(ret.Results) != 1 {
				continue
			}

			a, ok := ret.Results[0].(*ssa.Alloc)
			if !ok || g.initialRecipient(a, v, choice) {
				return true
			}
		}

		return false
	}

	return true
}

func (g *Index) initialRecipient(a *ssa.Alloc, ctor *ssa.Call, choice recipient) bool {
	for _, u := range *a.Referrers() {
		field, ok := u.(*ssa.FieldAddr)
		if !ok || field.Field != choice.field {
			continue
		}

		for _, use := range *field.Referrers() {
			write, ok := use.(*ssa.Store)
			if !ok {
				continue
			}

			v := write.Val
			if arg, ok := v.(*ssa.Parameter); ok && ctor != nil {
				i := slices.Index(arg.Parent().Params, arg)
				if i < 0 || i >= len(ctor.Call.Args) {
					return true
				}

				v = ctor.Call.Args[i]
			}

			if !g.calls.different(receiver(v, choice.target)) {
				return true
			}
		}
	}
	// With no write the recipient is a nil interface. It cannot dispatch.
	return false
}
