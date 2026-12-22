package observe

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"iter"

	"golang.org/x/tools/go/ssa"
)

// Keep each callback's source references together with the instructions
// that consume it in one function. A use elsewhere remains a separate edge.
type callback struct {
	fn    *ssa.Function
	nodes []ast.Node
	refs  []ssa.Instruction
}

// IndexCallbacks uses SSA's local reference lists for function literals.
// Package-level functions have no such list. Index their operands once
// per containing function, including any direct calls to the same value.
func (d *Routine) IndexCallbacks(names []*ast.Ident) {
	owner := d.Function
	if owner.TypeParams().Len() != 0 || owner.Signature.RecvTypeParams().Len() != 0 {
		return
	}

	for _, fn := range owner.AnonFuncs {
		if node, ok := fn.Syntax().(*ast.FuncLit); ok && fn.Referrers() != nil {
			d.callbacks = append(d.callbacks, callback{
				fn: fn, nodes: []ast.Node{node}, refs: *fn.Referrers(),
			})
		}
	}

	if len(names) != 0 {
		d.indexNamedCallbacks(names)
	}
}

// CapturedInputs associates a captured initializer with uses that can
// invoke its closure. Creation alone does not run the closure.
func (s Scenarios) CapturedInputs(read *ssa.UnOp) iter.Seq2[ssa.Value, *ssa.BasicBlock] {
	return func(yield func(ssa.Value, *ssa.BasicBlock) bool) {
		origin, binding := CapturedValue(read)
		if origin == nil {
			return
		}

		for _, ref := range *binding.Referrers() {
			if call, ok := ref.(*ssa.Call); ok && s.invokes(call, binding) &&
				!yield(origin, call.Block()) {
				return
			}
		}
	}
}

func (s Scenarios) invokes(call *ssa.Call, callback *ssa.MakeClosure) bool {
	if call.Call.Value == callback {
		return true
	}

	fn := s.Callee(call)
	if fn == nil {
		return false
	}

	path, ok := s.openReturns().Enter(call, fn)
	if !ok {
		return false
	}

	for i, arg := range call.Call.Args {
		if arg != callback {
			continue
		}

		p := fn.Params[i]
		for _, use := range *p.Referrers() {
			if invoke, ok := use.(ssa.CallInstruction); ok && invoke.Common().Value == p &&
				path.reaches(invoke.Block()) {
				return true
			}
		}
	}

	return false
}

func (p ReturnPath) bindCaptures(fn *ssa.Function, values bindings) ReturnPath {
	for _, free := range fn.FreeVars {
		origin, _ := capturedOrigin(free)
		if origin == nil {
			continue
		}

		for _, use := range *free.Referrers() {
			if read, ok := use.(*ssa.UnOp); ok {
				values.values[read] = p.env.get(origin)
			}
		}
	}

	route := paths{Routine: &Routine{Function: fn}}

	return ReturnPath{env: values, blocks: route.route(values)}
}

// CallbackPaths checks where the enclosing closure can run for the
// selected supplier. Passing a closure on can leave its arguments open.
func (p ReturnPath) CallbackPaths(call *ssa.Call, binding *ssa.MakeClosure) iter.Seq[ReturnPath] {
	return func(yield func(ReturnPath) bool) {
		if binding == nil {
			if p.reaches(call.Block()) {
				yield(p)
			}

			return
		}

		for _, use := range *binding.Referrers() {
			invoke, ok := use.(*ssa.Call)
			if !ok || !p.reaches(invoke.Block()) {
				continue
			}

			var path ReturnPath
			if invoke.Call.Value == binding {
				path, ok = p.Enter(invoke, call.Parent())
			} else {
				path = p.bindCaptures(call.Parent(), newBindings(p.env.returns))
			}

			if ok && path.reaches(call.Block()) && !yield(path) {
				return
			}
		}
	}
}

