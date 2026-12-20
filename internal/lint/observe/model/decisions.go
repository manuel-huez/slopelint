package model

import (
	"go/types"
	"math"

	"golang.org/x/tools/go/ssa"
)

// Decisions indexes pure scalar functions by their outputs on identical
// inputs. Collisions only nominate a pair: a solver must then prove equal
// results for every bit pattern. False matches cannot create a finding.
type Decisions map[decisionKey][]*ssa.Function

type decisionKey struct {
	signature string
	output    [largeBits]uint64
}

const (
	decisionLimit = 32
	maxPeers      = 8
)

// Match returns an earlier implementation computing the same value.
// Restrict the search to closed functions with a single scalar result.
// In particular an opaque instruction in either body rejects the pair.
func (index Decisions) Match(fn *ssa.Function, signature string) *ssa.Function {
	if !scalarSignature(fn) {
		return nil
	}

	p := Query{}.program(largeBits, decisionLimit)

	f := p.scalar(fn, fn.Params)
	if f == nil {
		return nil
	}

	values := p.screen()
	p.Eval64(values)

	key := decisionKey{signature: signature}
	for i, bit := range f.results[0].data {
		key.output[i] = values.read(bit) & math.MaxInt64
	}

	group := index[key]
	for _, other := range group {
		if types.Identical(fn.Signature, other.Signature) && sameDecision(fn, other) {
			return other
		}
	}

	if len(group) < maxPeers {
		index[key] = append(group, fn)
	}

	return nil
}

func scalarSignature(fn *ssa.Function) bool {
	if len(fn.Params) == 0 || fn.Signature.Results().Len() != 1 || fn.Signature.Recv() != nil ||
		len(fn.Blocks) > decisionLimit || len(fn.FreeVars) != 0 || fn.TypeParams().Len() != 0 {
		return false
	}

	shape := circuit{intBits: largeBits}
	for _, arg := range fn.Params {
		if shape.width(arg.Type()) == 0 {
			return false
		}
	}

	return shape.width(fn.Signature.Results().At(0).Type()) > 0
}

func (p *program) scalar(fn *ssa.Function, inputs []*ssa.Parameter) *frame {
	f := p.newFrame(fn)
	for i, arg := range fn.Params {
		f.values[arg] = p.shared(inputs[i])
	}

	if !f.compile() || len(f.results) != 1 || f.returned == p.F || p.Len() > maxNodes {
		return nil
	}

	return f
}

func sameDecision(a, b *ssa.Function) bool {
	for _, width := range []int{largeBits, smallBits} {
		p := Query{}.program(width, decisionLimit)

		x, y := p.scalar(a, a.Params), p.scalar(b, a.Params)
		if x == nil || y == nil {
			return false
		}

		m := p.compareFrames(x, y)
		if m == nil || m.solve(nil, m.difference) != -1 {
			return false
		}

		if !p.native {
			break
		}
	}

	return true
}
