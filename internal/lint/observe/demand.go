package observe

import (
	"cmp"
	"fmt"
	"go/constant"
	"go/token"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
)

// A demand describes one side of a check given the value on the other
// side. It is never an assumption about the call or the edited program.
type demand struct {
	subject  ssa.Value
	op       token.Token
	bound    fact
	query    string
	argument string
}

func compareFacts(op token.Token, a, b fact) fact {
	if a.IsNil() || b.IsNil() {
		return nilComparison(op, a, b)
	}

	if a.Value == nil || b.Value == nil || a.Value.Kind() != b.Value.Kind() {
		return fact{}
	}

	return truth(constant.Compare(a.Value, op, b.Value))
}

// A table often compares (err == nil) with a boolean column.
// Preserve the column's polarity while locating the underlying result.
func (edge redirect) expected(values map[ssa.Value]fact) demand {
	subject, pass := edge.branch.Cond, edge.take
	for range maxOperands {
		switch x := subject.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				subject, pass = x.X, !pass
				continue
			}
		case *ssa.BinOp:
			d := comparisonDemand(x, values, pass)

			want, known := d.bound.boolean()
			if !known {
				return d
			}

			subject, pass = d.subject, want != (d.op == token.NEQ)

			continue
		}

		d := demand{subject: subject, op: token.EQL, bound: truth(pass)}
		if call, ok := subject.(*ssa.Call); ok {
			d.stringTest(call, values)
		}

		return d
	}

	return demand{}
}

func comparisonDemand(b *ssa.BinOp, values map[ssa.Value]fact, pass bool) demand {
	if !comparisonOp(b.Op) {
		return demand{}
	}

	op := b.Op
	if !pass {
		op = complement[op]
	}

	left, right := b.X, b.Y
	if _, literal := left.(*ssa.Const); literal || !exactBound(values[right]) {
		left, right = right, left
		op = astutil.ReverseOrderedOp(op)
	}

	bound := values[right]
	if !exactBound(bound) {
		return demand{}
	}

	d := demand{subject: left, op: op, bound: bound}
	if call, ok := left.(*ssa.Call); ok {
		if x := lengthOperand(call); x != nil {
			d.query = lengthBuiltin
			d.subject = x
		}
	}

	return d
}

func exactBound(x fact) bool { return x.IsNil() || x.Value != nil }

// Compare two requirements on the same immutable observation. Equality
// fixes the value. Otherwise two intervals conflict if they are disjoint.
func (d demand) conflicts(other demand) bool {
	if d.subject != other.subject || d.query != other.query || d.argument != other.argument {
		return false
	}

	if d.op == token.EQL {
		d, other = other, d
	}

	if other.op == token.EQL {
		ok, known := compareFacts(d.op, other.bound, d.bound).boolean()
		return known && !ok
	}

	return d.above(other) || other.above(d)
}

func (d demand) above(upper demand) bool {
	if d.op != token.GEQ && d.op != token.GTR || upper.op != token.LEQ && upper.op != token.LSS {
		return false
	}

	op := token.GEQ
	if d.op == token.GEQ && upper.op == token.LEQ {
		op = token.GTR
	}

	separate, _ := compareFacts(op, d.bound, upper.bound).boolean()

	return separate
}

func (d *demand) stringTest(call *ssa.Call, values map[ssa.Value]fact) {
	fn := staticFunc(call)
	if op, _ := stringFunction(fn); op == nil || len(call.Call.Args) != 2 {
		return
	}

	switch fn.Name() {
	case "HasPrefix", "HasSuffix", "Contains", "ContainsAny", "EqualFold":
		if arg, ok := values[call.Call.Args[1]].text(); ok {
			d.query = fn.Name()
			d.argument = arg
			d.subject = call.Call.Args[0]
		}
	}
}

func (d demand) want() string {
	expression := observedValue

	switch d.query {
	case "":
	case lengthBuiltin:
		expression = "len(value)"
	default:
		expression = fmt.Sprintf("strings.%s(value, %s)", d.query, textFact(d.argument).Text())
	}

	return expression + " " + d.op.String() + " " + d.bound.Text()
}

func (d demand) accepts(x fact) (bool, bool) {
	switch d.query {
	case "":
	case lengthBuiltin:
		x = x.size()
	default:
		text, ok := x.text()
		if !ok {
			return false, false
		}

		op := stringQueries[d.query]
		if op == nil {
			op = stringOperations[d.query]
		}

		x = op(text, d.argument, 0)
	}

	return compareFacts(d.op, x, d.bound).boolean()
}

