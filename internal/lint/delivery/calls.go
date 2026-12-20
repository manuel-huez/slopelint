package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

func (f *frame) actual(v *ssa.Parameter) (ssa.Value, bool) {
	if f.call == nil || f.fn != v.Parent() {
		return nil, false
	}

	return argument(f.call.Common(), slices.Index(f.fn.Params, v))
}

func argument(c *ssa.CallCommon, i int) (ssa.Value, bool) {
	if c.IsInvoke() {
		if i == 0 {
			return c.Value, true
		}

		i--
	}

	if i < 0 || i >= len(c.Args) {
		return nil, false
	}

	return c.Args[i], true
}

func (g *callIndex) bodyOf(target *ssa.Function) *ssa.Function {
	fn := g.definition(target)
	if fn == nil || len(fn.Blocks) == 0 || g.bodies[fn].files == nil {
		return nil
	}
	// The resolved function carries the type arguments even when the
	// caller invokes it indirectly through a callback field.
	if n := max(
		fn.TypeParams().Len(),
		fn.Signature.RecvTypeParams().Len(),
	); n > 0 &&
		len(target.TypeArgs()) != n {
		return nil
	}

	if g.restricted[observe.Enclosing(fn)] {
		return nil
	}

	return fn
}

func (p *propagation) enter(parent *frame, site ssa.CallInstruction, target *ssa.Function) *frame {
	fn := p.index.calls.bodyOf(target)
	if fn == nil {
		return nil
	}

	for up := parent; up != nil; up = up.caller {
		if up.fn == fn {
			return nil
		}
	}

	return p.scope(frame{fn: fn, caller: parent, call: site})
}

func (s *stream) parameter(q demand, x *ssa.Parameter) {
	if q.in.summary {
		s.accept(arrival{param: x, path: q.path, at: q.at, test: q.in.test})
		return
	}

	if q.in.caller != nil || q.in.closure != nil {
		if actual, ok := q.in.actual(x); ok {
			s.bound(q, actual, q.in.call, q.in.caller)
		} else {
			s.callbackInputs(q, x)
		}

		return
	}

	fn := x.Parent()

	callers := s.flow.index.calls.callers(fn)
	if callers.reason != "" {
		location := q
		if callers.unknown != nil {
			location = q.from(x, callers.unknown)
		}

		s.unknown(location, callers.reason)
	}

	i := slices.Index(fn.Params, x)
	for _, site := range callers.sites {
		s.caller(q, site, i)
	}
}

func (s *stream) caller(q demand, site ssa.CallInstruction, i int) {
	actual, ok := argument(site.Common(), i)
	if !ok {
		s.unknown(q, "unbound argument")
		return
	}

	choice := q.in.choice.forward(q.in.fn, site.Common())
	if site.Common().IsInvoke() {
		choice = receiver(site.Common().Value, q.in.fn)
	}

	if s.flow.index.calls.different(choice) {
		return
	}

	if choice.root != nil && !s.flow.index.stableInstance(choice.root) {
		choice = recipient{}
	}

	if choice.field >= 0 && s.flow.index.fixedReceiver(choice) &&
		!s.flow.index.possibleOwner(choice) {
		return
	}

	parent := s.flow.scope(
		frame{
			fn:     site.Parent(),
			choice: choice,
			test:   q.in.test || s.flow.index.calls.testSite(site),
		},
	)
	if s.flow.index.calls.restricted[observe.Enclosing(site.Parent())] {
		s.unknown(q.from(actual, site), "build-dependent caller")
		return
	}

	s.bound(q, actual, site, parent)
}

// An instruction in a loop may stand for several independent instances.
// Tracing the union is safe. Correlating different iterations is not.
func (g *Index) stableInstance(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Parameter, *ssa.FreeVar:
		return true
	case ssa.Instruction:
		return !g.loops.repeats(x.Block())
	}

	return false
}

// A block can be shared by many projections of a task and by many callers.
type loopIndex map[*ssa.BasicBlock]bool

func (loops loopIndex) repeats(b *ssa.BasicBlock) bool {
	if len(b.Preds) == 0 {
		return false
	}

	if repeated, known := loops[b]; known {
		return repeated
	}

	loops[b] = cyclicBlock(b)

	return loops[b]
}

func cyclicBlock(root *ssa.BasicBlock) bool {
	todo := slices.Clone(root.Succs)
	seen := make(map[*ssa.BasicBlock]bool)

	for len(todo) > 0 {
		b := todo[0]
		todo = todo[1:]

		if b == root {
			return true
		}

		if !seen[b] {
			seen[b] = true
			todo = append(todo, b.Succs...)
		}
	}

	return false
}

