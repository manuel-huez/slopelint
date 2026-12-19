package observe

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// Every registered sibling can expose the same root. Check the whole tree
// before excluding a handler. In particular a callback may call Execute
// again, save the receiver, or invoke another handler directly.
type dispatch struct {
	root     *ssa.Function
	handlers []*ssa.Function
	index    TestCalls
	seen     map[ssa.Value]bool
	budget   int
	syntax   map[*ssa.Function]map[token.Pos][]ast.Expr
}

func (d *dispatch) callee(call *ssa.Call) *ssa.Function {
	obj := staticFunc(call)
	if obj == nil {
		return nil
	}

	fn, _ := d.index(obj)
	if fn == nil || len(fn.Blocks) == 0 || len(fn.Params) != len(call.Call.Args) {
		return nil
	}

	return fn
}

func literalFunction(value ssa.Value) *ssa.Function {
	if changed, ok := value.(*ssa.ChangeType); ok {
		value = changed.X
	}

	if closure, ok := value.(*ssa.MakeClosure); ok {
		value = closure.Fn
	}

	fn, _ := value.(*ssa.Function)

	return fn
}

func (d *dispatch) callback(value ssa.Value) bool {
	if _, ok := value.Type().Underlying().(*types.Signature); !ok {
		return true
	}

	if changed, ok := value.(*ssa.ChangeType); ok {
		value = changed.X
	}

	if argumentValidator(value) {
		return true
	}

	if call, ok := value.(*ssa.Call); ok {
		value = singleReturn(d.callee(call))
	}

	fn := literalFunction(value)
	if fn == nil || len(fn.Blocks) == 0 || len(fn.Params) == 0 ||
		!commandPointer(fn.Params[0].Type()) {
		return false
	}

	return d.readOnly(fn.Params[0])
}

func argumentValidator(v ssa.Value) bool {
	var obj types.Object

	switch x := v.(type) {
	case *ssa.Function:
		obj = x.Object()
	case *ssa.Call:
		fn := staticFunc(x)
		if fn == nil {
			return false
		}

		obj = fn
	}

	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != cobraPath {
		return false
	}

	switch obj.Name() {
	case "ExactArgs",
		"MaximumNArgs",
		"MinimumNArgs",
		"RangeArgs",
		"NoArgs",
		"ArbitraryArgs",
		"OnlyValidArgs":
		return true
	}

	return false
}

func (d *dispatch) readOnly(cmd ssa.Value) bool {
	if d.seen[cmd] {
		return true
	}

	if d.budget <= 0 {
		return false
	}

	d.budget--

	d.seen[cmd] = true
	for _, ref := range *cmd.Referrers() {
		call, ok := ref.(*ssa.Call)
		if !ok {
			return false
		}

		switch method(cmd, call, cobraPath) {
		case "OutOrStdout",
			"ErrOrStderr",
			"InOrStdin",
			"Context",
			"Flags",
			"PersistentFlags",
			"Name":
		case "Root":
			if !rootHook(call) {
				return false
			}
		default:
			if !d.forward(cmd, call) {
				return false
			}
		}
	}

	return true
}

func (d *dispatch) forward(cmd ssa.Value, call *ssa.Call) bool {
	fn := d.callee(call)
	if source, ok := call.Call.Value.(*ssa.Call); ok {
		fn = literalFunction(singleReturn(d.callee(source)))
	}

	if fn == nil || len(fn.Blocks) == 0 || len(fn.Params) != len(call.Call.Args) {
		// The parent hook is among the callbacks checked by inspect.
		return inheritedHook(cmd, call)
	}

	found := false

	for i, arg := range call.Call.Args {
		if arg == cmd {
			found = true

			if !d.readOnly(fn.Params[i]) {
				return false
			}
		}
	}

	return found
}

// Allow only reading and running an already checked root pre-run hook.
// Any other use of Root(), including passing it on, can change dispatch.
func rootHook(root *ssa.Call) bool {
	for _, ref := range *root.Referrers() {
		if b, ok := ref.(*ssa.BinOp); ok && (b.Op == token.EQL || b.Op == token.NEQ) {
			continue
		}

		field, ok := ref.(*ssa.FieldAddr)
		if !ok || fieldType(root.Type()).Field(field.Field).Name() != "PersistentPreRunE" {
			return false
		}

		load, ok := singleReference(field).(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			return false
		}

		if !onlyHookCalls(load, root.Call.Args[0]) {
			return false
		}
	}

	return true
}

func onlyHookCalls(load *ssa.UnOp, cmd ssa.Value) bool {
	for _, use := range *load.Referrers() {
		switch x := use.(type) {
		case *ssa.BinOp:
		case *ssa.Call:
			if x.Call.Value != load || len(x.Call.Args) == 0 || x.Call.Args[0] != cmd {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func inheritedHook(cmd ssa.Value, call *ssa.Call) bool {
	load, ok := call.Call.Value.(*ssa.UnOp)
	if !ok {
		return false
	}

	field, ok := load.X.(*ssa.FieldAddr)
	if !ok {
		return false
	}

	root, ok := field.X.(*ssa.Call)

	return ok && method(cmd, root, cobraPath) == "Root"
}
