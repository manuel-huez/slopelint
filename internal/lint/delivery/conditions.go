package delivery

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// A paired result or sibling field can distinguish an error return from
// an ordinary message. Losing a condition only enlarges the set of inputs.
type condition struct {
	status        ssa.Value
	ok            *ssa.Parameter
	field         *projection
	subject       *projection
	fieldPositive bool
	pair          int // one-based tuple component
	positive      bool
	received      bool
}

// A required truth value always refers to one evaluated SSA value.
type requirement struct {
	value    ssa.Value
	positive bool
}

func tested(v ssa.Value, at ssa.Instruction) bool {
	for _, use := range *v.Referrers() {
		if branch, ok := use.(*ssa.If); ok && branch.Cond == v && arm(branch, at, 0) {
			return true
		}
	}

	return false
}

func arm(branch *ssa.If, at ssa.Instruction, side int) bool {
	next := branch.Block().Succs[side]
	return branch.Parent() == at.Parent() && len(next.Preds) == 1 && next.Dominates(at.Block())
}

func tupleChecked(tuple ssa.Value, at ssa.Instruction) bool {
	for _, use := range *tuple.Referrers() {
		if x, ok := use.(*ssa.Extract); ok && x.Index == 1 && tested(x, at) {
			return true
		}
	}

	return false
}

// Only the selected edge may reach the use. Check comparisons on the
// actual SSA value, including reloads of an unchanged local.
func (g *Index) guards(at ssa.Instruction, yield func(ssa.Value, bool) bool) {
	for b := at.Block().Idom(); b != nil; b = b.Idom() {
		end, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		yes := arm(end, at, 0) || g.exitsBeforeJoin(end, at, 1)
		if !yes && !arm(end, at, 1) && !g.exitsBeforeJoin(end, at, 0) {
			continue
		}

		if r := requiredValue(end.Cond, yes); !yield(r.value, r.positive) {
			return
		}
	}
}

func requiredValue(v ssa.Value, positive bool) requirement {
	cmp, ok := v.(*ssa.BinOp)
	if ok && (cmp.Op == token.EQL || cmp.Op == token.NEQ) {
		if other, ok := cmp.Y.(*ssa.Const); ok && other.IsNil() {
			return requirement{cmp.X, positive == (cmp.Op == token.NEQ)}
		}
		// A nonempty collection cannot be nil. Its converse is false.
		if constantIndex(cmp.Y) == 0 && positive == (cmp.Op == token.NEQ) {
			if base := measuredSlice(cmp.X); base != nil {
				return requirement{base, true}
			}
		}
	}

	return requirement{v, positive}
}

func measuredSlice(v ssa.Value) ssa.Value {
	call, ok := v.(*ssa.Call)
	if !ok {
		return nil
	}

	b, ok := call.Call.Value.(*ssa.Builtin)
	if !ok || b.Name() != lenBuiltin {
		return nil
	}

	arg := call.Call.Args[0]
	if _, ok := arg.Type().Underlying().(*types.Slice); !ok {
		return nil
	}

	return arg
}

func simple(v ssa.Value) ssa.Value {
	for {
		x, ok := v.(*ssa.UnOp)
		if !ok {
			break
		}

		val := stored(x)
		if val == nil {
			break
		}

		v = val
	}

	return v
}

func (s *propagation) refine(q demand, at ssa.Instruction) condition {
	out := q.filter

	base := simple(q.value)
	if _, param := base.(*ssa.Parameter); param {
		s.index.guards(at, func(v ssa.Value, yes bool) bool {
			if p, ok := v.(*ssa.Parameter); ok && yes &&
				types.Identical(p.Type(), types.Typ[types.Bool]) {
				out.ok = p
				return false
			}

			return true
		})
	}

	part, ok := base.(*ssa.Extract)
	if !ok {
		return out
	}

	if out.status != nil && out.partner(part, requirement{out.status, out.positive}) {
		return out
	}

	s.index.guards(at, func(v ssa.Value, yes bool) bool {
		if call, ok := v.(*ssa.Call); ok && !yes {
			// A successful Join requires every individual error to be nil.
			for _, store := range joinedInputs(call) {
				if out.partner(part, requirement{store.Val, false}) {
					return false
				}
			}
		}

		return !out.partner(part, requirement{v, yes})
	})

	return out
}

func (c *condition) partner(x *ssa.Extract, need requirement) bool {
	y, ok := simple(need.value).(*ssa.Extract)
	if !ok || y.Tuple != x.Tuple || y.Index == x.Index {
		return false
	}

	switch y.Tuple.(type) {
	case *ssa.Select, *ssa.UnOp:
		c.received = y.Index == 1 && need.positive
	case *ssa.Call:
		c.pair, c.positive = y.Index+1, need.positive
	default:
		return false
	}

	return true
}

