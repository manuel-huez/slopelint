// Package observe compares what Go callers and tests can observe from a result.
package observe

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Multiple-result calls produce a tuple. A missing extract does not prove
// a discard: the compiler can fold a use or omit an unevaluated operand.
func resultValue(call *ssa.Call, slot int) ssa.Value {
	if call == nil {
		return nil
	}

	if _, tuple := call.Type().(*types.Tuple); !tuple {
		return call
	}

	var value ssa.Value

	for _, ref := range *call.Referrers() {
		item, ok := ref.(*ssa.Extract)
		if !ok {
			return nil
		}

		if item.Index == slot {
			if value != nil {
				return nil
			}

			value = item
		}
	}

	return value
}

// Uses shares intermediate calculations across all call sites in one
// declaration. Keep diagnostic uses separate because production logs can
// themselves be outputs.
type Uses map[ssa.Value]consumers

type consumers struct {
	results             []int
	diagnostic, unknown bool
}

// ReturnedThrough reports all return positions fed by the value and whether
// they account for every use. An empty set with true proves a local discard.
func (uses Uses) ReturnedThrough(call *ssa.Call, slot int) ([]int, bool) {
	value := resultValue(call, slot)
	if value == nil {
		return nil, false
	}

	use := uses.sinks(value)

	return use.results, !use.unknown && !use.diagnostic
}

func (uses Uses) sinks(v ssa.Value) consumers {
	if cached, ok := uses[v]; ok {
		return cached
	}

	// A loop-carried phi can depend on itself. A cycle is not a discard.
	uses[v] = consumers{unknown: true}

	var use consumers

	for _, ref := range *v.Referrers() {
		switch x := ref.(type) {
		case *ssa.Return:
			for index, result := range x.Results {
				if result == v {
					use.results = append(use.results, index)
				}
			}
		case *ssa.MakeInterface:
			if !diagnosticArgument(x) {
				return consumers{unknown: true}
			}

			use.diagnostic = true
		default:
			next := totalOperation(ref)
			if next == nil {
				return consumers{unknown: true}
			}

			out := uses.sinks(next)
			if out.unknown {
				return out
			}

			use.merge(out)
		}
	}

	uses[v] = use

	return use
}

func (use *consumers) merge(other consumers) {
	use.diagnostic = use.diagnostic || other.diagnostic
	for _, index := range other.results {
		if !slices.Contains(use.results, index) {
			use.results = append(use.results, index)
		}
	}
}

func totalOperation(ref ssa.Instruction) ssa.Value {
	switch op := ref.(type) {
	case *ssa.Field, *ssa.Phi, *ssa.ChangeType:
		return ref.(ssa.Value)
	case *ssa.UnOp:
		if op.Op == token.NOT || op.Op == token.SUB || op.Op == token.XOR {
			return op
		}
	case *ssa.BinOp:
		if _, ok := op.X.Type().Underlying().(*types.Basic); !ok {
			return nil
		}

		if !canPanic(op.Op) {
			return op
		}
	case *ssa.Call:
		if _, query := stringFunction(staticFunc(op)); query || lengthOperand(op) != nil {
			return op
		}
	}

	return nil
}

func canPanic(op token.Token) bool {
	return op == token.QUO || op == token.REM || op == token.SHL || op == token.SHR
}

func lengthOperand(call *ssa.Call) ssa.Value {
	fn, ok := call.Call.Value.(*ssa.Builtin)
	if !ok || fn.Name() != "len" {
		return nil
	}

	v := call.Call.Args[0]
	switch v.Type().Underlying().(type) {
	case *types.Slice, *types.Basic:
		return v
	}

	return nil
}
