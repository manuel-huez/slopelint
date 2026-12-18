package observe

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// For a selector taking []T and returning T, keep the identity of each
// option. Negative identities stand for other unchanged selector arguments.
// A field update or an operation that loses identity stops the comparison.
type selection struct {
	fn      *ssa.Function
	args    []shape
	changed map[*ssa.Alloc]bool
}

func (q *query) selector(fn *ssa.Function, args []shape) *selection {
	if q.trial != nil || q.touched || fn.Signature.Results().Len() != 1 ||
		len(fn.Params) != len(args) {
		return nil
	}

	result := fn.Signature.Results().At(0).Type()

	for i, options := range args {
		if !options.enumerable(q.limit) {
			continue
		}

		input, ok := fn.Params[i].Type().Underlying().(*types.Slice)
		if !ok || !types.Identical(input.Elem(), result) {
			continue
		}

		params := slices.Clone(args)
		for j := range params {
			params[j].item = -j - 1
		}

		options.fields = maps.Clone(options.fields)
		for index, value := range options.fields {
			value.item = index + 1
			options.fields[index] = value
		}

		params[i] = options

		return &selection{fn: fn, args: params, changed: maps.Clone(q.changed)}
	}

	return nil
}

func (v shape) enumerable(limit int) bool {
	return v.kind == list && v.n >= 2 && v.n <= limit && len(v.fields) == v.n
}

// Each entry is one invocation in order, not one value per input. Another
// invocation with the same argument can return a different score.
type score struct {
	site   *ssa.Call
	inputs []int
	value  int
}

type trial struct {
	scores  []score
	used    int
	capped  bool
	invalid bool
	next    []score
}

func (q *query) score(call *ssa.Call, args []shape) shape {
	t := q.trial

	inputs := make([]int, len(args))
	for i, v := range args {
		if v.item == 0 {
			t.invalid = true
			return shape{}
		}

		inputs[i] = v.item
	}

	if t.used == len(t.scores) {
		if t.capped || t.used >= q.limit {
			t.invalid = true
			return shape{}
		}
		// Discover the next range from the actual scorer under these
		// inputs. Unknown probe outcomes may select either branch.
		q.trial = nil
		result := q.run(q.target, args)
		q.trial = t

		lo, hi, ok := result.bounds()
		if !ok || int64(hi)-int64(lo) >= int64(q.limit) {
			t.invalid = true
			return shape{}
		}

		for offset := range hi - lo + 1 {
			t.next = append(t.next, score{site: call, inputs: inputs, value: lo + offset})
		}

		return shape{}
	}

	expected := t.scores[t.used]

	t.used++
	if call != expected.site || !slices.Equal(inputs, expected.inputs) {
		t.invalid = true
		return shape{}
	}

	if t.capped {
		return integer(min(expected.value, 1))
	}

	return integer(expected.value)
}

func (q *query) replay(s *selection, t *trial) int {
	run := *q
	run.trial = t
	run.changed = maps.Clone(s.changed)
	run.active = make(map[*ssa.Function]bool)
	result := run.run(s.fn, s.args)
	q.steps = run.steps

	if t.invalid || q.steps < 0 || t.used != len(t.scores) {
		return -1
	}

	return result.item
}

// Enumerate full score prefixes. A capped run must ask for the same scores
// at the same sites with the same inputs and return the same option. This
// is a statement about one selector call, not the work inside the scorer.
func (q *query) sameChoice() bool {
	pending := [][]score{nil}
	varied := false
	completed := 0

	for len(pending) > 0 {
		if completed+len(pending) > q.limit {
			return false
		}

		prefix := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		original := trial{scores: prefix}

		item := q.replay(q.selection, &original)
		if item < 0 {
			return false
		}

		if len(original.next) > 0 {
			for _, choice := range original.next {
				pending = append(pending, append(slices.Clip(prefix), choice))
			}

			continue
		}

		if item == 0 {
			return false
		}

		completed++

		if !slices.ContainsFunc(prefix, func(s score) bool { return s.value > 1 }) {
			continue
		}

		varied = true

		capped := trial{scores: prefix, capped: true}
		if item != q.replay(q.selection, &capped) {
			return false
		}
	}

	return varied
}

// Replay couples successive calls only when the selector cannot write any
// externally visible state between them. The scorer itself can have effects.
// Calls must be to the same scorer, or descend into another checked body.
func (f *frame) pureStep(ins ssa.Instruction) bool {
	switch x := ins.(type) {
	case *ssa.Alloc:
		return !x.Heap && trackedCell(x)
	case *ssa.Store:
		a, ok := x.Addr.(*ssa.Alloc)
		return ok && !a.Heap
	case *ssa.UnOp:
		return x.Op == token.MUL || x.Op == token.NOT
	case *ssa.BinOp:
		return !canPanic(x.Op)
	case *ssa.IndexAddr:
		return f.get(x.X).containsIndex(f.get(x.Index))
	case *ssa.Phi, *ssa.FieldAddr, *ssa.Field, *ssa.Extract, *ssa.Slice, *ssa.Call:
		return true
	default:
		return false
	}
}

func (t *trial) stopped() bool { return t.invalid || len(t.next) > 0 }