func (s *propagation) fieldCondition(q demand, a *ssa.Alloc) condition {
	out := q.filter
	if out.field != nil || q.path == nil || q.path.part < 0 {
		return out
	}

	s.index.guards(q.at, func(v ssa.Value, yes bool) bool {
		read, ok := v.(*ssa.UnOp)
		if !ok || read.Op != token.MUL {
			return true
		}

		addr, ok := read.X.(*ssa.FieldAddr)
		if !ok || addr.X != a || addr.Field == q.path.part {
			return true
		}

		field := s.part(addr.Field, nil)
		if unchanged(a, field, read, q.at) {
			out.field, out.fieldPositive, out.subject = field, yes, q.path
			return false
		}

		return true
	})

	return out
}

func unchanged(a *ssa.Alloc, path *projection, first, last ssa.Instruction) bool {
	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, path)

	if len(c.exposed) > 0 {
		return false
	}

	left, right := c.reaching(a, first), c.reaching(a, last)

	return len(left) == 1 && len(right) == 1 && left[0] == right[0] && left[0].store != nil &&
		left[0].store.Addr == a &&
		before(left[0].store, first) && before(first, last)
}

func (s *propagation) excluded(q demand, a *ssa.Alloc) bool {
	if q.filter.field == nil || q.path != q.filter.subject {
		return false
	}

	c := cell{writes: make(map[*ssa.Store]*projection)}
	c.collect(a, q.filter.field)

	if !c.stableUntilRead(s.index.loops, a, q.at) {
		return false
	}

	defs := c.reaching(a, q.at)
	if len(c.exposed) != 0 || len(defs) == 0 {
		return false
	}

	for _, d := range defs {
		if d.store == nil || d.path != nil ||
			!s.conflict(q.in, d.store.Val, d.store, q.filter.fieldPositive) {
			return false
		}
	}

	return true
}

func (s *propagation) conflict(f *frame, v ssa.Value, at ssa.Instruction, positive bool) bool {
	const depth = 12
	return s.known(f, v, at, !positive, depth)
}

func (s *propagation) known(f *frame, v ssa.Value, at ssa.Instruction, want bool, depth int) bool {
	s.budget--
	if s.budget <= 0 {
		s.failed = true
		return false
	}

	if depth == 0 {
		return false
	}

	root := simple(v)
	found := false

	s.index.guards(at, func(cond ssa.Value, yes bool) bool {
		found = yes == want && sameRead(simple(cond), root)
		return !found
	})

	if found {
		return true
	}

	return s.definitionMatches(f, root, want, depth)
}

func (s *propagation) definitionMatches(f *frame, v ssa.Value, want bool, depth int) bool {
	switch x := v.(type) {
	case *ssa.Const:
		if x.Value != nil && x.Value.Kind() == constant.Bool {
			return constant.BoolVal(x.Value) == want
		}

		return x.IsNil() && !want
	case *ssa.Parameter:
		if actual, ok := f.actual(x); ok {
			return s.known(f.caller, actual, f.call, want, depth-1)
		}
	case *ssa.Phi:
		for i, edge := range x.Edges {
			b := x.Block().Preds[i]
			if !s.known(f, edge, b.Instrs[len(b.Instrs)-1], want, depth-1) {
				return false
			}
		}

		return len(x.Edges) > 0
	default:
		return want && s.nonNil(f, v, depth)
	}

	return false
}

func (s *propagation) nonNil(f *frame, v ssa.Value, depth int) bool {
	switch x := v.(type) {
	case *ssa.MakeInterface:
		return !types.IsInterface(x.X.Type())
	case *ssa.Alloc, *ssa.MakeChan, *ssa.MakeSlice:
		return true
	case *ssa.UnOp:
		return s.index.sentinel(x)
	case *ssa.Call:
		return cancelled(x) || s.errorCall(f, x, depth-1)
	}

	return false
}

// Two consecutive, unsynchronized reads of the same field can share a
// fact only when control goes straight from the check to the second read
// without an intervening write, call or synchronization point.
func sameRead(a, b ssa.Value) bool {
	if a == b {
		return true
	}

	x, first := fieldRead(a)

	y, second := fieldRead(b)
	if first == nil || second == nil || first.X != second.X || first.Field != second.Field {
		return false
	}

	if len(y.Block().Preds) != 1 || y.Block().Preds[0] != x.Block() {
		return false
	}

	return pureReads(x.Block().Instrs[slices.Index(x.Block().Instrs, ssa.Instruction(x))+1:]) &&
		pureReads(y.Block().Instrs[:slices.Index(y.Block().Instrs, ssa.Instruction(y))])
}

func fieldRead(v ssa.Value) (*ssa.UnOp, *ssa.FieldAddr) {
	read, ok := v.(*ssa.UnOp)
	if !ok || read.Op != token.MUL {
		return nil, nil
	}

	addr, _ := read.X.(*ssa.FieldAddr)

	return read, addr
}