// Two return values may disagree but satisfy the same check. Push the
// check into the supplying call and combine verdicts instead of values.
// Keep it separate from the facts about the call's actual results.
type resultCheckPath struct {
	demand demand
	path   []int
}

func (p bindings) project(v ssa.Value, q resultCheckPath) fact {
	origin, path := p.memory().supplier(v, q.path, p.returns.limit)

	q.path = path
	if param, ok := origin.(*ssa.Parameter); ok && p.argument != nil {
		return p.argument(param, q)
	}

	call, slot := ResultCallSlot(origin)
	if call == nil {
		return fact{}
	}

	return p.directResult(origin, call, slot, &q)
}

func evaluateDemand(p bindings, d demand) (bool, bool) {
	if d.subject == nil || d.bound.IsNil() {
		return false, false
	}

	if _, boolean := d.bound.boolean(); boolean && d.query == "" {
		return false, false
	}

	return p.project(d.subject, resultCheckPath{demand: d}).boolean()
}

// Resolve the supplying call through direct test helpers and copied
// records. No address, input constraint or equality escapes the call.
func (p storage) supplier(
	v ssa.Value,
	path []int,
	limit int,
) (ssa.Value, []int) {
	for range limit {
		switch x := v.(type) {
		case *ssa.Field:
			path = append([]int{x.Field}, path...)
			v = x.X
		case *ssa.Index:
			i, ok := p.arrayIndex(x)
			if !ok {
				return nil, nil
			}

			path = append([]int{i}, path...)
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil, nil
			}

			v, path = p.loadOrigin(x, path)
		default:
			if !p.stablePath(v, path) {
				return nil, nil
			}

			return v, path
		}
	}

	return nil, nil
}

func (frame invocation) argument(param *ssa.Parameter) ssa.Value {
	i := slices.Index(frame.fn.Params, param)
	if i < 0 || i >= len(frame.site.Call.Call.Args) {
		return nil
	}

	return frame.site.Call.Call.Args[i]
}

func (q assertionQuery) returnedBy(v ssa.Value) returnSlot {
	call, slot := ResultCallSlot(v)
	if call == nil {
		return returnSlot{}
	}

	f := q.resolve(call)
	if f == nil || slot >= f.Signature.Results().Len() {
		return returnSlot{}
	}

	return returnSlot{fn: f, slot: slot}
}

type exitsTo uint8

const (
	accepts exitsTo = 1 << iota
	rejects
	uncertain
)

// Classify the normal returns of the original program, then propagate
// the union backwards over every successor, including loop backedges.
// A missing, conflicting or unknown exit cannot exclude an edge.
func returnPaths(d demand, key returnSlot, path []int) ([]exitsTo, ssa.Value) {
	p := newBindings(nil)
	states := make([]exitsTo, len(key.fn.Blocks))

	var (
		work   []*ssa.BasicBlock
		source ssa.Value
	)

	for _, b := range key.fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}

		v := ret.Results[key.slot]
		if len(work) == 0 {
			source = v
		} else if source != v {
			source = nil
		}

		good, known := d.accepts(p.atReturn(ret, key.slot).selectPath(v.Type(), path))
		switch {
		case !known:
			states[b.Index] = uncertain
		case good:
			states[b.Index] = accepts
		default:
			states[b.Index] = rejects
		}

		work = append(work, b)
	}

	for len(work) > 0 {
		b := work[0]
		work = work[1:]

		for _, pred := range b.Preds {
			if states[b.Index]&^states[pred.Index] != 0 {
				states[pred.Index] |= states[b.Index]
				work = append(work, pred)
			}
		}
	}

	return states, source
}

func excludedEdge(b *ssa.BasicBlock, states []exitsTo) (redirect, bool) {
	branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return redirect{}, false
	}

	yes, no := states[b.Succs[0].Index], states[b.Succs[1].Index]
	if yes == 0 || no == 0 || (yes == rejects) == (no == rejects) {
		return redirect{}, false
	}

	return redirect{branch, yes == rejects}, true
}

