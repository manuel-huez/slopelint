package observe

import (
	"go/types"

	"golang.org/x/tools/go/ssa"
)

func (f *frame) call(call *ssa.Call) shape {
	if builtin, ok := call.Call.Value.(*ssa.Builtin); ok {
		return f.builtin(call, builtin.Name())
	}

	fn, args := f.callee(call)

	q := f.query
	if q.edit != unchanged && fn == q.target {
		value := q.editedScore(call, args)
		f.escape(call.Call.Args)

		return value
	}

	var value shape

	// The target may short-circuit on an entirely empty argument. Evaluate
	// the same call for the baseline before attributing a failure to an edit.
	if fn != nil && (fn == q.target || projects(fn, args)) {
		pick := q.selector(fn, args)

		value = q.run(fn, args)
		if pick != nil && q.touched && q.selection == nil {
			q.selection = pick
		}
	}

	if value.kind == unknown {
		f.forgetCall(call)
	}

	return value
}

// Zero needs no facts about the original value. The cap needs its bounds.
// In a paired replay the second run uses the first run's scores.
func (q *query) editedScore(call *ssa.Call, args []shape) shape {
	q.touched = true
	if q.trial != nil {
		return q.score(call, args)
	}

	if q.edit == capAtOne {
		return q.run(q.target, args).capAtOne()
	}

	return integer(0)
}

func (f *frame) callee(call *ssa.Call) (*ssa.Function, []shape) {
	fn := call.Call.StaticCallee()

	method := f.get(call.Call.Value).method
	if method != nil {
		fn = method
	}

	if fn == nil {
		return nil, nil
	}

	if len(fn.Blocks) == 0 || method != nil {
		obj, ok := fn.Object().(*types.Func)
		if !ok {
			return nil, nil
		}

		fn = f.query.resolve(obj)
	}

	if fn == nil || len(fn.FreeVars) != 0 || f.query.active[fn] {
		return nil, nil
	}

	var args []shape
	if method != nil {
		args = append(args, shape{})
	}

	for _, v := range call.Call.Args {
		args = append(args, f.get(v))
	}

	return fn, args
}

// A helper with no tracked input or no useful output cannot refine a
// collection bound. Its returned data and any shared elements are unknown.
func projects(fn *ssa.Function, args []shape) bool {
	results := fn.Signature.Results()
	if results.Len() == 0 {
		return false
	}

	out := results.At(0).Type().Underlying()
	if out == types.Typ[types.Bool] {
		return len(fn.Blocks) == 1 && len(args) == 1 && args[0].numeric()
	}

	switch out.(type) {
	case *types.Struct, *types.Slice:
	default:
		if out != types.Typ[types.Int] {
			return false
		}
	}

	for _, arg := range args {
		if len(arg.fields) > 0 || arg.kind == list {
			return true
		}
	}

	return false
}

func (f *frame) bind(c *ssa.MakeClosure) {
	fn := c.Fn.(*ssa.Function)
	if len(c.Bindings) == 1 && fn.Object() != nil && fn.Synthetic != "" {
		f.values[c] = shape{kind: boundMethod, method: fn}
	}

	for i, b := range c.Bindings {
		a, local := b.(*ssa.Alloc)
		if !local {
			f.invalidate(f.get(b))
			continue
		}

		f.invalidate(f.load(a))

		f.query.views[a] = true
		if !readOnlyFields(fn.FreeVars[i], nil) {
			f.query.cells[a] = false
			delete(f.values, a)
		}
	}
}

func (f *frame) forgetCall(call *ssa.Call) {
	if t := f.query.trial; t != nil && !t.stopped() {
		t.invalid = true
	}

	f.escape(call.Call.Args)
}

// A recovered panic adds a normal return that is not on the ordinary
// control-flow graph. Only a direct recover in the deferred body can do it.
func mayRecover(d *ssa.Defer) bool {
	fn := d.Call.StaticCallee()
	if fn == nil || len(fn.Blocks) == 0 {
		return true
	}

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}

			if name, ok := call.Call.Value.(*ssa.Builtin); ok && name.Name() == "recover" {
				return true
			}
		}
	}

	return false
}
