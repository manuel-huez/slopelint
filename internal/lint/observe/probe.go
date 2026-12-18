package observe

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"maps"
	"path/filepath"

	"golang.org/x/tools/go/ssa"
)

// Probe checks a change to an integer result, preserving work inside the
// function. Resolve looks up a source body for an imported declaration.
type Probe struct {
	Target  *ssa.Function
	Resolve func(*types.Func) *ssa.Function
	Limit   int
}

// ForTest finds a reached length assertion incompatible with returning zero.
// Read fixture construction in the entry block only. Earlier calls may change
// shared data, so their outputs and any escaped elements stay unknown.
func (p Probe) ForTest(test *ssa.Function, files *token.FileSet) string {
	if p.Target == nil || test == nil || len(test.Blocks) == 0 || p.Limit <= 0 {
		return ""
	}

	results := p.Target.Signature.Results()
	if results.Len() != 1 || results.At(0).Type().Underlying() != types.Typ[types.Int] {
		return ""
	}

	q := p.newQuery()
	q.steps -= len(test.Blocks[0].Instrs)
	fixture := frame{query: q, values: make(map[ssa.Value]shape)}

	for _, ins := range test.Blocks[0].Instrs {
		if q.steps < 0 {
			return ""
		}

		call, ok := ins.(*ssa.Call)
		if !ok {
			fixture.update(ins)
			continue
		}

		if _, ok := call.Call.Value.(*ssa.Builtin); ok {
			fixture.update(call)
			continue
		}

		if msg := fixture.lengthEvidence(call, files); msg != "" {
			return msg
		}

		fixture.escape(call.Call.Args)
	}

	return ""
}

func (p Probe) newQuery() *query {
	const instructionBudget = 65536

	return &query{
		target:  p.Target,
		resolve: p.Resolve,
		limit:   min(p.Limit, instructionBudget),
		steps:   instructionBudget,
		cells:   make(map[*ssa.Alloc]bool),
		views:   make(map[*ssa.Alloc]bool),
		changed: make(map[*ssa.Alloc]bool),
		active:  make(map[*ssa.Function]bool),
	}
}

type lengthCheck struct {
	resultCheck
	slot  int
	count int64
}

func lengthChecks(call *ssa.Call) iter.Seq[lengthCheck] {
	return func(yield func(lengthCheck) bool) {
		for slot := range call.Call.Signature().Results().Len() {
			v := resultValue(call, slot)
			if v == nil {
				continue
			}

			for check := range resultChecks(v) {
				if !check.length || check.required == nil {
					continue
				}

				n, ok := constant.Int64Val(check.required)
				if ok && n > 0 && !yield(lengthCheck{resultCheck: check, slot: slot, count: n}) {
					return
				}
			}
		}
	}
}

func (f *frame) lengthEvidence(call *ssa.Call, files *token.FileSet) string {
	fn := call.Call.StaticCallee()
	if fn == nil {
		return ""
	}

	var before, value shape

	q := f.query

	for check := range lengthChecks(call) {
		if value.kind == unknown {
			before, value = f.compareResult(call)
			if !q.touched || q.steps < 0 || value.kind == unknown {
				return ""
			}
		}

		maxLen, known := check.upperBound(fn, value)
		if !known || int64(maxLen) >= check.count {
			continue
		}

		// An assertion already incompatible with the unmodified result
		// is not evidence that the change would break the test.
		if n, ok := check.upperBound(fn, before); ok && int64(n) < check.count {
			continue
		}

		return q.evidence(fn, check, files.PositionFor(check.pos, false), maxLen)
	}

	return ""
}

func (check lengthCheck) upperBound(fn *ssa.Function, output shape) (int, bool) {
	if fn.Signature.Results().Len() > 1 {
		output = output.field(check.slot)
	}

	for _, index := range check.indices {
		output = output.field(index)
	}

	return output.sizeBound()
}

// Start both runs at the same fixture. An unknown original result gives
// no evidence of a passing run. The contradiction is conditional on the
// test passing and reaching the indicated comparison.
func (f *frame) compareResult(call *ssa.Call) (shape, shape) {
	q := f.query
	original := *q
	original.target = nil
	original.changed = maps.Clone(q.changed)
	original.views = maps.Clone(q.views)
	original.cells = maps.Clone(q.cells)
	baseline := frame{query: &original, values: f.values}
	before := baseline.call(call)
	q.touched = false
	q.selection = nil

	return before, f.call(call)
}

func (q *query) evidence(
	fn *ssa.Function,
	check lengthCheck,
	loc token.Position,
	maxLen int,
) string {
	file := filepath.Base(loc.Filename)

	message := fmt.Sprintf(
		"At %s:%d, the check requires len(%s%s) = %d. Forcing %s to return 0 after its work limits that length to %d when reached",
		file,
		loc.Line,
		fn.Name(),
		check.field,
		check.count,
		q.target.Name(),
		maxLen,
	)
	if pick := q.selection; pick != nil && q.sameChoice() {
		message += ". Capping the result at 1 keeps the same option in this call to " + pick.fn.Name() + " for every modeled score sequence"
	}

	return message
}