func (s *stream) bound(q demand, actual ssa.Value, site ssa.CallInstruction, parent *frame) {
	if x, ok := simple(actual).(*ssa.Extract); ok {
		s.flow.bindPartner(&q, x, site.Common())
	}

	q.filter.ok, q.filter.status = nil, nil
	q.in = parent
	s.follow(q.from(actual, site))
}

func (flow *propagation) bindPartner(q *demand, x *ssa.Extract, call *ssa.CallCommon) {
	c := &q.filter

	apply := func(v ssa.Value, yes bool) bool {
		p, ok := simple(v).(*ssa.Parameter)
		if !ok || p.Parent() != q.in.fn {
			return true
		}

		other, found := argument(call, slices.Index(q.in.fn.Params, p))

		return !found || !c.partner(x, requirement{other, yes})
	}
	if c.ok == nil || apply(c.ok, true) {
		flow.index.guards(q.at, apply)
	}
}

func receiver(v ssa.Value, fn *ssa.Function) recipient {
	base := unbox(v)
	if read, ok := base.(*ssa.UnOp); ok && read.Op == token.MUL {
		if field, ok := read.X.(*ssa.FieldAddr); ok {
			return recipient{root: unbox(field.X), field: field.Field, target: fn}
		}
	}

	return recipient{root: base, field: -1, target: fn}
}

func unbox(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.UnOp:
			if src := stored(x); src != nil {
				v = src
				continue
			}

			return v
		default:
			return v
		}
	}
}

func (r recipient) forward(fn *ssa.Function, c *ssa.CallCommon) recipient {
	p, ok := r.root.(*ssa.Parameter)
	if !ok || p.Parent() != fn {
		return recipient{}
	}

	v, found := argument(c, slices.Index(fn.Params, p))
	if !found {
		return recipient{}
	}

	if r.field < 0 {
		return receiver(v, r.target)
	}

	r.root = unbox(v)

	return r
}

func (g *callIndex) different(r recipient) bool {
	box, ok := r.root.(*ssa.MakeInterface)
	if !ok || r.field >= 0 {
		return false
	}

	impl := g.concreteMethod(box.X.Type(), r.target.Object().(*types.Func))

	return impl != nil && impl != r.target
}

func (s *stream) call(q demand, call *ssa.Call, slot int) {
	if b, ok := call.Call.Value.(*ssa.Builtin); ok {
		s.builtin(q, call, b.Name())
		return
	}

	q.filter = s.flow.refine(q, q.at)
	if call.Call.IsInvoke() {
		s.invokeResult(q, call, slot)
		return
	}

	target := call.Call.StaticCallee()
	if s.collectionCall(q, call, target) {
		return
	}

	if target == nil {
		s.callbackResult(q, call, slot)
		return
	}

	s.returns(q, call, slot, target)
}

func (s *stream) invokeResult(q demand, call *ssa.Call, slot int) {
	c := call.Common()

	s.flow.through[call] = true
	if concrete, ok := actualReceiver(q.in, c.Value).(*ssa.MakeInterface); ok {
		s.returns(q, call, slot, s.flow.index.calls.concreteMethod(concrete.X.Type(), c.Method))
		return
	}

	if target := s.flow.index.selectedMethod(q.in, c); target != nil {
		s.returns(q, call, slot, target)

		return
	}

	choices := s.flow.index.resultTargets(c)
	if len(choices) == 0 {
		s.unknown(q.from(call, call), "unresolved interface result")
	}

	for _, target := range choices {
		s.substitute(q, call, slot, target)
	}
}

func actualReceiver(f *frame, v ssa.Value) ssa.Value {
	for f != nil {
		v = unbox(v)

		x, ok := v.(*ssa.Parameter)
		if !ok {
			break
		}

		actual, known := f.actual(x)
		if !known {
			break
		}

		v, f = actual, f.caller
	}

	return v
}

func (g *Index) selectedMethod(f *frame, c *ssa.CallCommon) *ssa.Function {
	r := receiver(c.Value, nil)

	for f != nil {
		current := f.choice
		if current.target != nil && current.root == r.root && current.field == r.field {
			if r.field >= 0 && !g.fixedReceiver(r) {
				return nil
			}

			return g.calls.concreteMethod(current.target.Params[0].Type(), c.Method)
		}

		if f.call == nil {
			return nil
		}

		r = r.forward(f.fn, f.call.Common())
		f = f.caller
	}

	return nil
}

