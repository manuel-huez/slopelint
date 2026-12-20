package flow

import (
	"cmp"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"
)

// Each bit is one possible outcome of comparing two values in a total
// order. Negation complements the set. A strict edge anywhere on a chain
// of <= edges makes the whole chain strict.
type order uint8

const (
	less order = 1 << iota
	same
	more
	anyOrder = less | same | more
)

var comparisons = map[token.Token]order{
	token.LSS: less,
	token.LEQ: less | same,
	token.EQL: same,
	token.NEQ: less | more,
	token.GEQ: more | same,
	token.GTR: more,
}

func (o order) reverse() order {
	return o&same | (o&less)*more | (o&more)/more
}

type comparison struct {
	x, y *term
	set  order
	// A tied comparison implies identical Go values only when the
	// producer kept the original value on every tie.
	exactTie bool
}

func (t *term) comparison(want bool) comparison {
	set := comparisons[t.op]
	if set == 0 {
		// A boolean variable or an opaque boolean result.
		if want {
			return comparison{x: t, set: same}
		}

		return comparison{x: t, set: less | more}
	}

	if !want {
		set ^= anyOrder
	}

	return comparison{x: t.x, y: t.y, set: set}
}

type assumption struct {
	comparison
	expr   ast.Expr
	want   bool
	caller *evidence
}

// Every term in an assumption is immutable. Clones can share the prefix
// and loop widening can keep it. Budget overflow only loses information.
type assumptions []assumption

func (a assumptions) with(next assumption) assumptions {
	if len(a) >= defaultMaxStates {
		return a
	}

	return append(slices.Clip(a), next)
}

func (a assumptions) common(b assumptions) assumptions {
	n := 0
	for n < len(a) && n < len(b) && a[n].comparison == b[n].comparison {
		n++
	}

	return a[:n]
}

func (a assumptions) decide(test comparison) (triState, *assumption) {
	possible, why := a.possible(test.x, test.y)
	if possible&test.set == 0 {
		return triFalse, why
	}

	if possible&^test.set == 0 {
		return triTrue, why
	}

	return triUnknown, nil
}

func (a assumptions) possible(x, y *term) (order, *assumption) {
	possible := constantOrder(x, y)
	if possible != anyOrder {
		return possible, nil
	}

	possible, why := a.direct(x, y)
	if y == nil || len(a) == 0 || possible == same || possible == less || possible == more {
		return possible, why
	}

	if bound, edge := a.bound(x, y); edge != nil {
		possible &= bound
		why = edge
	}

	if bound, edge := a.bound(y, x); edge != nil {
		possible &= bound.reverse()
		why = edge
	}

	return possible, why
}

// Equality permits substitution through a != edge, which by itself
// has no direction. Thus a != b and b == c imply a != c. Two != edges
// do not justify that conclusion.
type equalTerms map[*term]*term

func (eq equalTerms) root(t *term) *term {
	for eq[t] != nil {
		t = eq[t]
	}

	return t
}

func (a assumptions) direct(x, y *term) (order, *assumption) {
	eq := make(equalTerms)

	for _, f := range a {
		if f.set == same && f.y != nil {
			left, right := eq.root(f.x), eq.root(f.y)
			if left != right {
				eq[left] = right
			}
		}
	}

	x, y = eq.root(x), eq.root(y)
	possible := anyOrder

	var why *assumption

	for i := range a {
		f := &a[i]

		left, right := eq.root(f.x), eq.root(f.y)
		switch {
		case x == left && y == right:
			possible &= f.set
		case x == right && y == left:
			possible &= f.set.reverse()
		default:
			continue
		}

		why = f
	}

	return possible, why
}

func constantOrder(x, y *term) order {
	if x == y {
		return same
	}

	if y == nil {
		return anyOrder
	}

	return scalarOrder(x.scalar, y.scalar)
}

func scalarOrder(x, y Scalar) order {
	if x.Kind != y.Kind {
		return anyOrder
	}

	if x.Kind == ScalarString {
		return fromCompare(strings.Compare(x.Text, y.Text))
	}

	left, ok := scalarIntValue(x)

	right, okRight := scalarIntValue(y)
	if !ok || !okRight {
		return anyOrder
	}

	return fromCompare(cmp.Compare(left, right))
}

func fromCompare(n int) order {
	if n < 0 {
		return less
	}

	if n > 0 {
		return more
	}

	return same
}

func (f comparison) successor(x *term) (*term, bool) {
	// Constants also connect edges, for example 1 < 10 in 1 < 10 < n.
	if f.set&more == 0 {
		if start := constantOrder(x, f.x); start == same || start == less {
			return f.y, start == less || f.set == less
		}
	}

	if f.set&less == 0 {
		if start := constantOrder(x, f.y); start == same || start == less {
			return f.x, start == less || f.set == more
		}
	}

	return nil, false
}

