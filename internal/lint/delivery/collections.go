package delivery

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

const (
	appendBuiltin = "append"
	lenBuiltin    = "len"
	deleteSlice   = "Delete"
	concatSlices  = "Concat"
)

// A slice expression can expose stale values between len and cap. The
// common single-element view inside a range loop is safe when the same
// index and header are used in both the bound and the expression.
func (g *Index) withinLength(x *ssa.Slice) bool {
	if x.High == nil || constantIndex(x.High) == 0 || measuredSlice(x.High) == x.X {
		return true
	}

	high, ok := x.High.(*ssa.BinOp)
	if !ok || high.Op != token.ADD || constantIndex(high.Y) != 1 {
		return false
	}

	bounded := false

	g.guards(x, func(v ssa.Value, positive bool) bool {
		test, ok := v.(*ssa.BinOp)
		bounded = positive && ok && test.Op == token.LSS && test.X == high.X &&
			measuredSlice(test.Y) == x.X

		return !bounded
	})

	return bounded
}

func (s *stream) builtin(q demand, call *ssa.Call, name string) {
	if name != appendBuiltin || q.path == nil || q.path.part != element {
		s.unknown(q, "unsupported collection operation")
		return
	}

	s.flow.through[call] = true
	// A newly allocated backing store need not alias either input.
	s.mutations(q)

	for _, arg := range call.Call.Args {
		s.follow(q.from(arg, call))
	}
}

func sliceOperation(fn *ssa.Function) string {
	if fn != nil {
		if o, ok := fn.Object().(*types.Func); ok && o.Pkg() != nil && o.Pkg().Path() == "slices" &&
			o.Signature().Recv() == nil {
			return o.Name()
		}
	}

	return ""
}

func (s *stream) collectionCall(q demand, call *ssa.Call, fn *ssa.Function) bool {
	switch sliceOperation(fn) {
	case deleteSlice, "Clone", concatSlices:
		if q.path == nil || q.path.part != element {
			s.unknown(q, "unsupported slice projection")
			return true
		}

		s.mutations(q)

		if sliceOperation(fn) == concatSlices {
			// The variadic parameter contains the input slices.
			q.path = s.flow.part(element, q.path)
		}

		s.follow(q.from(call.Call.Args[0], call))

		return true
	}

	return false
}

func (r *references) builtinUse(
	f *frame,
	v ssa.Value,
	path *projection,
	site ssa.CallInstruction,
) bool {
	c := site.Common()
	if b, ok := c.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case lenBuiltin, "cap":
			return true
		case "close":
			if !r.root.filter.received && path.part == receive {
				r.input(
					demand{
						in:    f,
						at:    site,
						path:  path.rest,
						value: ssa.NewConst(nil, v.Type().Underlying().(*types.Chan).Elem()),
					}, nil,
				)
			}

			return true
		case appendBuiltin:
			r.appended(f, v, path, site)
			return true
		}
	}

	return r.sliceUse(f, site, path)
}

func (r *references) sliceUse(f *frame, site ssa.CallInstruction, path *projection) bool {
	c := site.Common()
	switch op := sliceOperation(c.StaticCallee()); op {
	case "Clone", concatSlices:
		if op == concatSlices {
			if path.part != element || path.rest == nil || path.rest.part != element {
				return false
			}

			path = path.rest
		}

		if r.queue != nil {
			r.queue.observe(f, r.snapshot, site)
		}

		if aliases(path.rest) && site.Value() != nil {
			r.walk(f, site.Value(), path)
		}

		return true
	case deleteSlice:
		return r.shrink(f, site.Value())
	}

	return false
}

func (r *references) shrink(f *frame, call *ssa.Call) bool {
	if r.queue == nil || call == nil || len(*call.Referrers()) != 1 {
		return false
	}

	store, ok := (*call.Referrers())[0].(*ssa.Store)
	if !ok || !inPlace(store) {
		return false
	}

	r.queue.observe(f, r.snapshot, call)
	r.queue.shrinks = append(r.queue.shrinks, call)

	return true
}

// Append can overwrite a borrowed slice even when its result is discarded.
// Appending the elements of a slice copies each value, not its backing store.
func (r *references) appended(f *frame, v ssa.Value, path *projection, site ssa.CallInstruction) {
	c := site.Common()
	if path.part != element || len(c.Args) != 2 {
		r.escape(f, site, "unresolved append")
		return
	}

	if r.queue != nil {
		r.queue.observe(f, r.snapshot, site)
	}

	if c.Args[0] == v {
		if r.readonly {
			r.unsafe = true
			return
		}

		r.input(demand{in: f, at: site, value: c.Args[1], path: path}, nil)
	} else if !aliases(path.rest) {
		return
	}

	if site.Value() != nil {
		r.walk(f, site.Value(), path)
	}
}

func inPlace(x *ssa.Store) bool {
	call, ok := x.Val.(*ssa.Call)
	if !ok || sliceOperation(call.Call.StaticCallee()) != deleteSlice ||
		len(*call.Referrers()) != 1 {
		return false
	}

	block := call.Block()
	if block != x.Block() ||
		slices.Index(
			block.Instrs,
			ssa.Instruction(x),
		) != slices.Index(
			block.Instrs,
			ssa.Instruction(call),
		)+1 {
		return false
	}

	load, ok := call.Call.Args[0].(*ssa.UnOp)

	return ok && load.Op == token.MUL && load.X == x.Addr && len(*load.Referrers()) == 1
}

func (r *references) localUpdate(f *frame, x *ssa.Store) bool {
	addr, ok := x.Addr.(*ssa.FieldAddr)
	if !ok || unbox(addr.X) != f.choice.root {
		return false
	}

	base, ok := updatedSlice(x.Val).(*ssa.UnOp)
	if !ok {
		return false
	}

	other, ok := base.X.(*ssa.FieldAddr)

	return ok && unbox(other.X) == f.choice.root && other.Field == addr.Field
}

func updatedSlice(x ssa.Value) ssa.Value {
	switch v := x.(type) {
	case *ssa.Slice:
		if constantIndex(v.High) == 0 {
			return v.X
		}
	case *ssa.Call:
		if b, ok := v.Call.Value.(*ssa.Builtin); ok && b.Name() == appendBuiltin {
			return v.Call.Args[0]
		}
	}

	return nil
}
