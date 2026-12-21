// Package observe compares what Go callers and tests can observe from a result.
package observe

import (
	"fmt"
	"go/token"
	"go/types"
	"math"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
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
// Each simulation needs its own cache because its exclusions can differ.
func (uses Uses) ReturnedThrough(call *ssa.Call, slot int, edits *Constants) ([]int, bool) {
	value := resultValue(call, slot)
	if value == nil {
		return nil, false
	}

	use := uses.sinks(value, edits)

	return use.results, !use.unknown && !use.diagnostic
}

func (uses Uses) sinks(v ssa.Value, edits *Constants) consumers {
	if cached, ok := uses[v]; ok {
		return cached
	}

	// A loop-carried phi can depend on itself. A cycle is not a discard.
	uses[v] = consumers{unknown: true}

	var use consumers

	for _, ref := range *v.Referrers() {
		if edits.excludes(ref) {
			continue
		}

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

			out := uses.sinks(next, edits)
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

func totalOperation(ref ssa.Instruction, paths ...bindings) ssa.Value {
	switch op := ref.(type) {
	case *ssa.Field, *ssa.Phi, *ssa.ChangeType, *ssa.Extract:
		return ref.(ssa.Value)
	case *ssa.Call:
		if _, query := stringFunction(staticFunc(op)); query || lengthOperand(op) != nil {
			return op
		}
	default:
		if v, ok := ref.(ssa.Value); ok && totalScalar(v, paths...) {
			return v
		}
	}

	return nil
}

func totalScalar(v ssa.Value, paths ...bindings) bool {
	switch op := v.(type) {
	case *ssa.Convert:
		return astutil.IsInteger(op.X.Type()) && astutil.IsInteger(op.Type())
	case *ssa.UnOp:
		return op.Op == token.NOT || op.Op == token.SUB || op.Op == token.XOR
	case *ssa.BinOp:
		basic, ok := op.X.Type().Underlying().(*types.Basic)
		if !ok {
			// A comparison with nil never compares dynamic values.
			return model.IsNilConstant(op.X) || model.IsNilConstant(op.Y)
		}

		if op.Op == token.ADD && basic.Info()&types.IsString != 0 {
			return boundedConcat(op, paths)
		}

		return !canPanic(op.Op)
	}

	return false
}

// Runtime string lengths must fit int even on 32-bit Go. Check every
// execution that can reach the addition, including both sides of an edit.
func boundedConcat(op *ssa.BinOp, paths []bindings) bool {
	for _, p := range paths {
		left, leftKnown := p.get(op.X).size().integer()
		right, rightKnown := p.get(op.Y).size().integer()

		if leftKnown && left == 0 || rightKnown && right == 0 {
			continue
		}

		if !leftKnown || !rightKnown || left > math.MaxInt32-right {
			return false
		}
	}

	return len(paths) > 0
}

func canPanic(op token.Token) bool {
	return op == token.QUO || op == token.REM || op == token.SHL || op == token.SHR
}

const lengthBuiltin = "len"

func lengthOperand(call *ssa.Call) ssa.Value {
	fn, ok := call.Call.Value.(*ssa.Builtin)
	if !ok || fn.Name() != lengthBuiltin {
		return nil
	}

	v := call.Call.Args[0]
	switch v.Type().Underlying().(type) {
	case *types.Slice, *types.Basic:
		return v
	}

	return nil
}

// Every use must be safe. Work forwards to find effects, then backwards
// from each consumer to see what the two alternatives make it observe.
// A changed branch, possible panic or escaped value vetoes the edit.
type impact struct {
	useTrace
	evidence string
	tests    bool
}

// At a call boundary only the edited result and unchanged literal arguments
// are available. Reading an old value of a sibling result would be unsound
// when the same edit changes more than one result or call.
type comparison struct {
	before, after bindings
	root          ssa.Value
	diff          linearDelta
	input         *sample
	files         *token.FileSet
}

func compareInput(v ssa.Value, d results, in *sample, files *token.FileSet) comparison {
	var inputs map[ssa.Value]fact
	if in != nil {
		inputs = in.literals
	}

	return comparison{
		before: singleUse(v, d.original, inputs),
		after:  singleUse(v, d.modified, inputs),
		root:   v,
		diff:   d.diff,
		input:  in,
		files:  files,
	}
}

// Compute just the operands requested by this expression. Repeated reads
// of one input change together, including reads of a copied record.
func (c comparison) at(v ssa.Value) results {
	d := results{original: c.before.get(v), modified: c.after.get(v)}
	if v == c.root {
		d.diff = c.diff
	}

	return d
}

func (p *impact) returned(in *sample, slot int, d results, field []int) bool {
	return in.eachResult(slot, func(v ssa.Value, c client) bool {
		return (p.tests || !c.site.TargetDependent) &&
			p.unseen(v, field, compareInput(v, d, c.caller, c.site.Files))
	})
}

// field is the path to the only changed part of a copied record. An
// empty path means that any part of the value can differ.
func (p *impact) unseen(v ssa.Value, field []int, c comparison) bool {
	if v.Referrers() == nil {
		return false
	}

	d := c.at(v)
	// A direct return or argument forwards the same difference. Keep
	// each invocation separate, even when two calls share their target.
	if len(d.diff) != 0 {
		if !p.spend(1) || len(v.Parent().Blocks) == 0 {
			return false
		}

		block := v.Parent().Blocks[0]
		if ins, ok := v.(ssa.Instruction); ok {
			block = ins.Block()
		}

		if (changedValues{v: d.diff}).converge(block) {
			return true
		}
	}

	return p.eachUse(v, *v.Referrers(), c.input, func(ref ssa.Instruction) bool {
		if branch, ok := ref.(*ssa.If); ok {
			return p.condition(branch, c)
		}
		// Once the two values agree, even an opaque effect receives
		// the same argument.
		return d.identical() || p.follow(v, ref, field, c)
	})
}

func (p *impact) follow(v ssa.Value, ref ssa.Instruction, field []int, c comparison) bool {
	switch use := ref.(type) {
	case *ssa.Return:
		return p.outputs(v, use, field, c)
	case *ssa.Store:
		return p.localStore(v, use, field, c)
	case *ssa.MakeInterface:
		return p.tests && diagnosticArgument(use)
	case *ssa.Call:
		if totalOperation(use) == nil {
			if _, builtin := use.Call.Value.(*ssa.Builtin); builtin {
				return p.copyUse(v, use, field, c)
			}

			return p.argument(v, use, field, c)
		}

		return p.unseen(use, field, c)
	case *ssa.Phi:
		// The other predecessors do not read this incoming value.
		return p.unseen(use, field, compareInput(use, c.at(v), c.input, c.files))
	case *ssa.IndexAddr, *ssa.Index, *ssa.Slice:
		return p.collectionUse(v, ref, field, c)
	case *ssa.Field:
		return p.part(use, use.Field, nil, field, c)
	}

	next := totalOperation(ref, c.before, c.after)

	return next != nil && p.unseen(next, field, c)
}

func (p *impact) outputs(v ssa.Value, ret *ssa.Return, field []int, c comparison) bool {
	for i, result := range ret.Results {
		if result == v && !p.returned(c.input, i, c.at(v), field) {
			return false
		}
	}

	return true
}

func (p *impact) condition(branch *ssa.If, c comparison) bool {
	d := c.at(branch.Cond)
	if !d.identical() {
		return false
	}

	if !p.tests || p.evidence != "" {
		return true
	}

	position, reject := failureEdge(branch)
	if !position.IsValid() {
		return true
	}

	value, _ := d.original.boolean()
	if value != reject {
		p.evidence = fmt.Sprintf(
			"The failure check at %s accepts both results. ",
			sourcePoint(c.files, position),
		)
	}

	return true
}

// Observe the parameter in the body indexed for this call. Only this
// invocation receives the changed argument. Leave other derived inputs open.
func (p *impact) argument(v ssa.Value, call *ssa.Call, field []int, c comparison) bool {
	target := p.suite[call.Call.StaticCallee()]
	if target == nil || call.Call.Value == v || len(target.Function.Params) != len(call.Call.Args) {
		return false
	}

	callee := &sample{
		clients:  []client{{site: &CallSite{Call: call, Files: c.files}, caller: c.input}},
		literals: make(map[ssa.Value]fact),
	}
	for i, arg := range call.Call.Args {
		param := target.Function.Params[i]
		if k, ok := arg.(*ssa.Const); ok {
			callee.literals[param] = constantFact(k)
		} else if c.input != nil {
			callee.literals[param] = c.input.literals[arg]
		}
	}

	for i, arg := range call.Call.Args {
		param := target.Function.Params[i]
		if arg == v && !p.unseen(param, field, compareInput(param, c.at(v), callee, target.Files)) {
			return false
		}
	}

	return true
}

// A stored value can leave this function in a larger result. Follow
// every load, including copies of the entire record. Never reason about
// an escaping allocation, ambiguous writes or captures via pointers.
func (p *impact) localStore(v ssa.Value, store *ssa.Store, field []int, c comparison) bool {
	if store.Addr == v || store.Val != v {
		return false
	}

	memory := c.before.memory()
	root, path := memory.addressPath(store.Addr)

	local, ok := root.(*ssa.Alloc)
	if !ok {
		return false
	}

	record := memory.record(local)
	if record == nil || local.Heap && record.view == nil {
		return false
	}

	for _, i := range path {
		record = record.writes[i]
		if record == nil {
			return false
		}
	}

	return !record.ambiguous && record.base == store &&
		p.loads(local, store, append(path, field...), c)
}

func (p *impact) loads(addr ssa.Value, store *ssa.Store, field []int, c comparison) bool {
	refs := *addr.Referrers()
	if !p.spend(1 + len(refs)) {
		return false
	}

	for _, ref := range refs {
		if !p.loadUse(addr, ref, store, field, c) {
			return false
		}
	}

	return true
}

func (p *impact) loadUse(
	addr ssa.Value,
	ref ssa.Instruction,
	store *ssa.Store,
	field []int,
	c comparison,
) bool {
	switch x := ref.(type) {
	case *ssa.UnOp:
		return (store == nil || instructionBefore(store, x)) && p.unseen(x, field, c)
	case *ssa.FieldAddr:
		return p.part(x, x.Field, store, field, c)
	case *ssa.IndexAddr:
		i, ok := c.indexed(addr, x.Index)
		return ok && p.part(x, i, store, field, c)
	case *ssa.Slice:
		return store != nil && instructionBefore(store, x) && p.collectionUse(addr, x, field, c)
	case *ssa.Store:
		// The local storage owner has checked the writers. Any other
		// address (including a pointer into a borrowed slice) must be read-only.
		return store != nil && x.Addr == addr
	}

	return false
}

func (p *impact) part(
	addr ssa.Value,
	i int,
	store *ssa.Store,
	field []int,
	c comparison,
) bool {
	if len(field) > 0 {
		if field[0] != i {
			// A copy of another field is independent. A pointer into
			// borrowed storage must not escape to an unknown consumer.
			switch addr.(type) {
			case *ssa.IndexAddr, *ssa.FieldAddr:
				return store != nil || model.ReadOnlyFields(addr, nil)
			}

			return true
		}

		field = field[1:]
	}

	switch addr.(type) {
	case *ssa.IndexAddr, *ssa.FieldAddr:
		return p.loads(addr, store, field, c)
	}

	return p.unseen(addr, field, c)
}

// A copy to fresh storage keeps the changed element at the same
// offset. The number copied cannot depend on the element's contents.
func (p *impact) copyUse(v ssa.Value, call *ssa.Call, field []int, c comparison) bool {
	args := call.Call.Args

	const operands = 2

	if len(field) == 0 || len(args) != operands || args[1] != v || args[0] == v {
		return false
	}

	dst := args[0]
	if builtinNamed(call, "append") {
		return model.IsNilConstant(dst) && p.unseen(call, field, c)
	}

	if !builtinNamed(call, "copy") || sliceInitializer(dst) != call {
		return false
	}

	return p.eachUse(dst, *dst.Referrers(), c.input, func(ref ssa.Instruction) bool {
		return ref == call || p.follow(dst, ref, field, c)
	})
}

func (p *impact) collectionUse(v ssa.Value, ref ssa.Instruction, field []int, c comparison) bool {
	var source, index ssa.Value

	switch x := ref.(type) {
	case *ssa.IndexAddr:
		source, index = x.X, x.Index
	case *ssa.Index:
		source, index = x.X, x.Index
	case *ssa.Slice:
		if _, ptr := x.X.Type().Underlying().(*types.Pointer); ptr && !localAddress(x.X) {
			return false
		}

		// Full views preserve element offsets. A changed bound or an
		// unknown capacity could make just one alternative panic.
		return x.Low == nil && x.High == nil && x.Max == nil && p.unseen(x, field, c)
	default:
		return false
	}

	i, ok := c.indexed(source, index)

	return v == source && ok && p.part(ref.(ssa.Value), i, nil, field, c)
}

func (c comparison) indexed(x, index ssa.Value) (int, bool) {
	pair := c.at(index)

	i, ok := pair.original.index()
	if !ok || !pair.identical() {
		return 0, false
	}

	t := x.Type().Underlying()
	if ptr, ok := t.(*types.Pointer); ok {
		if !localAddress(x) {
			return 0, false
		}

		t = ptr.Elem().Underlying()
	}

	switch a := t.(type) {
	case *types.Array:
		return i, int64(i) < a.Len()
	case *types.Slice:
		pair := c.at(x)
		return i, pair.original.contains(i) && pair.modified.contains(i)
	}

	return 0, false
}

// Field and index addresses have already passed their own checks. An
// arbitrary pointer might be nil on just one of the two paths.
func localAddress(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Alloc, *ssa.FieldAddr, *ssa.IndexAddr:
		return true
	default:
		return false
	}
}
