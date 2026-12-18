package observe

import (
	"go/constant"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

const nilLiteral = "nil"

// Constants follows one result at a time through all normal returns.
// An empty string represents an unknown result, including a cycle.
type Constants struct {
	resolve func(*types.Func) *ssa.Function
	inputs  Arguments
	results map[resultSlot]string
	joins   map[*ssa.Phi]string
	exits   map[*ssa.Function]*exits
}

func NewConstants(resolve func(*types.Func) *ssa.Function, inputs Arguments) *Constants {
	return &Constants{
		resolve: resolve,
		inputs:  inputs,
		results: make(map[resultSlot]string),
		joins:   make(map[*ssa.Phi]string),
		exits:   make(map[*ssa.Function]*exits),
	}
}

type resultSlot struct {
	fn    *ssa.Function
	index int
}

// Fixed describes a common result of a function that does other work.
// A declaration that just names a constant is useful as is.
func (c *Constants) Fixed(fn *ssa.Function, index int) string {
	if fn == nil || len(fn.Blocks) == 0 ||
		(len(fn.Blocks) == 1 && len(fn.Blocks[0].Instrs) == 1 && fn.Signature.Results().Len() == 1) {
		return ""
	}

	// Compare complete strings, including in callers, without copying
	// large literals into every diagnostic.
	value := c.result(resultSlot{fn, index})
	if len(value) > 0 && value[0] == '"' && value != `""` {
		return "the same string"
	}

	return value
}

func (c *Constants) result(slot resultSlot) string {
	if value, ok := c.results[slot]; ok {
		return value
	}

	c.results[slot] = ""

	paths := c.normalExits(slot.fn)
	if paths == nil {
		return ""
	}

	var value string
	for _, ret := range paths.returns {
		next := c.value(ret.Results[slot.index])
		if next == "" || (value != "" && value != next) {
			return ""
		}

		value = next
	}

	c.results[slot] = value

	return value
}

func (c *Constants) value(v ssa.Value) string {
	switch x := v.(type) {
	case *ssa.Const:
		if x.IsNil() {
			return nilLiteral
		}

		return scalarLiteral(x.Value)
	case *ssa.ChangeType:
		return c.value(x.X)
	case *ssa.Phi:
		return c.join(x)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			return c.forwarded(call, x.Index)
		}
	case *ssa.Call:
		return c.forwarded(x, 0)
	case *ssa.Parameter:
		param, _ := x.Object().(*types.Var)

		value, _ := c.inputs.Fixed(param)
		if !value.aggregate() {
			return value.literal
		}
	}

	// In particular, MakeInterface can turn a typed nil into a non-nil error.
	return ""
}

func scalarLiteral(value constant.Value) string {
	if value != nil &&
		(value.Kind() == constant.Bool || value.Kind() == constant.Int || value.Kind() == constant.String) {
		return value.ExactString()
	}

	return ""
}

func (c *Constants) join(phi *ssa.Phi) string {
	if v, ok := c.joins[phi]; ok {
		return v
	}

	c.joins[phi] = ""

	var value string
	for _, edge := range phi.Edges {
		next := c.value(edge)
		if next == "" || (value != "" && value != next) {
			return ""
		}

		value = next
	}

	c.joins[phi] = value

	return value
}

func (c *Constants) forwarded(call *ssa.Call, slot int) string {
	obj := staticFunc(call)
	if obj == nil {
		return ""
	}

	fn := c.resolve(obj)
	if fn == nil || fn.Signature.Results().Len() <= slot {
		return ""
	}

	return c.result(resultSlot{fn, slot})
}
