package model

import (
	"encoding/binary"
	"go/types"
	"hash/fnv"
	"math"

	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Decisions indexes closed functions by their outputs on identical inputs.
// Eligible lists local, target-independent bodies available for direct calls.
// A nil map leaves all non-builtin calls opaque.
type Decisions struct {
	Eligible map[*ssa.Function]bool
	// Reuse checks for a prior proof covering both bodies and their callees.
	// On a miss it can return a callback to record a successful proof.
	Reuse  func(a, b *ssa.Function) (bool, func())
	groups map[decisionKey][]*ssa.Function
}

type decisionKey struct {
	signature string
	output    uint64
}

const (
	decisionLimit = 32
	maxPeers      = 8
)

// Match returns an earlier implementation proven to compute all the same
// results. Any opaque instruction in either body rejects the pair.
func (index *Decisions) Match(fn *ssa.Function, signature string) *ssa.Function {
	if len(fn.Params) == 0 || !closed(fn) {
		return nil
	}

	p := index.program(largeBits)

	f := p.evaluate(fn, fn.Params)
	if f == nil {
		return nil
	}

	key := decisionKey{signature, f.fingerprint()}

	group := index.groups[key]
	for _, other := range group {
		if identicalInputs(fn, other) && index.sameDecision(fn, other) {
			return other
		}
	}

	if index.groups == nil {
		index.groups = make(map[decisionKey][]*ssa.Function)
	}

	if len(group) < maxPeers {
		index.groups[key] = append(group, fn)
	}

	return nil
}

// Signature identity in go/types ignores the receiver.
func identicalInputs(a, b *ssa.Function) bool {
	if !types.Identical(a.Signature, b.Signature) || len(a.Params) != len(b.Params) {
		return false
	}

	return a.Signature.Recv() == nil || types.Identical(a.Params[0].Type(), b.Params[0].Type())
}

func closed(fn *ssa.Function) bool {
	return len(fn.FreeVars) == 0 && fn.TypeParams().Len() == 0 &&
		fn.Signature.RecvTypeParams().Len() == 0 && len(fn.Blocks) <= decisionLimit &&
		len(fn.Params) <= decisionLimit
}

func (index *Decisions) resolve(call *ssa.Call) *ssa.Function {
	fn, ok := call.Call.Value.(*ssa.Function)
	if !ok || !index.Eligible[fn] || !closed(fn) {
		return nil
	}

	return fn
}

func (index *Decisions) program(width int) *program {
	p := Query{Resolve: index.resolve}.program(width, decisionLimit)
	p.layouts = make(map[*types.Struct]layout)
	p.constants = make(map[string]value)

	return p
}

func (p *program) evaluate(fn *ssa.Function, inputs []*ssa.Parameter) *frame {
	if !p.supports(fn.Signature.Results()) {
		return nil
	}

	f := p.newFrame(fn)
	for i, arg := range fn.Params {
		if !p.supports(arg.Type()) || p.Len() > maxNodes {
			return nil
		}

		f.values[arg] = p.shared(inputs[i])
	}

	if !f.compile() || len(f.results) != fn.Signature.Results().Len() ||
		f.returned == p.F || p.Len() > maxNodes {
		return nil
	}

	return f
}

// A collision only nominates a pair. The solver still checks every bit of
// every result, including inputs missed by the fixed screening assignments.
func (f *frame) fingerprint() uint64 {
	values := f.program.screen()
	f.program.Eval64(values)

	digest := fnv.New64a()

	var data [8]byte

	for _, result := range f.results {
		bits := result.data
		if result.text != nil {
			// A literal's origin tag depends on encounter order.
			bits = result.size
		}

		for _, bit := range bits {
			binary.LittleEndian.PutUint64(data[:], values.read(bit)&math.MaxInt64)
			_, _ = digest.Write(data[:])
		}
	}

	return digest.Sum64()
}

func (index *Decisions) sameDecision(a, b *ssa.Function) bool {
	var remember func()

	if index.Reuse != nil {
		proven, save := index.Reuse(a, b)
		if proven {
			return true
		}

		remember = save
	}

	for _, width := range []int{largeBits, smallBits} {
		p := index.program(width)

		x, y := p.evaluate(a, a.Params), p.evaluate(b, a.Params)
		if x == nil || y == nil {
			return false
		}

		m := p.compareFrames(x, y)
		if m == nil || !m.equalOutputs() {
			return false
		}

		if !p.native {
			break
		}
	}

	if remember != nil {
		remember()
	}

	return true
}

// A guarded result and a direct expression can reduce to the same bits
// once the guards are fixed. Split on the more branched implementation,
// with at most eight cases. Any unresolved case requires the full solver.
func (m *comparison) equalOutputs() bool {
	if m.difference == m.program.F {
		return true
	}

	f := m.original
	if len(f.fn.Blocks) < len(m.changed.fn.Blocks) {
		f = m.changed
	}

	const maxGuards = 3

	var guards []z.Lit

	for _, b := range f.fn.Blocks {
		if branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If); ok {
			guards = append(guards, f.get(branch.Cond).data[0])
			if len(guards) == maxGuards {
				break
			}
		}
	}

	return len(guards) > 0 && m.conflictInAllCases([]z.Lit{m.difference}, guards) ||
		m.solve(nil, m.difference) == -1
}

func (m *comparison) conflictInAllCases(given, guards []z.Lit) bool {
	if len(guards) == 0 {
		return m.conflict(given)
	}

	return m.conflictInAllCases(append(given, guards[0]), guards[1:]) &&
		m.conflictInAllCases(append(given, guards[0].Not()), guards[1:])
}
