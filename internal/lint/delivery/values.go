package delivery

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"strconv"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
)

func (q demand) from(v ssa.Value, at ssa.Instruction) demand {
	q.value, q.at = v, at
	return q
}

func (s *stream) visit(q demand) {
	if s.shared(q) {
		return
	}

	switch x := q.value.(type) {
	case *ssa.MakeInterface:
		s.box(q, x)
	case *ssa.Const:
		s.zero(q)
	case *ssa.Parameter:
		s.parameter(q, x)
	case *ssa.FreeVar:
		s.capture(q, x)
	case *ssa.Phi:
		s.incomingValues(q, x)
	case *ssa.ChangeInterface:
		s.follow(q.from(x.X, x))
	case *ssa.ChangeType:
		s.follow(q.from(x.X, x))
	case *ssa.Call:
		s.call(q, x, 0)
	case *ssa.Extract:
		s.extract(q, x)
	default:
		s.load(q)
	}
}

func (s *stream) incomingValues(q demand, x *ssa.Phi) {
	// A back edge can carry an older result of the same call instruction.
	// Its status need not match the current iteration's other tuple slot.
	q.filter.status, q.filter.ok = nil, nil

	for i, v := range x.Edges {
		block := x.Block().Preds[i]
		if possibleEdge(block, x.Block()) {
			s.follow(q.from(v, block.Instrs[len(block.Instrs)-1]))
		}
	}
}

func (s *stream) box(q demand, x *ssa.MakeInterface) {
	t := types.Unalias(x.X.Type())
	if q.path != nil || types.IsInterface(t) || !astutil.StateShape(t, true) {
		s.unknown(q, "unresolved interface conversion")
		return
	}

	s.accept(arrival{typ: t, at: q.at, test: q.in.test})
}

// A zero struct contains a nil interface. A nil slice has no elements,
// and a nil pointer cannot produce a normal dereference.
func (s *stream) zero(q demand) {
	t := q.value.Type()
	for p := q.path; p != nil; p = p.rest {
		if p == q.filter.subject && q.filter.fieldPositive && q.filter.field != nil {
			// A required true or non-nil sibling excludes an all-zero record.
			return
		}

		switch v := t.Underlying().(type) {
		case *types.Struct:
			if p.part < 0 || p.part >= v.NumFields() {
				s.unknown(q, "invalid field projection")
				return
			}

			t = v.Field(p.part).Type()
		case *types.Array:
			t = v.Elem()
		case *types.Slice, *types.Pointer, *types.Chan:
			return
		default:
			s.unknown(q, "unknown zero value")
			return
		}
	}

	if !interfaceSlot(t) {
		s.unknown(q, "missing interface value")
		return
	}

	s.accept(arrival{at: q.at, test: q.in.test})
}

// A type parameter's constraint is an interface. The instantiated type
// and its zero value need not be interfaces.
func interfaceSlot(t types.Type) bool {
	_, param := types.Unalias(t).(*types.TypeParam)
	return !param && types.IsInterface(t)
}

func (s *stream) load(q demand) {
	switch x := q.value.(type) {
	case *ssa.Field:
		q.path = s.flow.part(x.Field, q.path)
		s.follow(q.from(x.X, x))
	case *ssa.FieldAddr:
		s.address(q, x.X, x.Field)
	case *ssa.IndexAddr:
		s.address(q, x.X, element)
	case *ssa.Index:
		q.path = s.flow.part(element, q.path)
		s.follow(q.from(x.X, x))
	case *ssa.UnOp:
		s.unary(q, x)
	case *ssa.Alloc:
		s.allocation(q, x)
	case *ssa.Slice:
		s.view(q, x)
	case *ssa.MakeSlice:
		s.madeSlice(q, x)
	case *ssa.MakeChan:
		s.channel(q)
	default:
		s.unknown(q, fmt.Sprintf("unsupported input %T", q.value))
	}
}

func (s *stream) unary(q demand, x *ssa.UnOp) {
	if x.Op == token.MUL {
		q.path = s.flow.part(indirect, q.path)
		s.follow(q.from(x.X, x))

		return
	}

	if x.Op == token.ARROW {
		s.receive(q, x.X, x)
		return
	}

	s.unknown(q, "unsupported unary operation")
}

