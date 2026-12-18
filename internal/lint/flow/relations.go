package flow

import (
	"go/ast"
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
			fields = append(fields, fieldFact{field: name, value: f.notValue(value)})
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

// A bound relates two arguments, or direct fields of their value copies.
// No package-specific object or path state crosses the call boundary.
type argumentRef struct {
	index int
	field string
}

type argumentBound struct {
	field           string
	other           argumentRef
	set             order
	clock, exactTie bool
}

func commonBounds(left, right []argumentBound) []argumentBound {
	var out []argumentBound

	for _, a := range left {
		for _, b := range right {
			if a.field != b.field || a.other != b.other || a.clock != b.clock {
				continue
			}

			if a.set|b.set != anyOrder {
				a.set |= b.set
				a.exactTie = a.exactTie && b.exactTie
				out = append(out, a)
			}

			break
		}
	}

	return out
}

type argumentValues map[*term]argumentRef

func (args argumentValues) ref(x *term) (argumentRef, bool) {
	ref, found := args[x]
	if !found && x.op == token.PERIOD {
		ref, found = args[x.x]
		found = found && ref.field == ""
		ref.field = x.field
	}

	return ref, found
}

func (c *callerFacts) relateArguments(
	st state,
	args []ast.Expr,
	sig *types.Signature,
	facts []paramFact,
) {
	if len(args) > defaultMaxStates {
		return
	}

	values := make(argumentValues)

	var choices []*term

	for i, arg := range args {
		typ := sig.Params().At(i).Type()
		if !c.q.preservesValue(typ, arg) {
			continue
		}

		x := c.q.stableValue(arg)
		if x == nil {
			continue
		}

		if x.scalar.Kind != ScalarInvalid {
			v := x.scalar
			facts[i].value = &v

			continue
		}

		values[x] = argumentRef{index: i}

		if x.op == token.IF {
			choices = append(choices, x)
			continue
		}

		if x.op == token.LBRACE {
			choices = values.returnedFields(i, x, &facts[i], choices)
		}
	}

	if len(values) == 0 {
		return
	}

	for _, f := range st.order {
		values.transfer(f.comparison, facts)
	}

	for _, x := range choices {
		c.transferChoice(st, x, values, facts)
	}
}

func (args argumentValues) returnedFields(
	i int,
	x *term,
	fact *paramFact,
	choices []*term,
) []*term {
	for field := x; field.x != nil; field = field.y {
		if val := field.x.scalar; val.Kind != ScalarInvalid {
			fact.fields = append(
				fact.fields,
				fieldFact{field: field.field, value: val, equal: true},
			)
		} else if field.x.op == token.IF {
			args[field.x] = argumentRef{index: i, field: field.field}
			choices = append(choices, field.x)
		}
	}

	return choices
}

func (args argumentValues) transfer(cmp comparison, facts []paramFact) {
	x, y := cmp.x, cmp.y
	if y == nil {
		return
	}

	clock := x.wall || y.wall
	if x.field == clockReading && y.field == clockReading {
		x, y, clock = x.x, y.x, true
	}

	left, ok := args.ref(x)

	right, found := args.ref(y)
	if ok && found && left != right {
		facts[left.index].addBound(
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
func (p *callerFacts) transferChoice(st state, x *term, args argumentValues, facts []paramFact) {
	left := args[x]

	var taken, skipped []state

	yes, no := x.y.x, x.y.y
	for _, keep := range []*term{no, yes} {
		right, found := args.ref(keep)
		if !found || right == left {
			continue
		}

		if taken == nil && skipped == nil {
			taken, skipped = p.budget.split([]state{st}, x.x, assumption{})
		}

		other, paths := yes, taken
		if keep == yes {
			other, paths = no, skipped
		}

		set, clock := p.replacementOrder(paths, other, keep)
		if set|same != anyOrder {
			facts[left.index].addBound(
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
	sig *types.Signature,
	index int,
	b argumentBound,
) (comparison, string, bool) {
	x, left := p.parameterValue(sig.Params().At(index), b.field)

	y, right := p.parameterValue(sig.Params().At(b.other.index), b.other.field)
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

func (p *pureValues) parameterValue(v *types.Var, field string) (*term, string) {
	if p.written[v] || v.Name() == "" || v.Name() == "_" {
		return nil, ""
	}

	x := p.intern(termKey{op: token.IDENT, obj: v})
	if field == "" {
		return x, v.Name()
	}

	return p.intern(termKey{op: token.PERIOD, field: field, x: x}), v.Name() + "." + field
}