// bound follows only nondecreasing edges. Each node is visited at most
// twice, once for a weak bound and once for a strict one.
func (a assumptions) bound(x, y *term) (order, *assumption) {
	strict := map[*term]bool{x: false}
	queue := []*term{x}

	var weak *assumption

	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]

		for i := range a {
			next, step := a[i].successor(at)
			if next == nil {
				continue
			}

			stronger := strict[at] || step
			if prev, seen := strict[next]; seen && (prev || !stronger) {
				continue
			}

			if end := constantOrder(next, y); end == less || end == same {
				if stronger || end == less {
					return less, &a[i]
				}

				weak = &a[i]
			}

			strict[next] = stronger
			queue = append(queue, next)
		}
	}

	return less | same, weak
}

func (c conditionEval) orderTruth(st state, expr ast.Expr) (triState, *evidence) {
	var (
		truth triState
		why   *assumption
	)

	if test := c.q.stableValue(expr); test != nil {
		truth, why = st.order.truth(test)
	}

	if truth == triUnknown {
		truth, why = c.compareInputs(st, expr)
	}

	if why == nil {
		return truth, nil
	}

	if why.expr == nil {
		return truth, why.caller
	}

	return truth, &evidence{
		pos:  why.expr.Pos(),
		text: c.q.render(why.expr) + " is " + strconv.FormatBool(why.want),
	}
}

// A caller bound names the value on entry. Only read it through a live
// fact, never through the expression cache shared by all paths.
func (c conditionEval) compareInputs(st state, expr ast.Expr) (triState, *assumption) {
	// Caller bounds precede all assumptions from local conditions.
	if len(st.order) == 0 || st.order[0].caller == nil || len(st.facts) == 0 {
		return triUnknown, nil
	}

	e, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || comparisons[e.Op] == 0 {
		return triUnknown, nil
	}

	x, changedX := c.inputOperand(st, e.X)

	y, changedY := c.inputOperand(st, e.Y)
	if x == nil || y == nil || !changedX && !changedY {
		return triUnknown, nil
	}

	return st.order.decide(comparison{x: x, y: y, set: comparisons[e.Op]})
}

func (c conditionEval) inputOperand(st state, expr ast.Expr) (*term, bool) {
	if !orderedBasic(c.q.info.TypeOf(expr)) {
		return nil, false
	}

	stable := c.q.stableValue(expr)

	if sym, ok := c.q.symbolOf(expr); ok && !c.q.indirectTarget(expr) {
		if input := st.facts[sym.key].input; input != nil {
			return input, input != stable
		}
	}

	return stable, false
}

func (a assumptions) truth(test *term) (triState, *assumption) {
	if test.scalar.Kind == ScalarBool {
		return boolTextTruth(test.scalar.Text), nil
	}

	if test.op == token.NOT {
		value, why := a.truth(test.x)
		return invert(value), why
	}

	if test.op != token.LAND && test.op != token.LOR {
		return a.decide(test.comparison(true))
	}

	decisive := triFalse
	if test.op == token.LOR {
		decisive = triTrue
	}

	left, because := a.truth(test.x)
	if left == decisive {
		return left, because
	}

	right, why := a.truth(test.y)
	if right == decisive || left == right {
		return right, why
	}

	return triUnknown, nil
}

func invert(t triState) triState {
	if t == triTrue {
		return triFalse
	}

	if t == triFalse {
		return triTrue
	}

	return triUnknown
}

// split follows each operand once. Expanding one helper cannot create more
// live alternatives at a join than the enclosing function can.
func (b stateBudget) split(states []state, test *term, src assumption) (yes, no []state) {
	if len(states) == 0 {
		return nil, nil
	}

	if test.op == token.NOT {
		yes, no = b.split(states, test.x, src)
		return no, yes
	}

	if test.op == token.LAND {
		left, out := b.split(states, test.x, src)
		yes, no = b.split(left, test.y, src)

		return yes, b.normalize(append(out, no...))
	}

	if test.op == token.LOR {
		out, left := b.split(states, test.x, src)
		yes, no = b.split(left, test.y, src)

		return b.normalize(append(out, yes...)), no
	}

	for _, st := range states {
		truth, _ := st.order.truth(test)
		switch truth {
		case triTrue:
			yes = append(yes, st)
		case triFalse:
			no = append(no, st)
		case triUnknown:
			taken := st
			src.comparison = test.comparison(true)
			taken.order = st.order.with(src)
			yes = append(yes, taken)
			src.comparison = test.comparison(false)
			st.order = st.order.with(src)
			no = append(no, st)
		}
	}

	return yes, no
}

func (a assumptions) exactOnTie(x, y *term) bool {
	for _, f := range a {
		if f.exactTie && ((f.x == x && f.y == y) || (f.x == y && f.y == x)) {
			return true
		}
	}

	return false
}
