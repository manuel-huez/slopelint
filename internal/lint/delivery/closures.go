package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Keep the lexical environment and the invocation separate. A callback
// can be passed through a helper or captured by a goroutine before use.
func (p *propagation) callee(f *frame, site ssa.CallInstruction) *frame {
	if site.Common().IsInvoke() {
		return nil
	}

	env, v := p.callable(f, site.Common().Value)
	switch x := v.(type) {
	case *ssa.Function:
		return p.enter(f, site, x)
	case *ssa.MakeClosure:
		child := p.enter(f, site, x.Fn.(*ssa.Function))
		if child == nil {
			return nil
		}

		captured := *child
		captured.closure, captured.lexical = x, env

		return p.scope(captured)
	}

	return nil
}

// A by-value configuration can hold the producer or a visitor. Follow
// the selected field only while each read has one unaliased definition.
func (p *propagation) callable(env *frame, v ssa.Value) (*frame, ssa.Value) {
	var path *projection

	for env != nil && v != nil {
		switch x := unbox(v).(type) {
		case *ssa.Parameter:
			env, v = env.outer(x)
		case *ssa.Field:
			path = p.part(x.Field, path)
			v = x.X
		case *ssa.UnOp:
			switch src := x.X.(type) {
			case *ssa.FreeVar:
				env, v = env.lexical, env.captured(x)
			case *ssa.Global:
				env, v = p.globalCallback(src)
			default:
				v, path = p.callbackField(x, path)
			}
		case *ssa.Call:
			return p.factory(env, x)
		default:
			if path == nil {
				return env, x
			}

			return nil, nil
		}
	}

	return nil, nil
}

// A global function may be nil during initialization. In that case the
// call cannot return a value or write through its arguments. Otherwise
// its only possible body comes from the unique, unaliased initializer.
func (p *propagation) globalCallback(g *ssa.Global) (*frame, ssa.Value) {
	if g.Object() == nil {
		return nil, nil
	}

	if _, ok := g.Object().Type().Underlying().(*types.Signature); !ok {
		return nil, nil
	}

	write := p.index.onlyInitializer(g)
	if write == nil {
		return nil, nil
	}

	return p.scope(frame{fn: write.Parent(), test: p.index.calls.testSite(write)}), write.Val
}

// Keep the factory call as the environment for a returned closure. A
// second return or a computed function value needs a wider call set.
func (p *propagation) factory(env *frame, call *ssa.Call) (*frame, ssa.Value) {
	f := p.enter(env, call, call.Common().StaticCallee())
	if f == nil || f.fn.Recover != nil || len(f.fn.FreeVars) != 0 {
		return nil, nil
	}

	var result ssa.Value

	for _, b := range f.fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}

		if result != nil || len(ret.Results) != 1 {
			return nil, nil
		}

		result = ret.Results[0]
	}

	return f, result
}

func (p *propagation) callbackField(read *ssa.UnOp, path *projection) (ssa.Value, *projection) {
	addr := read.X
	for {
		field, ok := addr.(*ssa.FieldAddr)
		if !ok {
			break
		}

		addr = field.X
		path = p.part(field.Field, path)
	}

	root, ok := addr.(*ssa.Alloc)
	if !ok || read.Op != token.MUL {
		return nil, nil
	}

	d := localDefinition(root, read, path)
	if d.store == nil {
		return nil, nil
	}

	return d.store.Val, d.path
}

func (f *frame) captured(x *ssa.UnOp) ssa.Value {
	free, ok := x.X.(*ssa.FreeVar)
	if !ok || x.Op != token.MUL || f.closure == nil {
		return nil
	}

	value, found := f.binding(free)
	if !found {
		return nil
	}

	a, ok := value.(*ssa.Alloc)
	if !ok {
		return nil
	}

	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, nil)

	if len(c.writes) != 1 || !onlyCapturedReads(c.exposed) {
		return nil
	}

	for w := range c.writes {
		if before(w, f.closure) {
			return w.Val
		}
	}

	return nil
}

func uniqueClosure(fn *ssa.Function) *ssa.MakeClosure {
	uses := fn.Referrers()
	if uses == nil || len(*uses) != 1 {
		return nil
	}

	binding, _ := (*uses)[0].(*ssa.MakeClosure)

	return binding
}

func (f *frame) binding(v *ssa.FreeVar) (ssa.Value, bool) {
	if f.closure == nil || f.lexical == nil || v.Parent() != f.fn || f.closure.Fn != f.fn {
		return nil, false
	}

	i := slices.Index(f.fn.FreeVars, v)
	if i < 0 || i >= len(f.closure.Bindings) {
		return nil, false
	}

	return f.closure.Bindings[i], true
}

// The address of a container can be passed as a parameter or captured
// in a closure. Follow the corresponding caller or lexical scope.
func (f *frame) outer(v ssa.Value) (*frame, ssa.Value) {
	switch x := v.(type) {
	case *ssa.Parameter:
		if arg, ok := f.actual(x); ok {
			return f.caller, arg
		}
	case *ssa.FreeVar:
		if arg, ok := f.binding(x); ok {
			return f.lexical, arg
		}
	}

	return nil, nil
}

func (r *references) capture(f *frame, v ssa.Value, path *projection, x *ssa.MakeClosure) {
	child := r.out.flow.scope(frame{fn: x.Fn.(*ssa.Function), caller: f, lexical: f, closure: x})
	for i, b := range x.Bindings {
		if b == v {
			r.walk(child, child.fn.FreeVars[i], path)
		}
	}
}

func (s *stream) callbackResult(q demand, site *ssa.Call, slot int) {
	child := s.flow.callee(q.in, site)
	if child == nil {
		s.unknown(q.from(site, site), "unresolved function result")
		return
	}

	s.results(q, child, slot)
}

func (s *stream) callbackInputs(q demand, x *ssa.Parameter) {
	binding := q.in.closure
	if binding == nil || q.in.lexical == nil {
		s.unknown(q, "unbound function argument")
		return
	}

	r := references{out: s, seen: make(map[demand]bool)}
	i := slices.Index(q.in.fn.Params, x)
	r.callback = func(f *frame, call ssa.CallInstruction) {
		value, ok := argument(call.Common(), i)
		if !ok {
			s.unknown(q, "unbound callback parameter")
			return
		}

		s.bound(q, value, call, f)
	}
	r.walk(q.in.lexical, binding, s.flow.part(invoke, nil))
}
