package model

import (
	"go/types"

	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Build the original and the edited function in the same circuit. A
// selector inverts one decision on the path where it would be changed.
// Reuse the circuit across all the edits to this function.
type program struct {
	circuit
	loops
	query     Query
	symbols   map[ssa.Value]value
	fields    []projection
	layouts   map[*types.Struct]layout
	texts     literals
	constants map[string]value
	selectors map[*ssa.If]z.Lit
	active    map[*ssa.Function]bool
	budget    int
	invalid   bool
	effects   z.Lit
	opaque    z.Lit
}

type projection struct {
	arg   *ssa.Parameter
	field int
	value value
}

func (f *frame) project(src ssa.Value, field int, x ssa.Value) value {
	p := f.program
	if p.layouts != nil {
		return value{data: p.field(src.Type(), f.get(src).data, field)}
	}

	arg, ok := src.(*ssa.Parameter)
	if !ok || !f.root() {
		return value{}
	}

	for _, prior := range p.fields {
		if prior.arg == arg && prior.field == field {
			return prior.value
		}
	}

	v := p.shared(x)
	p.fields = append(p.fields, projection{arg, field, v})

	return v
}

type frame struct {
	program  *program
	fn       *ssa.Function
	original *frame
	reached  []z.Lit
	edges    [][2]z.Lit
	values   map[ssa.Value]value
	tuples   map[ssa.Value][]value
	slots    map[ssa.Value]word
	copies   map[ssa.Value]*ssa.Parameter
	results  []value
	returned z.Lit
}

func (p *program) newFrame(fn *ssa.Function) *frame {
	return &frame{
		program: p, fn: fn,
		reached:  make([]z.Lit, len(fn.Blocks)),
		edges:    make([][2]z.Lit, len(fn.Blocks)),
		values:   make(map[ssa.Value]value),
		returned: p.F,
	}
}

func (f *frame) root() bool { return f.fn == f.program.query.Function }

func (p *program) build(original *frame) *frame {
	if len(p.query.Function.Blocks[0].Instrs) > p.budget {
		return nil
	}

	f := p.newFrame(p.query.Function)

	f.original = original
	for _, arg := range f.fn.Params {
		f.values[arg] = p.shared(arg)
	}

	for _, free := range f.fn.FreeVars {
		f.values[free] = p.shared(free)
	}

	f.copies = parameterCopies(f.fn)
	if !f.compile() {
		return nil
	}

	return f
}

// Inlining is restricted to closed, effect-free calls. If the callee
// cannot be translated, the instruction must still occur at the same
// point with the same arguments on both paths.
func (f *frame) inline(call *ssa.Call) []value {
	p := f.program
	if p.query.Resolve == nil || !p.supports(call.Type()) {
		return nil
	}

	fn := p.query.Resolve(call)
	if fn == nil || p.active[fn] || len(fn.FreeVars) != 0 || len(fn.Blocks) > p.budget ||
		len(fn.Params) != len(call.Call.Args) {
		return nil
	}

	sub := p.newFrame(fn)
	for i, param := range fn.Params {
		arg := call.Call.Args[i]
		if !types.Identical(param.Type(), arg.Type()) {
			return nil
		}

		sub.values[param] = f.get(arg)
	}

	if !sub.compile() {
		return nil
	}

	return sub.results
}

func (f *frame) compile() bool {
	p := f.program

	fn := f.fn
	if len(fn.Blocks) == 0 || len(fn.Blocks) > p.budget || fn.Recover != nil {
		return false
	}

	p.active[fn] = true
	defer delete(p.active, fn)

	// Only the root can restart at a loop header. Any remaining cycles
	// (including loops in callees) rule out this translation.
	pending := []*ssa.BasicBlock{fn.Blocks[0]}

	left := f.predecessors()
	visited := 0

	for len(pending) > 0 {
		b := pending[0]
		pending = pending[1:]
		visited++

		if !f.block(b) {
			return false
		}

		for _, next := range b.Succs {
			if next.Dominates(b) {
				continue
			}

			left[next.Index]--
			if left[next.Index] == 0 {
				pending = append(pending, next)
			}
		}
	}

	return !p.invalid && visited == len(fn.Blocks)
}

func (f *frame) predecessors() []int {
	fn := f.fn

	left := make([]int, len(fn.Blocks))
	for _, b := range fn.Blocks {
		left[b.Index] = len(b.Preds)
	}

	if f.root() {
		for _, cut := range f.program.cuts {
			left[cut.header.Index]--
		}
	}

	return left
}

func (f *frame) incoming(prev, b *ssa.BasicBlock) z.Lit {
	if prev.Succs[0] == b {
		return f.edges[prev.Index][0]
	}

	return f.edges[prev.Index][1]
}

func (f *frame) block(b *ssa.BasicBlock) bool {
	p := f.program

	p.budget -= len(b.Instrs) + len(b.Preds)
	if p.budget < 0 || len(b.Instrs) == 0 {
		return false
	}

	reach := f.reach(b)

	f.reached[b.Index] = reach
	for _, ins := range b.Instrs[:len(b.Instrs)-1] {
		if p.Len() > maxNodes || !f.step(ins) {
			return false
		}
	}

	if p.outer[b] {
		f.outerState(b, reach)
	}

	return f.transfer(b, reach)
}

func (f *frame) transfer(b *ssa.BasicBlock, reach z.Lit) bool {
	p := f.program

	switch last := b.Instrs[len(b.Instrs)-1].(type) {
	case *ssa.If:
		take := f.get(last.Cond).data[0]
		if flip := p.selectors[last]; f.original != nil && flip != 0 {
			take = p.Xor(take, flip)
		}

		f.edges[b.Index] = [2]z.Lit{p.And(reach, take), p.And(reach, take.Not())}
	case *ssa.Jump:
		f.edges[b.Index][0] = reach
	case *ssa.Return:
		f.exit(last, reach)
	case *ssa.Panic:
		return f.barrier(last)
	default:
		return false
	}

	return true
}

func (f *frame) reach(b *ssa.BasicBlock) z.Lit {
	p := f.program

	reach := p.start[b]
	if reach == 0 {
		if b.Index == 0 {
			return p.T
		}

		reach = p.F
	}

	for _, prev := range b.Preds {
		if b.Dominates(prev) {
			continue
		}

		reach = p.Or(reach, f.incoming(prev, b))
	}

	return reach
}

func (f *frame) step(ins ssa.Instruction) bool {
	if f.program.layouts != nil && f.local(ins) {
		return true
	}

	if f.copies != nil && f.copiedField(ins) {
		return true
	}

	if phi, ok := ins.(*ssa.Phi); ok {
		f.merge(phi)
		return true
	}

	if call, ok := ins.(*ssa.Call); ok && f.call(call) {
		return true
	}

	v, ok := ins.(ssa.Value)
	if ok {
		if x := f.operation(ins); len(x.data) != 0 {
			f.values[v] = x
			return true
		}
	}

	if !f.barrier(ins) {
		return false
	}

	if ok {
		f.values[v] = f.program.shared(v)
	}

	return true
}

func (f *frame) merge(phi *ssa.Phi) {
	p := f.program
	b := phi.Block()

	var v value
	if p.start[b] != 0 {
		v = p.shared(phi)
	}

	for i, edge := range phi.Edges {
		if b.Dominates(b.Preds[i]) {
			continue
		}

		x := f.get(edge)
		if v.data != nil {
			x = p.selectValue(f.incoming(b.Preds[i], b), x, v)
		}

		v = x
	}

	f.values[phi] = v
}

func (f *frame) exit(ret *ssa.Return, reach z.Lit) {
	if f.results == nil {
		f.results = make([]value, len(ret.Results))
	}

	for i, v := range ret.Results {
		x := f.get(v)
		if f.results[i].data != nil {
			x = f.program.selectValue(reach, x, f.results[i])
		}

		f.results[i] = x
	}

	f.returned = f.program.Or(f.returned, reach)
}

// In a DAG the same instructions in both traces necessarily have the
// same order. Charge a mismatch for omitting, adding, or changing an
// opaque instruction, including any possible panic or memory operation.
// Identical instructions may then share a fresh unconstrained result.
// A satisfying assignment through one is NOT a concrete counterexample.
func (f *frame) barrier(ins ssa.Instruction) bool {
	p := f.program
	if !f.root() {
		return false
	}

	b := ins.Block().Index
	here := f.reached[b]

	p.opaque = p.Or(p.opaque, here)

	if f.original == nil {
		return true
	}

	before := f.original.reached[b]
	p.effects = p.Or(p.effects, p.Xor(before, here))

	var buf [8]*ssa.Value

	args := ins.Operands(buf[:0])

	p.budget -= len(args)
	if p.budget < 0 {
		return false
	}

	for _, arg := range args {
		if *arg != nil {
			diff := p.distinct(f.get(*arg), f.original.get(*arg))
			p.effects = p.Or(p.effects, p.And(here, diff))
		}
	}

	return true
}
