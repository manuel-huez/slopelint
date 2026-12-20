// Package delivery traces possible message types through Go queues and their callers.
package delivery

import (
	"cmp"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Every query starts at an actual operand. A projection selects just the
// part of an aggregate that can affect it. A negative step crosses storage.
const (
	indirect = -1 - iota
	element
	receive
	invoke
)

type projection struct {
	part  int
	rest  *projection
	depth int
}

func (p *projection) contains(step int) bool {
	for ; p != nil; p = p.rest {
		if p.part == step {
			return true
		}
	}

	return false
}

// Storing a channel in a collection changes which senders can supply a
// later receive. The writer pass can follow one channel and its payload,
// but does not bind a second channel selected by that payload.
func (p *projection) nestedChannel() bool {
	for ; p != nil; p = p.rest {
		if p.part == element || p.part == receive {
			return p.rest.contains(receive)
		}
	}

	return false
}

// A frame entered for a return or an effect has one calling context.
// When looking for inputs to an unbound parameter, all callers contribute.
// The choice identifies the receiver that must match on that path.
type frame struct {
	fn      *ssa.Function
	caller  *frame
	call    ssa.CallInstruction
	closure *ssa.MakeClosure
	lexical *frame
	choice  recipient
	test    bool
	summary bool
}

type recipient struct {
	root   ssa.Value
	field  int
	target *ssa.Function
}

type demand struct {
	in     *frame
	value  ssa.Value
	path   *projection
	at     ssa.Instruction
	filter condition
}

type arrival struct {
	param  *ssa.Parameter
	path   *projection
	typ    types.Type // nil is the nil interface. A boxed nil still has a type.
	at     ssa.Instruction
	reason string
	test   bool
}

// A feedback edge is an ordinary subscription. Adding a reader replays
// existing inputs. Each distinct origin crosses it once.
// An unavailable input is itself a fact, never an empty set of messages.
type stream struct {
	flow   *propagation
	test   bool
	values []arrival
	uses   []func(arrival)
}

type propagation struct {
	edges     map[edge]bool
	sends     map[sendSite]bool
	summaries map[output]*stream
	index     *Index
	frames    map[frame]*frame
	values    map[demand]*stream
	work      []func()
	through   map[ssa.Instruction]bool
	queued    bool
	budget    int
	failed    bool
}
type edge struct{ from, to *stream }

func (p *propagation) part(i int, rest *projection) *projection {
	const maxProjectionDepth = 128

	key := projection{part: i, rest: rest, depth: 1}
	if rest != nil {
		if rest.depth >= maxProjectionDepth {
			p.failed = true
			return rest
		}

		key.depth += rest.depth
	}

	if prior := p.index.parts[key]; prior != nil {
		return prior
	}

	p.index.parts[key] = &key

	return &key
}

func (p *propagation) scope(key frame) *frame {
	if key.closure == nil && key.fn.Parent() != nil && len(key.fn.FreeVars) > 0 {
		if closure := uniqueClosure(key.fn); closure != nil {
			key.closure = closure
			key.lexical = p.scope(frame{fn: closure.Parent(), test: key.test})
		}
	}

	key.test = key.test || p.index.calls.bodies[key.fn].test || key.caller != nil && key.caller.test
	if prior := p.frames[key]; prior != nil {
		return prior
	}

	p.frames[key] = &key

	return &key
}

func (p *propagation) input(q demand) *stream {
	// The element of a slice can be changed through another header.
	// A check on its status does not constrain a past write to its payload.
	if q.path != nil && q.path.part == element {
		p.queued = true
		q.filter.field, q.filter.subject = nil, nil
	}

	if old := p.values[q]; old != nil {
		return old
	}

	out := &stream{flow: p, test: q.in.test}

	p.values[q] = out
	if q.path.nestedChannel() {
		out.unknown(q, "channel selected from a collection or another channel")
	} else {
		p.enqueue(func() { out.visit(q) })
	}

	return out
}

func (s *stream) accept(v arrival) {
	v.test = v.test || s.test
	if slices.Contains(s.values, v) {
		return
	}

	s.values = append(s.values, v)
	for _, use := range s.uses {
		s.flow.enqueue(func() { use(v) })
	}
}

func (s *stream) each(fn func(arrival)) {
	s.uses = append(s.uses, fn)
	for _, v := range s.values {
		s.flow.enqueue(func() { fn(v) })
	}
}

func (s *stream) follow(q demand) {
	if s.flow.failed {
		return
	}

	e := edge{s.flow.input(q), s}
	if !s.flow.edges[e] {
		s.flow.edges[e] = true
		e.from.each(s.accept)
	}
}

func (s *stream) unknown(q demand, reason string) {
	s.accept(arrival{reason: reason, at: q.at, test: q.in.test})
}

func (p *propagation) enqueue(fn func()) {
	if len(p.work) >= p.budget {
		p.failed = true
		return
	}

	p.work = append(p.work, fn)
}

func (p *propagation) run() {
	for len(p.work) != 0 && !p.failed {
		if p.budget <= 0 {
			p.failed = true
			return
		}

		p.budget--
		next := p.work[0]
		p.work[0] = nil
		p.work = p.work[1:]

		next()
	}
}

// Trace refines one open input set. Only an exhaustive result can close it.
func (g *Index) Trace(
	limit int,
	check *ssa.TypeAssert,
	accepted []types.Type,
	route *observe.StateRoute,
) {
	const perState = 2048

	p := &propagation{
		edges:   make(map[edge]bool),
		index:   g,
		frames:  make(map[frame]*frame),
		values:  make(map[demand]*stream),
		through: make(map[ssa.Instruction]bool),
		budget:  limit * perState,
	}
	f := p.scope(frame{fn: check.Parent()})
	inputs := p.input(demand{in: f, value: check.X, at: check})
	p.run()

	if !p.queued {
		return
	}

	if p.failed {
		inputs.accept(arrival{reason: "analysis limit", at: check})
	}

	p.describe(inputs.values, accepted, route)
}

func (p *propagation) describe(values []arrival, accepted []types.Type, route *observe.StateRoute) {
	evidence := new(observe.Delivery)
	production := false

	for at := range p.through {
		evidence.Through = append(evidence.Through, p.index.calls.span(at))
	}

	slices.SortFunc(evidence.Through, observe.BySource)
	evidence.Through = slices.Compact(evidence.Through)

	for _, v := range values {
		a := observe.StateOrigin{At: p.index.calls.span(v.at), Test: v.test, Reason: v.reason}
		if v.param != nil {
			a.Reason = "unbound input"
		}

		if a.Reason != "" {
			evidence.Blocked = append(evidence.Blocked, a)
			continue
		}

		a.Type = "nil"
		if v.typ != nil {
			a.Type = types.TypeString(types.Unalias(v.typ), nil)
		}

		evidence.Origins = append(evidence.Origins, a)
		production = production || !v.test
		addInput(route, v.test, a.Type, p.index.matches(v.typ, accepted))
	}

	slices.SortFunc(evidence.Origins, originOrder)
	slices.SortFunc(evidence.Blocked, originOrder)
	evidence.Origins = slices.Compact(evidence.Origins)
	evidence.Blocked = slices.Compact(evidence.Blocked)
	route.Delivery = evidence
	route.Unresolved = len(evidence.Blocked) > 0 || !production
}

func originOrder(a, b observe.StateOrigin) int {
	return cmp.Or(
		cmp.Compare(a.Type, b.Type),
		cmp.Compare(a.Reason, b.Reason),
		observe.BySource(a.At, b.At),
		cmp.Compare(testOrder(a.Test), testOrder(b.Test)),
	)
}

func testOrder(test bool) int {
	if test {
		return 1
	}

	return 0
}

func (g *Index) matches(t types.Type, accepted []types.Type) bool {
	if t == nil {
		return false
	}

	return slices.ContainsFunc(
		accepted,
		func(want types.Type) bool { return types.Identical(g.Canonical(t), g.Canonical(want)) },
	)
}

func addInput(route *observe.StateRoute, test bool, name string, accepted bool) {
	inputs, rejected := &route.Production, &route.Rejected
	if test {
		inputs, rejected = &route.Tests, &route.RejectedTests
	}

	addName(inputs, name)

	if !accepted {
		addName(rejected, name)
	}
}

func addName(names *[]string, name string) {
	if i, found := slices.BinarySearch(*names, name); !found {
		*names = slices.Insert(*names, i, name)
	}
}
