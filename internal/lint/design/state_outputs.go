package design

import (
	"cmp"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Trace only outputs that can actually carry this field. A type-correct
// assignment elsewhere in the method (for logging, for example) does not
// imply a transition. A queue or an escaped callback still has open inputs.
type stateOutputs struct {
	*declarations
	record  types.Type
	key     string
	carrier map[types.Type]bool
}

// A recursive field can lead back to a record whose later fields
// contain the state. Cache a negative answer only after the full walk.
func (s *stateOutputs) carries(t types.Type) bool {
	if found, seen := s.carrier[t]; seen {
		return found
	}

	seen := make(map[types.Type]bool)

	work := []types.Type{t}
	for len(work) > 0 {
		last := len(work) - 1
		x := types.Unalias(work[last])
		work = work[:last]

		if seen[x] {
			continue
		}

		if s.named(x) == s.record || s.carrier[x] {
			s.carrier[t] = true
			return true
		}

		seen[x] = true
		switch part := x.Underlying().(type) {
		case *types.Pointer:
			work = append(work, part.Elem())
		case *types.Array:
			work = append(work, part.Elem())
		case *types.Slice:
			work = append(work, part.Elem())
		case *types.Struct:
			for field := range part.Fields() {
				work = append(work, field.Type())
			}
		}
	}

	for item := range seen {
		s.carrier[item] = false
	}

	return false
}

type outputTrace struct {
	*stateOutputs
	from      string
	remaining int
	results   []observe.StateTransition
}

type returnUse struct {
	value ssa.Value
	block *ssa.BasicBlock
	next  *ssa.BasicBlock // Required outgoing edge when the use is a phi input.
}

type returnFrame struct {
	path observe.ReturnPath
	*outputTrace
	owner  *function
	caller *returnFrame
	site   *ssa.Call
	exit   *ssa.Return
	use    returnUse
	seen   map[returnUse]bool
}

// The successful edge must dominate the returned value. This covers
// type switches and comma-ok assertions without attributing an error
// return or a subsequent common continuation to the accepted type.
func onSuccess(check *ssa.TypeAssert, block *ssa.BasicBlock) bool {
	if !check.CommaOk {
		return check.Block().Dominates(block)
	}

	for _, use := range *check.Referrers() {
		okValue, ok := use.(*ssa.Extract)
		if !ok || okValue.Index != 1 {
			continue
		}

		for _, test := range *okValue.Referrers() {
			branch, ok := test.(*ssa.If)
			if !ok {
				continue
			}

			success := branch.Block().Succs[0]
			if edgeDominates(success, block) {
				return true
			}
		}
	}

	return false
}

func (s *stateOutputs) transitions(
	owner *function,
	checks []*ssa.TypeAssert,
) []observe.StateTransition {
	var out []observe.StateTransition

	for _, check := range checks {
		// Limit the number of SSA values examined per case. Exhaustion
		// can only omit evidence, never turn an open route into a proof.
		const valuesPerState = 64

		trace := outputTrace{
			stateOutputs: s,
			from:         stateTypeName(check.AssertedType),
			remaining:    owner.routine.Limit * valuesPerState,
		}

		root := returnFrame{outputTrace: &trace, owner: owner, seen: make(map[returnUse]bool),
			path: s.program.Scenarios.Accepted(&owner.routine, check)}
		for _, block := range owner.routine.Function.Blocks {
			exit, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
			if ok && root.path.Reaches(block) && onSuccess(check, block) {
				for _, v := range exit.Results {
					root.value(v, block, nil)
				}
			}
		}

		out = append(out, trace.results...)
	}

	slices.SortFunc(out, func(a, b observe.StateTransition) int {
		return cmp.Or(
			cmp.Compare(a.From, b.From),
			cmp.Compare(a.To, b.To),
			bySource(a.Write, b.Write),
		)
	})

	return slices.CompactFunc(out, func(a, b observe.StateTransition) bool {
		return a.From == b.From && a.To == b.To && a.Write == b.Write
	})
}

// The result slot and the caller belong to this frame. Following a
// parameter back into a *different* invocation would mix unrelated jobs.
func (f *returnFrame) value(v ssa.Value, block, next *ssa.BasicBlock) {
	use := returnUse{v, block, next}
	if f.remaining <= 0 || f.seen[use] || !f.carries(v.Type()) {
		return
	}

	f.remaining--

	f.seen[use] = true

	switch x := v.(type) {
	case *ssa.Phi:
		for i, e := range x.Edges {
			if f.path.Edge(x.Block().Preds[i], x.Block()) {
				f.value(e, x.Block().Preds[i], x.Block())
			}
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			f.stores(x.X, x)
		}
	case *ssa.Slice:
		f.stores(x.X, x)
	case *ssa.ChangeType:
		f.value(x.X, block, next)
	default:
		f.transfer(use)
	}
}

// Cross a call boundary with the requested result or the corresponding
// argument. A returned parameter belongs to this invocation alone.
func (f *returnFrame) transfer(use returnUse) {
	switch x := use.value.(type) {
	case *ssa.Call:
		f.call(x, use, 0)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			f.call(call, use, x.Index)
		}
	case *ssa.Parameter:
		if f.caller != nil {
			i := slices.Index(x.Parent().Params, x)
			if i >= 0 && i < len(f.site.Call.Args) {
				f.caller.value(f.site.Call.Args[i], f.site.Block(), nil)
			}
		}
	}
}

