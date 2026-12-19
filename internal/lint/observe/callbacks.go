package observe

import (
	"go/ast"
	"go/constant"
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// InactiveCallbacks finds function literals that cannot run on any test
// input. A literal has a complete list of local uses. Named functions,
// including methods, can be referenced from outside the declaration.
func (s Scenarios) InactiveCallbacks(excluded map[ast.Node]bool) []*ssa.Function {
	var inactive []*ssa.Function

	for _, d := range s.decls {
		owner := d.Function
		if len(owner.AnonFuncs) == 0 || owner.TypeParams().Len() != 0 ||
			owner.Signature.RecvTypeParams().Len() != 0 {
			continue
		}
		// In an open caller every block is possible. Literal map keys
		// and direct calls with known arguments can still decide a use.
		inputs := []*sample{nil}
		if r := s.suite[owner]; r != nil {
			inputs = r.tests.inputs
		}

		p := callbackTrace{useTrace: s.trace()}
		for _, fn := range owner.AnonFuncs {
			if node, ok := fn.Syntax().(*ast.FuncLit); ok && !excluded[node] &&
				p.excluded(fn, inputs) {
				inactive = append(inactive, fn)
			}
		}
	}

	return inactive
}

type callbackTrace struct {
	useTrace
	reads map[ssa.Value][]ssa.Instruction
}

func (p *callbackTrace) excluded(fn *ssa.Function, inputs []*sample) bool {
	if len(inputs) == 0 || fn.Referrers() == nil || len(*fn.Referrers()) == 0 {
		return false
	}

	for _, in := range inputs {
		if !p.unused(fn, callbackSlot{}, in) {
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
	if !ok {
		return false
	}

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

	key := args.bind(owner, nil).get(v).Value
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
