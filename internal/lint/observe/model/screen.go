package model

import (
	"math"
	"math/bits"
	"math/rand/v2"

	"github.com/go-air/gini/z"
)

// Each bit is one complete assignment of the symbolic inputs. A single
// disagreement rules out a proof in its domain. Agreement proves nothing:
// every positive result still requires an unsatisfiable solver query.
// The fixed sequence keeps cost and diagnostics reproducible.
type screening []uint64

func (p *program) screen() screening {
	values := make(screening, p.Len())

	// Try small numbers first. The first 16 lanes use successively
	// more low bits. Reserve Gini's last usable lane for all ones.
	const allOnes = uint64(1) << 62

	source := rand.NewPCG(0, 0)
	for _, i := range p.InPos(nil) {
		values[i] = source.Uint64()<<1 | allOnes
	}

	for _, w := range p.inputs {
		for bit, lit := range w {
			values[lit.Var()] &^= (uint64(1) << min(bit+1, shortBits+1)) - 1
		}
	}

	for _, sel := range p.selectors {
		values[sel.Var()] = 0
	}

	return values
}

func (v screening) read(l z.Lit) uint64 {
	a := v[l.Var()]
	if !l.IsPos() {
		return ^a
	}

	return a
}

func (v screening) possible(reach, cond z.Lit) bool {
	return v.read(reach)&v.read(cond)&math.MaxInt64 != 0
}

func (v screening) disagreements(m *comparison, sel, reach z.Lit) uint64 {
	// Gini v1.0.4 sets only the lower 63 bits of its true constant.
	v[sel.Var()] = math.MaxInt64
	m.program.Eval64(v)

	return math.MaxInt64 & v.read(m.difference) & v.read(reach)
}

type differences struct {
	values screening
	lanes  uint64
}

func (d differences) any(domain z.Lit) bool {
	return d.lanes != 0 && d.values.read(domain)&d.lanes != 0
}

func (d differences) concrete(opaque z.Lit) func(z.Lit) bool {
	if d.lanes == 0 {
		return nil
	}

	usable := d.lanes &^ d.values.read(opaque)
	if usable == 0 {
		return nil
	}

	bit := uint64(1) << bits.TrailingZeros64(usable)

	return func(x z.Lit) bool { return d.values.read(x)&bit != 0 }
}
