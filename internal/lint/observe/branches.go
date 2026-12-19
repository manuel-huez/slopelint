package observe

import (
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// Collect every possible normal exit once, regardless of the number of
// routes to it. An unknown condition keeps both edges. A deferred function
// can introduce another return through the synthetic recovery block.
type exits struct {
	returns   []*ssa.Return
	decisions map[ssa.Value][]decision
	bools     booleanUses
}

type decision struct {
	source     ssa.Value
	operation  string
	pos        token.Pos
	value      bool
	known      bool
	targetFree bool
}

func (c *Constants) normalExits(fn *ssa.Function) *exits {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}

	if cached, ok := c.exits[fn]; ok {
		return cached
	}

	// A recursive call must not depend on a partial set of returns.
	c.exits[fn] = nil
	out := &exits{}

	walkBlocks(fn, nil, func(last ssa.Instruction) outcome {
		switch x := last.(type) {
		case *ssa.Return:
			out.returns = append(out.returns, x)
		case *ssa.If:
			d := c.decide(x.Cond)
			if d.known {
				out.remember(d)
			}

			return branchOutcome(d.value, d.known)
		}

		return either
	})
	c.exits[fn] = out

	return out
}

// A block needs one visit when all facts depend on the incoming function
// arguments, not on the route through the function. Unknown keeps both arms.
func walkBlocks(
	fn *ssa.Function,
	stop *ssa.BasicBlock,
	decide func(ssa.Instruction) outcome,
) []bool {
	seen := make([]bool, len(fn.Blocks))

	pending := []*ssa.BasicBlock{fn.Blocks[0]}
	if fn.Recover != nil {
		pending = append(pending, fn.Recover)
	}

	for len(pending) > 0 {
		block := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		if seen[block.Index] {
			continue
		}

		seen[block.Index] = true
		if block == stop {
			break
		}

		next := block.Succs
		switch decide(block.Instrs[len(block.Instrs)-1]) {
		case 0:
			continue
		case takesTrue:
			next = next[:1]
		case takesFalse:
			next = next[1:]
		case either:
			// Follow every successor, including unconditional jumps.
		}

		pending = append(pending, next...)
	}

	return seen
}

func (out *exits) remember(d decision) {
	if d.source == nil {
		return
	}

	if out.decisions == nil {
		out.decisions = make(map[ssa.Value][]decision)
	}

	out.decisions[d.source] = append(out.decisions[d.source], d)
}

func (c *Constants) decide(v ssa.Value) decision {
	switch x := v.(type) {
	case *ssa.BinOp:
		return c.comparison(x)
	case *ssa.Call:
		if d := c.zeroPredicate(x); d.known {
			return d
		}
	case *ssa.Parameter, *ssa.Extract, *ssa.Phi:
	default:
		return decision{}
	}

	outcome := c.value(v)
	if outcome != "true" && outcome != "false" {
		return decision{}
	}

	d := decision{
		source:     v,
		operation:  "condition",
		value:      outcome == "true",
		known:      true,
		targetFree: true,
	}
	if call, ok := v.(*ssa.Call); ok {
		d.pos, d.operation = call.Pos(), "call"
	}

	return d
}

func (c *Constants) comparison(x *ssa.BinOp) decision {
	lhs, rhs, op := x.X, x.Y, x.Op

	k, ok := rhs.(*ssa.Const)
	if !ok {
		k, ok = lhs.(*ssa.Const)
		if !ok {
			return decision{}
		}

		lhs = rhs
	}

	known := decision{source: lhs, pos: x.Pos(), operation: "comparison", known: true}
	if op == token.EQL || op == token.NEQ {
		left, right := c.value(lhs), c.value(k)
		if left != "" && right != "" {
			known.targetFree = k.IsNil()
			known.value = (left == right) == (op == token.EQL)

			return known
		}
	}

	p, ok := lhs.(*ssa.Parameter)
	if !ok {
		return decision{}
	}

	param, _ := p.Object().(*types.Var)

	value, _ := c.inputs.Fixed(param)
	if value.Value == nil || k.Value == nil || value.Value.Kind() != k.Value.Kind() {
		return decision{}
	}

	a, b := value.Value, k.Value
	if lhs == x.Y {
		a, b = b, a
	}

	known.value = constant.Compare(a, op, b)

	return known
}

// A zero struct can reach a guard through an embedded field and a value
// method. Check the actual predicate body, never its name.
func (c *Constants) zeroPredicate(call *ssa.Call) decision {
	obj := staticFunc(call)
	if obj == nil || len(call.Call.Args) != 1 {
		return decision{}
	}

	param := c.zeroAggregate(call.Call.Args[0])
	if param == nil {
		return decision{}
	}

	fn := c.lookup.Stable(obj)
	if fn == nil || len(fn.Blocks) != 1 || len(fn.Params) != 1 {
		return decision{}
	}

	q := Probe{Limit: 1, Resolve: c.lookup.Stable}.newQuery()
	q.trial = &trial{}

	result := q.run(fn, []shape{{kind: zero}})
	if !result.numeric() || q.trial.invalid {
		return decision{}
	}

	return decision{
		source:    param,
		pos:       call.Pos(),
		operation: "call",
		value:     result.n != 0,
		known:     true,
	}
}

func (c *Constants) zeroAggregate(value ssa.Value) *ssa.Parameter {
	for {
		switch x := value.(type) {
		case *ssa.Field:
			value = x.X
		case *ssa.Parameter:
			param, _ := x.Object().(*types.Var)
			if input, _ := c.inputs.Fixed(param); input.aggregate() {
				return x
			}

			return nil
		default:
			return nil
		}
	}
}