func (s *stream) address(q demand, base ssa.Value, step int) {
	if q.path == nil || q.path.part != indirect {
		s.unknown(q, "escaped address")
		return
	}

	q.path = s.flow.part(step, q.path.rest)
	if _, ok := base.Type().Underlying().(*types.Pointer); ok {
		q.path = s.flow.part(indirect, q.path)
	}
	// Keep the position of the load. Taking the address does not read it.
	q.value = base
	s.follow(q)
}

func (s *stream) extract(q demand, x *ssa.Extract) {
	switch t := x.Tuple.(type) {
	case *ssa.Call:
		s.call(q, t, x.Index)
	case *ssa.UnOp:
		if t.Op == token.ARROW && x.Index == 0 {
			q.filter.received = q.filter.received || tupleChecked(t, q.at)
			s.receive(q, t.X, t)

			return
		}

		s.unknown(q, "unknown receive result")
	case *ssa.Select:
		s.selected(q, x, t)
	case *ssa.TypeAssert:
		// In the comma-ok form the first result is the converted value.
		if x.Index == 0 && interfaceSlot(t.AssertedType) {
			if !tupleChecked(t, q.at) {
				s.accept(arrival{at: t, test: q.in.test})
			}

			s.follow(q.from(t.X, t))

			return
		}

		s.unknown(q, "assertion converted to a different representation")
	default:
		s.unknown(q, "unsupported tuple result")
	}
}

const firstReceive = 2

func (s *stream) selected(q demand, x *ssa.Extract, sel *ssa.Select) {
	// SSA places the selected case and comma-ok before just the receive
	// values. A value from a different case is the element's zero value.
	slot := firstReceive

	for index, c := range sel.States {
		if c.Dir != types.RecvOnly {
			continue
		}

		if x.Index == slot {
			if len(sel.States) != 1 || !sel.Blocking {
				if !selectedCase(sel, index, q.at) {
					s.zero(q)
				}
			}

			q.filter.received = q.filter.received || tupleChecked(sel, q.at)
			s.receive(q, c.Chan, sel)

			return
		}

		slot++
	}

	s.unknown(q, "unsupported select result")
}

func selectedCase(sel *ssa.Select, index int, at ssa.Instruction) bool {
	for _, use := range *sel.Referrers() {
		part, ok := use.(*ssa.Extract)
		if !ok || part.Index != 0 {
			continue
		}

		for _, ref := range *part.Referrers() {
			compare, ok := ref.(*ssa.BinOp)
			if ok && compare.X == part && compare.Op == token.EQL &&
				constantIndex(compare.Y) == index &&
				tested(compare, at) {
				return true
			}
		}
	}

	return false
}

func integerLiteral(v ssa.Value) constant.Value {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return nil
	}

	return c.Value
}

func constantIndex(v ssa.Value) int {
	literal := integerLiteral(v)
	if literal == nil {
		return -1
	}

	n, err := strconv.Atoi(literal.ExactString())
	if err != nil {
		return -1
	}

	return n
}

func (s *stream) capture(q demand, v *ssa.FreeVar) {
	binding, ok := q.in.binding(v)
	if !ok {
		s.unknown(q, "unbound capture")
		return
	}

	q.value, q.at = binding, q.in.closure
	q.in = q.in.lexical
	s.follow(q)
}

func (s *stream) receive(q demand, v ssa.Value, at ssa.Instruction) {
	s.flow.queued = true
	s.flow.through[at] = true
	q.path = s.flow.part(receive, q.path)
	s.follow(q.from(v, at))
}

func (s *stream) view(q demand, x *ssa.Slice) {
	if !s.flow.index.withinLength(x) {
		s.unknown(q, "slice can expose its backing capacity")
	}

	q.value = x.X
	if _, ok := x.X.Type().Underlying().(*types.Pointer); ok {
		q.path = s.flow.part(indirect, q.path)
	}

	s.follow(q)
}

func (s *stream) madeSlice(q demand, x *ssa.MakeSlice) {
	if q.path == nil || q.path.part != element {
		s.unknown(q, "untracked collection")
		return
	}

	if constantIndex(x.Len) != 0 {
		zero := q
		zero.path = q.path.rest
		zero.value = ssa.NewConst(nil, x.Type().Underlying().(*types.Slice).Elem())
		s.zero(zero)
	}

	s.mutations(q)
}

func (s *stream) channel(q demand) {
	if q.path == nil || q.path.part != receive {
		s.unknown(q, "untracked channel")
		return
	}

	s.mutations(q)
}
