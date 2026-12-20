package design

import (
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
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

	if astutil.StateShape(t, true) {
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

func stateTypeName(t types.Type) string { return types.TypeString(types.Unalias(t), nil) }