func (s *stream) returns(q demand, call *ssa.Call, slot int, fn *ssa.Function) {
	child := s.flow.enter(q.in, call, fn)
	if child == nil {
		s.unknown(q.from(call, call), "missing or recursive call result")
		return
	}

	s.results(q, child, slot)
}

func (s *stream) results(q demand, child *frame, slot int) {
	for _, b := range child.fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok || b == child.fn.Recover {
			continue
		}

		if slot >= len(ret.Results) {
			s.unknown(q, "unsupported result slot")
			continue
		}

		next := q.from(ret.Results[slot], ret)
		next.in = child
		next.filter.pair = 0

		next.filter.status = nil
		if i := q.filter.pair - 1; i >= 0 && i < len(ret.Results) {
			other := ret.Results[i]
			if s.flow.conflict(child, other, ret, q.filter.positive) {
				continue
			}

			next.filter.status = other
			if part, ok := simple(next.value).(*ssa.Extract); ok {
				next.filter.partner(part, requirement{other, q.filter.positive})
			}
		}

		s.whenReturned(next)
	}

	if child.fn.Recover != nil && s.flow.index.calls.mayRecover(child.fn) {
		q.in = child
		s.unknown(q, "deferred call may recover")
	}
}

// A returned continuation may itself call the handler. Activate a guarded
// exit only after a matching input arrives. A cycle cannot seed itself.
func (s *stream) whenReturned(q demand) {
	var (
		check    *ssa.TypeAssert
		positive bool
	)

	s.flow.index.guards(q.at, func(v ssa.Value, yes bool) bool {
		x, ok := v.(*ssa.Extract)
		if !ok || x.Index != 1 {
			return true
		}

		a, ok := x.Tuple.(*ssa.TypeAssert)
		if !ok || types.IsInterface(a.AssertedType) || !astutil.StateShape(a.AssertedType, true) {
			return true
		}

		check, positive = a, yes

		return false
	})

	if check == nil {
		s.follow(q)
		return
	}

	enabled := false

	s.flow.input(demand{in: q.in, value: check.X, at: check}).each(func(v arrival) {
		if !enabled &&
			s.flow.index.mayPass(v, check.AssertedType, positive) {
			enabled = true

			s.follow(q)
		}
	})
}

// Export data can contain distinct copies of a package's type names.
// Only exclude an edge if identity or disjointness is certain.
func (g *Index) mayPass(v arrival, want types.Type, positive bool) bool {
	if v.param != nil || v.reason != "" {
		return true
	}

	if v.typ == nil {
		return !positive
	}

	actual, target := g.Canonical(v.typ), g.Canonical(want)
	if types.Identical(actual, target) {
		return positive
	}

	return !positive || !disjoint(actual, target)
}

func disjoint(a, b types.Type) bool {
	a, b = types.Unalias(a), types.Unalias(b)
	if _, ok := a.(*types.TypeParam); ok {
		return false
	}

	if _, ok := b.(*types.TypeParam); ok {
		return false
	}

	switch x := a.(type) {
	case *types.Pointer:
		y, ok := b.(*types.Pointer)
		return !ok || disjoint(x.Elem(), y.Elem())
	case *types.Basic:
		_, ok := b.(*types.Basic)
		return !ok || !types.Identical(a, b)
	case *types.Named:
		y, ok := b.(*types.Named)
		return !ok || x.Obj().Name() != y.Obj().Name()
	}

	switch b.(type) {
	case *types.Pointer, *types.Named, *types.Basic:
		return true
	}

	return false
}

func (g *callIndex) mayRecover(fn *ssa.Function) bool {
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if d, ok := ins.(*ssa.Defer); ok {
				if unlock(d.Call.StaticCallee()) {
					continue
				}

				callee := g.definition(d.Call.StaticCallee())
				if callee == nil || len(callee.Blocks) == 0 || callsRecover(callee) {
					return true
				}
			}
		}
	}

	return false
}

func callsRecover(fn *ssa.Function) bool {
	for _, b := range fn.Blocks {
		for _, op := range b.Instrs {
			if c, ok := op.(*ssa.Call); ok {
				if name, ok := c.Call.Value.(*ssa.Builtin); ok && name.Name() == "recover" {
					return true
				}
			}
		}
	}

	return false
}