func pureReads(ins []ssa.Instruction) bool {
	for _, op := range ins {
		switch op.(type) {
		case *ssa.BinOp, *ssa.If, *ssa.FieldAddr, *ssa.DebugRef:
		default:
			return false
		}
	}

	return true
}

func (g *Index) sentinel(x *ssa.UnOp) bool {
	global, ok := x.X.(*ssa.Global)
	if !ok || x.Op != token.MUL || global.Object() == nil {
		return false
	}

	key := global.String()
	if valid, seen := g.initialized[key]; seen {
		return valid
	}

	store := g.onlyInitializer(global)
	valid := store != nil && initializedError(store)
	g.initialized[key] = valid

	return valid
}

// A package initializer can reach a method through an interface before
// the error variable is set. Check the prefix once, including local
// functions and callbacks it can use, before relying on a global error.
func initializedError(store *ssa.Store) bool {
	call, ok := store.Val.(*ssa.Call)
	if !ok || !constructor(call) {
		return false
	}

	check := initialization{store: store, seen: make(map[*ssa.Function]bool)}

	return walkInstructions(store, backward, func(op ssa.Instruction) boundary {
		if !check.safe(op) {
			return conflictPath
		}

		return nextInstruction
	})
}

type initialization struct {
	store *ssa.Store
	seen  map[*ssa.Function]bool
}

func (init initialization) safe(op ssa.Instruction) bool {
	switch x := op.(type) {
	case ssa.CallInstruction:
		if _, builtin := x.Common().Value.(*ssa.Builtin); !builtin &&
			x.Common().StaticCallee() == nil {
			return false
		}
	case *ssa.MakeInterface:
		// Boxing a local receiver can allow an imported function to
		// invoke one of this package's methods during initialization.
		if !independentType(x.X.Type(), init.store.Parent().Pkg.Pkg) {
			return false
		}
	}

	var scratch [8]*ssa.Value
	for _, v := range op.Operands(scratch[:0]) {
		if *v == init.store.Addr {
			return false
		}

		if fn, ok := (*v).(*ssa.Function); ok && !init.function(fn) {
			return false
		}
	}

	return true
}

func independentType(t types.Type, pkg *types.Package) bool {
	for {
		switch v := types.Unalias(t).(type) {
		case *types.Pointer:
			t = v.Elem()
		case *types.Slice:
			t = v.Elem()
		case *types.Basic:
			return true
		case *types.Named:
			return v.Obj().Pkg() != pkg && v.TypeArgs().Len() == 0
		default:
			return false
		}
	}
}

func (init initialization) function(fn *ssa.Function) bool {
	if init.seen[fn] {
		return true
	}

	if fn.Pkg == nil || len(fn.TypeArgs()) != 0 {
		return false
	}

	if fn.Pkg != init.store.Parent().Pkg {
		return true
	}

	init.seen[fn] = true
	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			if !init.safe(ins) {
				return false
			}
		}
	}

	return len(fn.Blocks) > 0
}

func (g *Index) onlyInitializer(global *ssa.Global) *ssa.Store {
	var init *ssa.Store

	for _, ref := range g.globals[global.String()] {
		switch x := ref.(type) {
		case *ssa.Store:
			if init != nil || x.Parent().Name() != initializer {
				return nil
			}

			if dst, ok := x.Addr.(*ssa.Global); !ok || dst.String() != global.String() {
				return nil
			}

			init = x
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil
			}
		default:
			return nil
		}
	}

	return init
}

func constructor(call *ssa.Call) bool {
	fn := call.Common().StaticCallee()
	if fn == nil {
		return false
	}

	obj, _ := fn.Object().(*types.Func)

	return observe.ErrorConstructor(obj)
}

func (s *propagation) errorCall(f *frame, x *ssa.Call, depth int) bool {
	if constructor(x) {
		return true
	}

	if depth <= 0 {
		return false
	}

	target := x.Call.StaticCallee()
	if target == nil {
		return false
	}

	for _, store := range joinedInputs(x) {
		if s.known(f, store.Val, store, true, depth) {
			return true
		}
	}

	child := s.enter(f, x, target)
	if child == nil || child.fn.Recover != nil {
		return false
	}

	proved := false

	for _, b := range child.fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}

		if len(ret.Results) != 1 || !s.known(child, ret.Results[0], ret, true, depth) {
			return false
		}

		proved = true
	}

	return proved
}

func joinedInputs(x *ssa.Call) []*ssa.Store {
	if fn := x.Call.StaticCallee(); fn == nil || fn.String() != "errors.Join" ||
		len(x.Call.Args) != 1 {
		return nil
	}

	view, ok := x.Call.Args[0].(*ssa.Slice)
	if !ok || view.Low != nil || view.High != nil || len(*view.Referrers()) != 1 {
		return nil
	}

	return slices.DeleteFunc(observe.ResultStores(view.X, view), func(store *ssa.Store) bool {
		_, ok := store.Addr.(*ssa.IndexAddr)
		return !ok
	})
}