// A slice in a sibling field cannot change a record's own type tag.
// Recursive records can also return nested records by reference.
func (s *stateOutputs) copiedRecord(t types.Type) bool {
	if s.named(types.Unalias(t)) != s.record {
		return false
	}

	for field := range t.Underlying().(*types.Struct).Fields() {
		if s.carries(field.Type()) {
			return false
		}
	}

	return true
}

func (f *returnFrame) call(call *ssa.Call, use returnUse, slot int) {
	result := use.value
	if !f.copiedRecord(result.Type()) && !f.path.Stable(result) {
		return
	}

	if b, ok := call.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
		for _, arg := range call.Call.Args {
			f.value(arg, call.Block(), nil)
		}

		return
	}

	child := f.child(call)
	if child == nil {
		return
	}

	child.use = use
	for _, block := range child.owner.routine.Function.Blocks {
		exit, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
		if ok && slot < len(exit.Results) && child.admits(exit) {
			child.exit = exit
			clear(child.seen)
			child.value(exit.Results[slot], block, nil)
		}
	}
}

// A wrapper can forward both results to a caller that checks only the
// status. Keep the chosen return together through the entire chain.
func (f *returnFrame) admits(exit *ssa.Return) bool {
	path := f.path
	if !path.Reaches(exit.Block()) {
		return false
	}

	for step := f; step.caller != nil && len(exit.Results) > 1; step = step.caller {
		path = path.AtCaller(step.site, exit)

		use := step.use
		if !path.Reaches(use.block) || use.next != nil && !path.Edge(use.block, use.next) {
			return false
		}

		exit = step.caller.exit
	}

	return true
}

func (f *returnFrame) child(call *ssa.Call) *returnFrame {
	next := f.byFunc[f.program.Scenarios.Callee(call)]
	if next == nil || next.routine.TargetDependent {
		return nil
	}

	for frame := f; frame != nil; frame = frame.caller {
		if next == frame.owner {
			return nil
		}
	}

	path, ok := f.path.Through(call, &next.routine)
	if !ok {
		return nil
	}

	return &returnFrame{
		path:        path,
		outputTrace: f.outputTrace,
		owner:       next,
		caller:      f,
		site:        call,
		seen:        make(map[returnUse]bool),
	}
}

func (f *returnFrame) stores(v ssa.Value, read ssa.Instruction) {
	// Do not attribute array elements beyond the selected range.
	if view, ok := read.(*ssa.Slice); ok &&
		(view.Low != nil || view.High != nil || view.Max != nil || !f.path.Stable(view)) {
		return
	}

	for _, store := range observe.ResultStores(v, read) {
		addr, ok := store.Addr.(*ssa.FieldAddr)
		if !ok || deadcode.FieldKey(addr.X.Type(), []int{addr.Field}) != f.key {
			f.value(store.Val, store.Block(), nil)
			continue
		}

		f.write(addr, store.Val)
	}
}

func (f *returnFrame) write(addr *ssa.FieldAddr, v ssa.Value) {
	t := f.path.DynamicType(v)
	if t == nil || !addr.Pos().IsValid() {
		return
	}

	move := observe.StateTransition{
		From:  f.from,
		To:    stateTypeName(t),
		Write: f.point(addr.Pos(), f.owner.fn.Name.Name),
	}
	for frame := f; frame.caller != nil; frame = frame.caller {
		move.Via = append(
			move.Via,
			frame.caller.point(frame.site.Pos(), frame.owner.fn.Name.Name),
		)
	}

	slices.Reverse(move.Via)
	f.results = append(f.results, move)
}

func (f *returnFrame) point(pos token.Pos, name string) observe.Span {
	return observe.Lines(nil).Add(f.owner.pkg.FSet, name, pos, pos+1)
}