// Only follow a wrapper further if all its normal returns supply the
// very same SSA value. A requirement for one path cannot constrain a
// call that reaches another return or whose result may be overwritten.
func (q assertionQuery) traceDemand(d demand, via []invocation) []redirect {
	p := newBindings(nil).memory()
	p.resolve = q.resolve

	v, path := p.supplier(d.subject, nil, q.limit)
	for _, frame := range via {
		param, ok := v.(*ssa.Parameter)
		if !ok {
			break
		}

		v, path = p.supplier(frame.argument(param), path, q.limit)
	}

	var out []redirect

	left := instructionBudget

	for range q.limit {
		key := q.returnedBy(v)
		if key.fn == nil || left < len(key.fn.Blocks) {
			break
		}

		left -= len(key.fn.Blocks)

		states, source := returnPaths(d, key, path)
		for _, b := range key.fn.Blocks {
			if edge, ok := excludedEdge(b, states); ok && q.edits[edge.branch] != nil {
				out = append(out, edge)
			}
		}

		if source == nil {
			break
		}

		v, path = p.supplier(source, path, q.limit)
	}

	return out
}

func (c predicate) baseline(value, known bool) string {
	if !known {
		return unprovedPass
	}

	if value == c.rejects {
		return originalFail
	}

	return originalPass
}

func (q assertionQuery) requirement(
	c predicate,
	root *ssa.Function,
	via []invocation,
	d demand,
	baseline string,
) []redirect {
	edges := q.traceDemand(d, via)
	if q.report == nil {
		return edges
	}

	req := Requirement{
		Baseline:  baseline,
		TestCheck: c.invocation(root, via),
		Predicate: c.position(),
		Want:      d.want(),
	}

	for _, edge := range edges {
		change := q.edits[edge.branch].selectEdge(edge.take)
		req.Excludes = append(req.Excludes, change.Redirect)
	}

	q.report.Requirements = append(q.report.Requirements, req)

	return edges
}

func (c predicate) position() string {
	pos := c.branch.Cond.Pos()
	if !pos.IsValid() {
		pos = c.failure
	}

	return c.files.PositionFor(pos, false).String()
}

func compareRequirements(a, b Requirement) int {
	return cmp.Or(
		compareInvocations(a.TestCheck, b.TestCheck),
		strings.Compare(a.Predicate, b.Predicate),
		strings.Compare(a.Want, b.Want),
	)
}

// A condition on a single result can rule out whole return tuples.
// Only use evidence from this invocation, and only on a path that
// had to take the corresponding edge to reach the consumer.
type tupleGuard struct {
	branch *ssa.If
	part   *ssa.Extract
	want   fact
}

func (edge redirect) tupleGuard() *tupleGuard {
	cond := edge.branch.Cond

	part, ok := cond.(*ssa.Extract)
	if cmp, binary := cond.(*ssa.BinOp); binary {
		part, ok = cmp.X.(*ssa.Extract)
		if !ok {
			part, ok = cmp.Y.(*ssa.Extract)
		}
	}

	if !ok {
		return nil
	}

	if _, call := part.Tuple.(*ssa.Call); !call {
		return nil
	}

	want := guardValue(cond, part, edge.take)
	if !want.known() {
		return nil
	}

	return &tupleGuard{edge.branch, part, want}
}

func (guard *tupleGuard) possible(value fact) bool {
	if guard.want.NonNil {
		return !value.IsNil()
	}

	same, known := compareFacts(token.EQL, guard.want, value).boolean()

	return !known || same
}

// A failure that returns to the test (for example t.Error) is not
// sufficient. Require a dominating edge or an unconditional stop on
// the other successor. The check itself may be inside the stop block.
func (stops testStops) guards(at *ssa.BasicBlock) map[*ssa.Call]*tupleGuard {
	var out map[*ssa.Call]*tupleGuard

	for child := at; child.Idom() != nil; child = child.Idom() {
		block := child.Idom()

		b, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok || block.Succs[0] == block.Succs[1] {
			continue
		}

		for i, succ := range block.Succs {
			other := block.Succs[1-i]
			if (child != succ || len(child.Preds) != 1) && (other == at || stops[other] == nil) {
				continue
			}

			guard := (redirect{b, i == 0}).tupleGuard()
			if guard == nil {
				continue
			}

			if out == nil {
				out = make(map[*ssa.Call]*tupleGuard)
			}

			call := guard.part.Tuple.(*ssa.Call)
			if out[call] == nil {
				out[call] = guard
			}
		}
	}

	return out
}
