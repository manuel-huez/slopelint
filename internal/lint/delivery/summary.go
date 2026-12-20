package delivery

import (
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Describe an interface result in terms of its formal arguments. Client
// decorators can invoke the same interface again. A recursive edge consumes
// a shared summary, so N decorators do not require N! call chains.
type output struct {
	fn     *ssa.Function
	slot   int
	path   *projection
	filter condition
}

func (s *stream) substitute(q demand, call *ssa.Call, slot int, target *ssa.Function) {
	if aliases(q.path) {
		s.returns(q, call, slot, target)
		return
	}

	// Tuple partners have already been bound to this call. No SSA value
	// from its caller may affect the parameterized body.
	q.filter.status, q.filter.ok = nil, nil
	sig := output{target, slot, q.path, q.filter}

	s.flow.summary(q, sig).each(func(v arrival) { s.flow.bindArrival(s, q, call, target, v) })
}

func (p *propagation) summary(q demand, sig output) *stream {
	if p.summaries == nil {
		p.summaries = make(map[output]*stream)
	}

	result := p.summaries[sig]
	if result == nil {
		result = &stream{flow: p}
		p.summaries[sig] = result
		result.results(q, p.scope(frame{fn: sig.fn, summary: true}), sig.slot)
	}

	return result
}

func (p *propagation) bindArrival(
	s *stream,
	q demand,
	call *ssa.Call,
	target *ssa.Function,
	v arrival,
) {
	if v.param == nil {
		v.test = v.test || q.in.test
		s.accept(v)

		return
	}

	ctx := frame{fn: target, call: call}

	arg, ok := ctx.actual(v.param)
	if !ok || aliases(v.path) {
		s.unknown(q, "unbound summary input")
		return
	}

	parent := *q.in
	parent.test = parent.test || v.test
	s.follow(demand{in: p.scope(parent), value: arg, path: v.path, at: call})
}

// Without a known receiver we need a closed set of implementations.
// Check every observed conversion, including a wrapper that promotes just
// this method. A list of matching declaration names is insufficient.
func (g *Index) resultTargets(c *ssa.CallCommon) []*ssa.Function {
	if choices, known := g.calls.invocations[c]; known {
		return choices
	}

	g.calls.invocations[c] = nil
	if !g.localContract(c.Method) {
		return nil
	}

	choices := g.calls.targets(c)
	for _, fn := range choices {
		if !supports(fn, c) || g.calls.bodyOf(fn) == nil {
			return nil
		}
	}

	for t := range g.calls.boxed {
		if !g.calls.accounted(t, c, choices) {
			return nil
		}
	}

	g.calls.invocations[c] = choices

	return choices
}

func (g *callIndex) accounted(t types.Type, c *ssa.CallCommon, choices []*ssa.Function) bool {
	if types.IsInterface(t) {
		return true
	}

	obj, _, _ := types.LookupFieldOrMethod(t, true, c.Method.Pkg(), c.Method.Name())

	method, ok := obj.(*types.Func)
	if !ok || !possibleReceiver(t, c.Value.Type()) {
		return true
	}

	return slices.Contains(choices, g.defs[method.Origin().FullName()])
}

func (g *Index) localContract(method *types.Func) bool {
	if !method.Exported() {
		return true
	}

	sig := method.Signature()
	for _, tuple := range []*types.Tuple{sig.Params(), sig.Results()} {
		for v := range tuple.Variables() {
			if t := g.Named(
				types.Unalias(v.Type()),
			); t != nil && t.Obj().Pkg() != nil &&
				g.Packages[t.Obj().Pkg().Path()] != nil {
				return true
			}
		}
	}

	return false
}