func (d *Routine) indexNamedCallbacks(names []*ast.Ident) {
	indices := make(map[*ssa.Function]int)

	for _, id := range names {
		obj, ok := d.Info.Uses[id].(*types.Func)
		if !ok {
			continue
		}

		fn := d.Function.Prog.FuncValue(obj)
		if fn == nil {
			continue
		}

		i, ok := indices[fn]
		if !ok {
			i = len(d.callbacks)
			indices[fn] = i
			d.callbacks = append(d.callbacks, callback{fn: fn})
		}

		d.callbacks[i].nodes = append(d.callbacks[i].nodes, id)
	}

	var buf [8]*ssa.Value

	for _, block := range d.Function.Blocks {
		for _, ins := range block.Instrs {
			for _, operand := range ins.Operands(buf[:0]) {
				fn, _ := (*operand).(*ssa.Function)
				if i, ok := indices[fn]; ok {
					d.callbacks[i].refs = append(d.callbacks[i].refs, ins)
				}
			}
		}
	}
}

// InactiveCallbacks finds references that cannot invoke their callbacks
// on any test input. Other references to the same function stay live.
func (s Scenarios) InactiveCallbacks(excluded map[ast.Node]bool) map[*ssa.Function][]ast.Node {
	inactive := make(map[*ssa.Function][]ast.Node)

	for _, d := range s.decls {
		if len(d.callbacks) == 0 {
			continue
		}

		// In an open caller every block is possible. Literal map keys
		// and direct calls with known arguments can still decide a use.
		inputs := []*sample{nil}
		if r := s.suite[d.Function]; r != nil {
			inputs = r.tests.inputs
		}

		p := callbackTrace{useTrace: s.trace()}
		for _, c := range d.callbacks {
			if !excluded[c.nodes[0]] && p.excluded(c, inputs) {
				inactive[d.Function] = append(inactive[d.Function], c.nodes...)
			}
		}
	}

	return inactive
}

type callbackTrace struct {
	useTrace
	reads map[ssa.Value][]ssa.Instruction
}

func (p *callbackTrace) excluded(c callback, inputs []*sample) bool {
	if len(inputs) == 0 || len(c.refs) == 0 {
		return false
	}

	for _, in := range inputs {
		if !p.unusedBy(c.fn, callbackSlot{}, in, c.refs) {
			return false
		}
	}

	return true
}

// Follow the callback itself, or one field or map entry containing it.
// Only a fresh allocation lets us follow every alias from its origin.
type callbackSlot struct {
	field int // index + 1
	key   constant.Value
}

func (p *callbackTrace) unused(v ssa.Value, at callbackSlot, in *sample) bool {
	refs, ok := p.references(v, at)
	return ok && p.unusedBy(v, at, in, refs)
}

func (p *callbackTrace) unusedBy(
	v ssa.Value,
	at callbackSlot,
	in *sample,
	refs []ssa.Instruction,
) bool {
	return p.eachUse(v, refs, in, func(ref ssa.Instruction) bool {
		switch x := ref.(type) {
		case *ssa.Call:
			return p.argument(v, x, at, in)
		case *ssa.Return:
			return p.returned(v, x, at, in)
		case *ssa.MakeClosure:
			return x.Fn == v && p.unused(x, at, in)
		case *ssa.ChangeType, *ssa.Phi:
			return p.unused(ref.(ssa.Value), at, in)
		case *ssa.BinOp:
			return x.Op == token.EQL || x.Op == token.NEQ
		case *ssa.UnOp:
			return x.Op == token.MUL && p.unused(x, at, in)
		}

		return p.storage(v, ref, at, in)
	})
}

// A table with N callbacks has N stores. Index its possible readers
// once instead of revisiting all N stores for each callback. Retain
// aliases and every operation that might expose an entry.
func (p *callbackTrace) references(v ssa.Value, at callbackSlot) ([]ssa.Instruction, bool) {
	raw := v.Referrers()
	if raw == nil {
		return nil, false
	}

	if at.key == nil {
		return *raw, true
	}

	if refs, ok := p.reads[v]; ok {
		return refs, true
	}

	if !p.spend(len(*raw)) {
		return nil, false
	}

	if p.reads == nil {
		p.reads = make(map[ssa.Value][]ssa.Instruction)
	}

	var reads []ssa.Instruction

	for _, ref := range *raw {
		if x, ok := ref.(*ssa.MapUpdate); ok && x.Map == v && x.Key != v && x.Value != v {
			continue
		}

		reads = append(reads, ref)
	}

	p.reads[v] = reads

	return reads, true
}

