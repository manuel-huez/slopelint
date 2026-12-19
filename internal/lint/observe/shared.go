package observe

import (
	"go/types"
	"slices"
)

// Shared describes immutable properties of an argument passed by value.
type Shared struct {
	Input
	NonEmpty bool
	Fields   []Field
}

type Field struct {
	Name  string
	Value Input
}

// A disconnected helper, or a call in an excluded block, does not cover
// a branch. It still counts for guards claiming to hold at every call.
// Withhold such claims down the affected chain of forwarding functions.
func (s suite) requireAllSites(ordered []*routine) {
	for _, r := range ordered {
		for i := range r.Calls {
			if !r.Calls[i].observed {
				s.markPartial(r)
				break
			}
		}
	}
}

func (s suite) markPartial(r *routine) {
	if r.partial {
		return
	}

	r.partial = true
	for _, p := range []*paths{&r.production, &r.tests} {
		for _, edge := range p.next {
			s.markPartial(s[edge.target.Function])
		}
	}
}

// Supplement syntax-based guard checks with facts that survive every
// reachable call in both graphs. Retain the original examples separately.
func (r *routine) shareInputs(fixed Arguments) {
	if r.Callers == nil || r.partial || r.production.open || r.tests.open ||
		len(r.production.inputs) == 0 {
		return
	}

	common := r.sharedArguments(fixed)
	if common != nil {
		obj := r.Function.Object().(*types.Func)
		calls := r.Callers[obj]
		calls.Shared = common
		r.Callers[obj] = calls
	}
}

func (r *routine) sharedArguments(fixed Arguments) []Shared {
	inputs := slices.Concat(r.production.inputs, r.tests.inputs)
	params := r.Function.Params

	var common []Shared

	for i, param := range params {
		// SSA puts the receiver first. The guard walker appends it last.
		slot := i
		if r.Function.Signature.Recv() != nil {
			slot = (i + len(params) - 1) % len(params)
		}

		obj, _ := param.Object().(*types.Var)
		if _, ok := fixed.Fixed(obj); ok {
			continue
		}

		v := sharedInput(param.Type(), i, inputs)
		if !v.scalar() && !v.NonEmpty && len(v.Fields) == 0 {
			continue
		}

		if common == nil {
			common = make([]Shared, len(params))
		}

		common[slot] = v
	}

	return common
}

func sharedInput(t types.Type, slot int, inputs []*sample) Shared {
	v, others := inputs[0].args[slot], inputs[1:]
	out := Shared{Input: v.Input, NonEmpty: v.length > 1}

	for _, in := range others {
		arg := in.args[slot]
		out.restrict(arg.Input)
		out.NonEmpty = out.NonEmpty && arg.length > 1
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok || !v.known() {
		return out
	}

	for i := range st.NumFields() {
		field := st.Field(i)
		if field.Name() == "_" {
			continue
		}

		candidate := v.field(i, field.Type()).Input
		for _, in := range others {
			if !candidate.scalar() {
				break
			}

			candidate.restrict(in.args[slot].field(i, field.Type()).Input)
		}

		if candidate.scalar() {
			out.Fields = append(out.Fields, Field{field.Name(), candidate})
		}
	}

	return out
}

func (x Input) scalar() bool { return x.NonNil || x.IsNil() || x.Value != nil }

func (x *Input) restrict(v Input) {
	if x.literal != v.literal {
		x.literal = ""
		x.Value = nil
	}

	x.NonNil = x.NonNil && v.NonNil
}
