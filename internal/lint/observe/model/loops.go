package model

import (
	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Cut natural back edges to obtain a DAG. One execution starts either
// at function entry or at one loop header with arbitrary equal state.
// Proving that every such step ends identically proves the property by
// induction, including for non-terminating loops. No iteration bound.
type backEdge struct {
	tail, header *ssa.BasicBlock
	pred         int
}

type loops struct {
	start map[*ssa.BasicBlock]z.Lit
	cuts  []backEdge
	outer map[*ssa.BasicBlock]bool
}

func (p *program) cutLoops() {
	entry := p.T
	for _, b := range p.query.Function.Blocks {
		for i, prev := range b.Preds {
			if !b.Dominates(prev) {
				continue
			}

			if p.start == nil {
				p.start = make(map[*ssa.BasicBlock]z.Lit)
				p.outer = make(map[*ssa.BasicBlock]bool)
			}

			p.cuts = append(p.cuts, backEdge{prev, b, i})
			if p.start[b] != 0 {
				continue
			}

			restart := p.Lit()
			p.start[b] = p.And(entry, restart)

			entry = p.And(entry, restart.Not())
			for v := b.Idom(); v != nil && !p.outer[v]; v = v.Idom() {
				p.outer[v] = true
			}
		}
	}

	if p.start != nil {
		p.start[p.query.Function.Blocks[0]] = entry
		// An arbitrary loop state need not be reachable from the arguments.
		p.opaque = entry.Not()
	}
}

// A restart can skip the blocks that define outer variables. Their
// values then come from the shared state at entry to this step.
func (f *frame) outerState(b *ssa.BasicBlock, reach z.Lit) {
	for _, ins := range b.Instrs {
		if v, ok := ins.(ssa.Value); ok {
			if x, found := f.values[v]; found {
				f.values[v] = f.program.selectValue(reach, x, f.program.shared(v))
			}
		}
	}
}

// All values available across a back edge are either incoming Phi
// arguments or definitions that strictly dominate the loop header.
// Parameters and free variables are shared from the start.
func (m *comparison) loopDifference() z.Lit {
	p := m.program

	diff := p.F
	for _, edge := range p.cuts {
		before := m.original.incoming(edge.tail, edge.header)
		after := m.changed.incoming(edge.tail, edge.header)
		p.opaque = p.Or(p.opaque, p.Or(before, after))
		diff = p.Or(diff, p.Xor(before, after))
		sameEdge := p.And(before, after)

		for _, ins := range edge.header.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}

			diff = p.Or(diff, m.carried(sameEdge, phi.Edges[edge.pred]))
		}

		for b := edge.header.Idom(); b != nil; b = b.Idom() {
			for _, ins := range b.Instrs {
				if v, ok := ins.(ssa.Value); ok && m.original.values[v].data != nil {
					diff = p.Or(diff, m.carried(sameEdge, v))
				}
			}

			if p.Len() > maxNodes {
				return p.T
			}
		}
	}

	return diff
}

func (m *comparison) carried(reach z.Lit, v ssa.Value) z.Lit {
	return m.program.And(reach, m.program.distinct(m.original.get(v), m.changed.get(v)))
}
