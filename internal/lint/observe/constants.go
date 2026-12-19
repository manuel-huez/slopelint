package observe

import (
	"go/ast"
	"go/constant"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

const nilLiteral = "nil"

// Constants follows one result at a time through all normal returns.
// An empty string represents an unknown result, including a cycle.
type Constants struct {
	lookup  Lookup
	inputs  Arguments
	results map[resultSlot]string
	joins   map[*ssa.Phi]string
	exits   map[*ssa.Function]*exits
}

func NewConstants(lookup Lookup, inputs Arguments) *Constants {
	return &Constants{
		lookup:  lookup,
		inputs:  inputs,
		results: make(map[resultSlot]string),
		joins:   make(map[*ssa.Phi]string),
		exits:   make(map[*ssa.Function]*exits),
	}
}

// Lookup maps an imported function to its original declaration.
type Lookup func(*types.Func) Body

// Body describes the indexed declaration, including values folded by
// the Go compiler that may differ on another build target.
type Body struct {
	Function        *ssa.Function
	Info            *types.Info
	TargetDependent bool
}

// For an uncertain build target, allow only an unnamed slot explicitly
// returned as nil on every source path. Check even paths removed by SSA.
// The ordinary return analysis must independently agree.
func (body Body) permits(index int) bool {
	fn := body.Function
	if fn == nil || fn.Signature.Results().Len() <= index {
		return false
	}

	if !body.TargetDependent {
		return true
	}

	if fn.Syntax() == nil || fn.Signature.Results().At(index).Name() != "" {
		return false
	}

	seen, valid := false, true

	ast.Inspect(fn.Syntax(), func(node ast.Node) bool {
		if !valid {
			return false
		}

		switch x := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			seen = true

			if len(x.Results) != fn.Signature.Results().Len() {
				valid = false
				return false
			}

			id, ok := ast.Unparen(x.Results[index]).(*ast.Ident)
			valid = ok && body.Info.Uses[id] == types.Universe.Lookup("nil")
		}

		return true
	})

	return seen && valid
}

func (lookup Lookup) Stable(obj *types.Func) *ssa.Function {
	body := lookup(obj)
	if body.TargetDependent {
		return nil
	}

	return body.Function
}

type resultSlot struct {
	fn    *ssa.Function
	index int
}

// Fixed describes a common result of a function that does other work.
// A declaration that just names a constant is useful as is.
func (c *Constants) Fixed(body Body, index int) string {
	fn := body.Function
	if fn == nil || len(fn.Blocks) == 0 ||
		(len(fn.Blocks) == 1 && len(fn.Blocks[0].Instrs) == 1 && fn.Signature.Results().Len() == 1) {
		return ""
	}

	// Compare complete strings, including in callers, without copying
	// large literals into every diagnostic.
	value := c.result(body, index)
	if len(value) > 0 && value[0] == '"' && value != `""` {
		return "the same string"
	}

	return value
}

func (c *Constants) result(body Body, index int) string {
	slot := resultSlot{body.Function, index}
	if value, ok := c.results[slot]; ok {
		return value
	}

	c.results[slot] = ""

	if !body.permits(index) {
		return ""
	}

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

	return c.result(c.lookup(obj), slot)
}
