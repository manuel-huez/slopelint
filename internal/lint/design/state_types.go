package design

import (
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

type typeArguments struct {
	fn *ssa.Function
	at observe.Span
}

func (d *index) instance(owner *function, call ssa.CallInstruction) {
	fn := call.Common().StaticCallee()
	if fn == nil || len(fn.TypeArgs()) == 0 || !call.Pos().IsValid() {
		return
	}

	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return
	}

	if d.instances == nil {
		d.instances = make(map[string][]typeArguments)
	}

	key := obj.Origin().FullName()
	at := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), call.Pos(), call.Pos()+1)
	d.instances[key] = append(d.instances[key], typeArguments{fn, at})
}

// Use the checked instantiation. Rebuilding a type from its underlying
// fields would turn a local defined type into an unrelated unnamed one.
func (a typeArguments) valueType(sig *types.Signature, t types.Type) types.Type {
	if param, ok := types.Unalias(t).(*types.TypeParam); ok && param.Index() >= 0 &&
		param.Index() < len(a.fn.TypeArgs()) {
		return a.fn.TypeArgs()[param.Index()]
	}

	if sig.Params().Len() == a.fn.Signature.Params().Len() {
		for i := range sig.Params().Len() {
			p := sig.Params().At(i)
			if types.Identical(t, p.Type()) {
				return a.fn.Signature.Params().At(i).Type()
			}
		}
	}

	if stateShape(t, true) {
		return t
	}

	return nil
}

func (s *stateSlot) genericWrite(d *index, fn *types.Func, t types.Type, at observe.Span) {
	s.open = true

	if t == nil || t == types.Typ[types.UntypedNil] {
		return
	}

	for _, instance := range d.instances[fn.FullName()] {
		typ := instance.valueType(fn.Signature(), t)
		if typ == nil || types.IsInterface(typ) {
			continue
		}

		if v := s.write(d.declarations, typ, at); v != nil {
			v.Inputs = append(v.Inputs, instance.at)
		}
	}
}

// Count each occurrence since a short alias chain can double its
// printed size at each level. Stop at named types. Local definitions
// in a generic body can vary by call.
func stateShape(t types.Type, packageOnly bool) bool {
	const maxExpandedNodes = 256

	budget := shapeBudget{remaining: maxExpandedNodes, packageOnly: packageOnly}

	return budget.allows(t)
}

type shapeBudget struct {
	remaining   int
	packageOnly bool
}

func (b *shapeBudget) allows(t types.Type) bool {
	b.remaining--
	if b.remaining < 0 {
		return false
	}

	switch x := types.Unalias(t).(type) {
	case *types.Basic:
		return true
	case *types.Map:
		return b.allows(x.Key()) && b.allows(x.Elem())
	case interface{ Elem() types.Type }:
		return b.allows(x.Elem())
	case *types.Named:
		if b.packageOnly && !packageType(x) {
			return false
		}

		for arg := range x.TypeArgs().Types() {
			if !b.allows(arg) {
				return false
			}
		}

		return true
	default:
		return b.unnamed(x)
	}
}

func (b *shapeBudget) unnamed(t types.Type) bool {
	switch x := t.(type) {
	case *types.Struct:
		for field := range x.Fields() {
			if !b.allows(field.Type()) {
				return false
			}
		}

		return true
	case *types.Signature:
		return b.tuple(x.Params()) && b.tuple(x.Results())
	case *types.Interface:
		return x.Empty()
	}

	return false
}

func (b *shapeBudget) tuple(t *types.Tuple) bool {
	for v := range t.Variables() {
		if !b.allows(v.Type()) {
			return false
		}
	}

	return true
}

// The typeutil map checks Go type identity, including nested aliases
// and local declarations. Resolve copied package identities before lookup.
func (d *declarations) stateType(t types.Type) types.Type {
	raw := types.Unalias(t)
	switch x := raw.(type) {
	case *types.Pointer:
		return types.NewPointer(d.stateType(x.Elem()))
	case *types.Slice:
		return types.NewSlice(d.stateType(x.Elem()))
	case *types.Array:
		return types.NewArray(d.stateType(x.Elem()), x.Len())
	case *types.Map:
		return types.NewMap(d.stateType(x.Key()), d.stateType(x.Elem()))
	case *types.Chan:
		return types.NewChan(x.Dir(), d.stateType(x.Elem()))
	case *types.Named:
		return d.named(x)
	}

	return raw
}
func stateTypeName(t types.Type) string { return types.TypeString(types.Unalias(t), nil) }
