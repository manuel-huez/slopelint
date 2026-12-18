package observe

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/go/ssa"
)

// Collect every possible normal exit once, regardless of the number of
// routes to it. An unknown condition keeps both edges. A deferred function
// can introduce another return through the synthetic recovery block.
type exits struct {
	returns   []*ssa.Return
	decisions map[*types.Var]decision
}

type decision struct {
	param     *types.Var
	operation string
	pos       token.Pos
	value     bool
	known     bool
}

// Consequence names the first condition fixed by the argument, if any.
// The fact applies only if that part of the function is reached.
func (c *Constants) Consequence(fn *ssa.Function, param *types.Var, fset *token.FileSet) string {
	paths := c.normalExits(fn)
	if paths == nil {
		return ""
	}

	d, ok := paths.decisions[param]
	if !ok {
		return ""
	}

	loc := fset.PositionFor(d.pos, false)

	return fmt.Sprintf(
		". The %s at %s:%d:%d evaluates to %t when reached",
		d.operation, filepath.Base(loc.Filename), loc.Line, loc.Column, d.value,
	)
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

		next := block.Succs
		switch last := block.Instrs[len(block.Instrs)-1].(type) {
		case *ssa.Return:
			out.returns = append(out.returns, last)
		case *ssa.If:
			if d := c.decide(last.Cond); d.known {
				out.remember(d)

				if d.value {
					next = next[:1]
				} else {
					next = next[1:]
				}
			}
		}

		pending = append(pending, next...)
	}

	c.exits[fn] = out

	return out
}

func (out *exits) remember(d decision) {
	if d.param == nil || !d.pos.IsValid() {
		return
	}

	if out.decisions == nil {
		out.decisions = make(map[*types.Var]decision)
	}

	if first, ok := out.decisions[d.param]; !ok || d.pos < first.pos {
		if d.operation == "" {
			d.operation = "comparison"
		}

		out.decisions[d.param] = d
	}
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

	switch c.value(v) {
	case "true":
		return decision{value: true, known: true}
	case "false":
		return decision{known: true}
	}

	return decision{}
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

	p, _ := lhs.(*ssa.Parameter)

	var param *types.Var
	if p != nil {
		param, _ = p.Object().(*types.Var)
	}

	if k.IsNil() && c.value(lhs) == nilLiteral {
		return decision{param: param, pos: x.Pos(), value: op == token.EQL, known: true}
	}

	value, known := c.inputs.Fixed(param)
	if !known || value.value == nil || k.Value == nil || value.value.Kind() != k.Value.Kind() {
		return decision{}
	}

	a, b := value.value, k.Value
	if lhs == x.Y {
		a, b = b, a
	}

	return decision{param: param, pos: x.Pos(), value: constant.Compare(a, op, b), known: true}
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

	fn := c.resolve(obj)
	if fn == nil || len(fn.Blocks) != 1 || len(fn.Params) != 1 {
		return decision{}
	}

	q := Probe{Limit: 1, Resolve: c.resolve}.newQuery()
	q.trial = &trial{}

	result := q.run(fn, []shape{{kind: zero}})
	if !result.numeric() || q.trial.invalid {
		return decision{}
	}

	return decision{
		param:     param,
		pos:       call.Pos(),
		operation: "call",
		value:     result.n != 0,
		known:     true,
	}
}

func (c *Constants) zeroAggregate(value ssa.Value) *types.Var {
	for {
		switch x := value.(type) {
		case *ssa.Field:
			value = x.X
		case *ssa.Parameter:
			param, _ := x.Object().(*types.Var)
			if input, _ := c.inputs.Fixed(param); input.aggregate() {
				return param
			}

			return nil
		default:
			return nil
		}
	}
}
