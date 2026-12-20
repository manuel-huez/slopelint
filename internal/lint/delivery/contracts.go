package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// A testing.TB can be a custom implementation. Only concrete testing
// methods and calls through a verified receiver end the test path.
func (g *Index) exitsTest(c *ssa.CallCommon) bool {
	if c.IsInvoke() {
		return observe.EndsTest(c.Method) &&
			g.testReceiver(c.Value, c.Method, make(map[ssa.Value]bool))
	}

	if target := c.StaticCallee(); target != nil {
		fn, _ := target.Object().(*types.Func)
		return concreteExit(fn)
	}

	return false
}

func concreteExit(fn *types.Func) bool {
	if !observe.EndsTest(fn) {
		return false
	}

	r := fn.Signature().Recv()

	return r == nil || !types.IsInterface(r.Type())
}

func (g *Index) testReceiver(v ssa.Value, method *types.Func, seen map[ssa.Value]bool) bool {
	v = unbox(v)
	if box, ok := v.(*ssa.MakeInterface); ok {
		obj, _, _ := types.LookupFieldOrMethod(box.X.Type(), false, method.Pkg(), method.Name())
		fn, _ := obj.(*types.Func)

		return concreteExit(fn)
	}

	x, ok := v.(*ssa.Parameter)
	if !ok {
		return false
	}

	if valid, known := seen[x]; known {
		return valid
	}

	fn := x.Parent()

	callers := g.calls.callers(fn)
	if callers.reason != "" {
		return false
	}

	seen[x] = false

	i := slices.Index(fn.Params, x)
	for _, site := range callers.sites {
		arg, ok := argument(site.Common(), i)
		if !ok || !g.testReceiver(arg, method, seen) {
			return false
		}
	}

	seen[x] = true

	return true
}

func (g *Index) stopsTest(b *ssa.BasicBlock) bool {
	if stopped, ok := g.stops[b]; ok {
		return stopped
	}

	g.stops[b] = slices.ContainsFunc(b.Instrs, func(ins ssa.Instruction) bool {
		call, ok := ins.(*ssa.Call)
		return ok && g.exitsTest(&call.Call)
	})

	return g.stops[b]
}

// A test can print a slice of records without writing the messages.
// Check every container on the path into the shared storage. A custom
// formatter on a named slice, for instance, can overwrite an element.
func (r *references) diagnosticCopy(f *frame, box *ssa.MakeInterface, path *projection) bool {
	if !f.test || r.queue != nil || !observe.OnlyInTestDiagnostics(box) {
		return false
	}

	t := box.X.Type()

	for p := path; p != nil; p = p.rest {
		if customFormatter(t) {
			return false
		}

		switch v := t.Underlying().(type) {
		case *types.Struct:
			if p.part < 0 || p.part >= v.NumFields() {
				return false
			}

			t = v.Field(p.part).Type()
		case *types.Slice:
			if p.part != element {
				return false
			}

			t = v.Elem()
		default:
			return false
		}
	}

	return true
}

func customFormatter(t types.Type) bool {
	for _, name := range []string{"String", "GoString", "Format", "Error"} {
		if obj, _, _ := types.LookupFieldOrMethod(t, true, nil, name); obj != nil {
			return true
		}
	}

	return false
}

// SSA retains the fallthrough from t.Fatal. The use after the join can
// only see the other arm. A diagnostic such as t.Error does return.
func (g *Index) exitsBeforeJoin(branch *ssa.If, at ssa.Instruction, side int) bool {
	b := branch.Block()
	exit, join := b.Succs[side], b.Succs[1-side]

	return g.stopsTest(exit) && len(exit.Succs) == 1 && exit.Succs[0] == join &&
		join.Dominates(at.Block())
}

// These standard-library methods cannot recover a caller's panic.
func unlock(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}

	switch fn.String() {
	case "(*sync.Mutex).Unlock", "(*sync.RWMutex).Unlock", "(*sync.RWMutex).RUnlock":
		return true
	}

	return false
}

// The context contract relates Done to Err and Cause on the same context.
// This applies to context.Context, not an arbitrary pair of methods.
func cancelled(x *ssa.Call) bool {
	ctx := errorContext(x.Common())
	if ctx == nil || ctx.Referrers() == nil || !standardContext(ctx.Type()) {
		return false
	}

	for _, ref := range *ctx.Referrers() {
		call, ok := ref.(*ssa.Call)
		if !ok || !call.Call.IsInvoke() || call.Call.Value != ctx ||
			call.Call.Method.Name() != "Done" {
			continue
		}

		if receivedBefore(call, x) {
			return true
		}
	}

	return false
}

func errorContext(c *ssa.CallCommon) ssa.Value {
	if c.IsInvoke() && c.Method.Name() == "Err" {
		return c.Value
	}

	if fn := c.StaticCallee(); fn != nil && fn.String() == "context.Cause" && len(c.Args) == 1 {
		return c.Args[0]
	}

	return nil
}

func standardContext(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)

	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" &&
		named.Obj().Name() == "Context"
}

func receivedBefore(done *ssa.Call, at ssa.Instruction) bool {
	for _, use := range *done.Referrers() {
		switch r := use.(type) {
		case *ssa.UnOp:
			if r.Op == token.ARROW && before(r, at) {
				return true
			}
		case *ssa.Select:
			for i, state := range r.States {
				if state.Chan == done && selectedCase(r, i, at) {
					return true
				}
			}
		}
	}

	return false
}
