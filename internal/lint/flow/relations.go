package flow

import (
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// A forwarded value may already carry scalar facts from the caller.
func copiedFields(st state, sym symbol, fields []fieldFact) []fieldFact {
	for key, f := range st.facts {
		name, ok := strings.CutPrefix(key, sym.key+"|")
		if !ok || strings.Contains(name, "|") {
			continue
		}

		if f.exact != nil {
			fields = append(fields, fieldFact{field: name, value: f.exact.value, equal: true})
		}

		for value := range f.not {
			fields = append(fields, fieldFact{field: name, value: value})
		}
	}

	slices.SortFunc(fields, func(a, b fieldFact) int {
		if a.field != b.field {
			return strings.Compare(a.field, b.field)
		}

		return strings.Compare(a.value.key(), b.value.key())
	})

	return slices.Compact(fields)
}

type fieldFact struct {
	field string
	value Scalar
	equal bool
}

// A direct field of an unmodified struct is copied along with the argument.
// The same is not true of a field reached through a pointer.
func (a assumptions) fieldFacts(base *term) []fieldFact {
	var out []fieldFact

	for _, f := range a {
		if f.set != same && f.set != less|more {
			continue
		}

		x, y := f.x, f.y
		if x.scalar.Kind != ScalarInvalid && y != nil {
			x, y = y, x
		}

		if x.op != token.PERIOD || x.x != base {
			continue
		}

		value := Scalar{Kind: ScalarBool, Text: boolTrueText}
		if y != nil {
			value = y.scalar
		}

		if value.Kind != ScalarInvalid {
			out = append(
				out,
				fieldFact{field: x.field, value: value, equal: f.set == same},
			)
		}
	}

	return out
}

// A bound compares an argument or one of its fields to another input
// or a literal. No type objects or path state cross the call boundary.
type argumentRef struct {
	index    int
	field    string
	constant Scalar
}

type argumentBound struct {
	field           string
	other           argumentRef
	set             order
	clock, exactTie bool
}

func (f paramFact) orderedBounds() []argumentBound {
	if f.value != nil && (f.value.Kind == ScalarInt || f.value.Kind == ScalarString) {
		return []argumentBound{{other: argumentRef{constant: *f.value}, set: same}}
	}

	return f.bounds
}

func (f *paramFact) commonBounds(left, right []argumentBound) {
	for _, a := range left {
		for _, b := range right {
			if a.field != b.field || a.clock != b.clock {
				continue
			}

			if a.other != b.other {
				f.commonLimits(a, b)
				continue
			}

			merged := a
			merged.set |= b.set

			merged.exactTie = a.exactTie && b.exactTie
			if merged.set != anyOrder {
				f.addBound(merged)
			}
		}
	}
}

// Different callers can still agree on a range. For example, 4 and 20
// give [4,20]. If one comparison is strict at the outer limit, it stays
// strict because the other limit is farther inside the interval.
func (f *paramFact) commonLimits(a, b argumentBound) {
	switch scalarOrder(a.other.constant, b.other.constant) {
	case less:
	case more:
		a, b = b, a
	case same, anyOrder:
		return
	}

	possible := a.set | b.set
	if possible&less == 0 {
		a.set |= more
		f.addBound(a)
	}

	if possible&more == 0 {
		b.set |= less
		f.addBound(b)
	}
}

type argumentValues struct {
	facts   []paramFact
	refs    map[*term]argumentRef
	choices []*term
}

func (args *argumentValues) ref(x *term) (argumentRef, bool) {
	if x.scalar.Kind == ScalarInt || x.scalar.Kind == ScalarString {
		return argumentRef{constant: x.scalar}, true
	}

	ref, found := args.refs[x]
	if !found && x.op == token.PERIOD {
		ref, found = args.refs[x.x]
		found = found && ref.field == ""
		ref.field = x.field
	}

	return ref, found
}

func (args *argumentValues) collect(p *pureValues, i int, typ types.Type, x *term) {
	fact := &args.facts[i]

	if x.scalar.Kind != ScalarInvalid {
		v := x.scalar
		fact.value = &v

		return
	}

	if args.refs == nil {
		args.refs = make(map[*term]argumentRef)
	}

	args.refs[x] = argumentRef{index: i}

	if x.op == token.IF {
		args.choices = append(args.choices, x)
	}

	if x.op == token.LBRACE {
		// In a keyed struct literal, every omitted field is zero.
		// Only copy direct fields of a bounded, by-value struct.
		fields, ok := typ.Underlying().(*types.Struct)
		if !ok || fields.NumFields() > defaultMaxStates {
			return
		}

		for field := range fields.Fields() {
			if field.Name() == "_" {
				continue
			}

			val := p.field(x, field.Name(), field.Type())
			switch {
			case val == nil:
			case val.scalar.Kind != ScalarInvalid:
				fact.fields = append(
					fact.fields,
					fieldFact{field: field.Name(), value: val.scalar, equal: true},
				)
			case val.op == token.IF:
				args.refs[val] = argumentRef{index: i, field: field.Name()}
				args.choices = append(args.choices, val)
			}
		}
	}
}

// A comparison can name any argument, including a later one. Resolve
// the references only after collecting the entire call.
func (c *callerFacts) propagateArguments(st *state, args *argumentValues) {
	if st == nil || len(args.refs) == 0 {
		return
	}

	for _, fact := range st.order {
		args.transfer(fact.comparison)
	}

	for _, x := range args.choices {
		c.transferChoice(*st, x, args)
	}
}

func (args *argumentValues) transfer(cmp comparison) {
	x, y := cmp.x, cmp.y
	if y == nil {
		return
	}

	clock := x.wall || y.wall
	if x.field == clockReading && y.field == clockReading {
		x, y, clock = x.x, y.x, true
	}

	if x.scalar.Kind != ScalarInvalid {
		x, y = y, x
		cmp.set = cmp.set.reverse()
	}

	left, ok := args.ref(x)

	right, found := args.ref(y)
	if ok && found && left.constant.Kind == ScalarInvalid && left != right {
		args.facts[left.index].addBound(
			argumentBound{
				field:    left.field,
				other:    right,
				set:      cmp.set,
				clock:    clock,
				exactTie: cmp.exactTie,
			},
		)
	}
}

func (f *paramFact) addBound(bound argumentBound) {
	if len(f.bounds) < defaultMaxStates && !slices.Contains(f.bounds, bound) {
		f.bounds = append(f.bounds, bound)
	}
}

// A selected value is either the original argument or the replacement.
// Keep the union of possible comparisons on the replacement paths and
// equality on the copy path. For clocks, a tie proves identity only if
// every replacement was strictly earlier or strictly later.
func (p *callerFacts) transferChoice(st state, x *term, args *argumentValues) {
	left := args.refs[x]

	var taken, skipped []state

	yes, no := x.y.x, x.y.y
	for _, keep := range []*term{no, yes} {
		right, found := args.ref(keep)
		if !found || right == left {
			continue
		}

		if taken == nil && skipped == nil {
			taken, skipped = p.calls.budget.split([]state{st}, x.x, assumption{})
		}

		other, paths := yes, taken
		if keep == yes {
			other, paths = no, skipped
		}

		set, clock := p.replacementOrder(paths, other, keep)
		if set|same != anyOrder {
			args.facts[left.index].addBound(
				argumentBound{
					field:    left.field,
					other:    right,
					set:      set | same,
					clock:    clock,
					exactTie: clock && !keep.variableLocation && set&same == 0,
				},
			)
		}
	}
}

func (p *pureValues) replacementOrder(paths []state, other, keep *term) (order, bool) {
	set := comparisonUnion(paths, other, keep)

	clock := other.wall || keep.wall
	if set != anyOrder || clock {
		return set, clock
	}

	a, b := p.clockPair(other, keep)

	return comparisonUnion(paths, a, b), true
}

func comparisonUnion(states []state, x, y *term) order {
	var set order

	for _, st := range states {
		possible, _ := st.order.possible(x, y)

		set |= possible
		if set == anyOrder {
			break
		}
	}

	return set
}

func (p *pureValues) bindBound(
	st *state,
	sig *types.Signature,
	param *types.Var,
	b argumentBound,
) (comparison, string, bool) {
	x, left := p.parameterValue(st, param, b.field)

	y, right := p.boundValue(st, sig, b.other)
	if x == nil || y == nil {
		return comparison{}, "", false
	}

	if b.clock {
		x, y = p.clockPair(x, y)
	}

	for op, set := range comparisons {
		if set == b.set {
			text := left + " " + op.String() + " " + right
			if b.exactTie {
				text += " (original value on ties)"
			}

			return comparison{x: x, y: y, set: set, exactTie: b.exactTie}, text, true
		}
	}

	return comparison{}, "", false
}

func (p *pureValues) boundValue(st *state, sig *types.Signature, ref argumentRef) (*term, string) {
	if ref.constant.Kind != ScalarInvalid {
		return p.literal(ref.constant), ref.constant.String()
	}

	return p.parameterValue(st, callParameter(sig, ref.index), ref.field)
}

func (p *pureValues) parameterValue(st *state, v *types.Var, field string) (*term, string) {
	if v.Name() == "" || v.Name() == "_" {
		return nil, ""
	}

	x := p.intern(termKey{op: token.IDENT, obj: v})
	sym := symbolForObject(v)

	if field != "" {
		var ok bool
		if sym, ok = parameterField(v, sym, field); !ok {
			return nil, ""
		}

		x = p.intern(termKey{op: token.PERIOD, field: field, x: x})
	}

	if !orderedBasic(sym.typ) {
		if p.written[v] {
			return nil, ""
		}

		return x, sym.name
	}

	// Even an unchanged parameter can initialize a mutable local.
	f := st.facts[sym.key]
	f.input = x
	st.facts[sym.key] = f

	return x, sym.name
}