// A write into a fresh object starts a trace of that object. Reads
// project the callback back out of the selected field or map entry.
func (p *callbackTrace) storage(
	v ssa.Value,
	ref ssa.Instruction,
	at callbackSlot,
	in *sample,
) bool {
	switch x := ref.(type) {
	case *ssa.Store:
		return p.store(v, x, at, in)
	case *ssa.FieldAddr:
		if at.field != x.Field+1 {
			_, local := fieldStore(x)
			return at.field != 0 && local
		}

		return p.unused(x, callbackSlot{}, in)
	case *ssa.Field:
		return at.field != 0 && (at.field != x.Field+1 || p.unused(x, callbackSlot{}, in))
	case *ssa.MapUpdate:
		return p.update(v, x, at, in)
	case *ssa.Lookup:
		return p.lookup(v, x, at, in)
	}

	return false
}

func (p *callbackTrace) store(v ssa.Value, x *ssa.Store, at callbackSlot, in *sample) bool {
	if x.Val != v {
		return true // Writing through an address does not read the previous value.
	}

	addr := x.Addr
	if field, ok := addr.(*ssa.FieldAddr); ok && at == (callbackSlot{}) {
		addr = field.X
		at.field = field.Field + 1
	}

	_, local := addr.(*ssa.Alloc)

	return local && p.unused(addr, at, in)
}

func (p *callbackTrace) update(v ssa.Value, x *ssa.MapUpdate, at callbackSlot, in *sample) bool {
	_, fresh := x.Map.(*ssa.MakeMap)
	if !fresh || x.Value != v || at != (callbackSlot{}) {
		return false
	}

	key := in.mapKey(x.Key, x.Parent())

	return key != nil && p.unused(x.Map, callbackSlot{key: key}, in)
}

func (p *callbackTrace) lookup(v ssa.Value, x *ssa.Lookup, at callbackSlot, in *sample) bool {
	if x.X != v || at.key == nil {
		return false
	}

	key := in.mapKey(x.Index, x.Parent())
	if key != nil && key.Kind() == at.key.Kind() && constant.Compare(key, token.NEQ, at.key) {
		return true
	}

	return !x.CommaOk && p.unused(x, callbackSlot{}, in)
}

func (in *sample) mapKey(v ssa.Value, owner *ssa.Function) constant.Value {
	var args arguments
	if in != nil {
		args = in.args
	}

	key := newBindings(nil).bind(owner, args).get(v).Value
	if key != nil && (key.Kind() == constant.String || key.Kind() == constant.Int) {
		return key
	}

	return nil
}

// Match the call that carried this value. An indirect call, open body,
// missing input or unknown consumer may invoke the callback.
func (p *callbackTrace) argument(v ssa.Value, call *ssa.Call, at callbackSlot, in *sample) bool {
	target := p.suite[call.Call.StaticCallee()]
	if target == nil || call.Call.Value == v {
		return false
	}

	found := false

	for _, input := range target.tests.inputs {
		if !p.spend(1 + len(input.clients)) {
			return false
		}

		for _, from := range input.clients {
			if from.site.Call != call || from.caller != in {
				continue
			}

			for i, arg := range call.Call.Args {
				if arg == v && !p.unused(target.Function.Params[i], at, input) {
					return false
				}
			}

			found = true

			break
		}
	}

	return found
}

func (p *callbackTrace) returned(v ssa.Value, ret *ssa.Return, at callbackSlot, in *sample) bool {
	for i, value := range ret.Results {
		if value == v && !in.eachResult(i, func(result ssa.Value, c client) bool {
			return !c.site.TargetDependent && p.unused(result, at, c.caller)
		}) {
			return false
		}
	}

	return true
}
