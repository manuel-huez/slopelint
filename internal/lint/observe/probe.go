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

	zero, cap string
	choice    choiceProof
}

// CheckTest compares both changes with the ordinary failure predicates.
// Keep looking after a weaker example. A later test can reject the cap.
// Read fixture construction in the entry block only. Earlier calls may change
// shared data, so their outputs and any escaped elements stay unknown.
func (p *Probe) CheckTest(test *ssa.Function, files *token.FileSet) {
	if p.Target == nil || test == nil || len(test.Blocks) == 0 || p.Limit <= 0 {
		return
	}

	results := p.Target.Signature.Results()
	if results.Len() != 1 || results.At(0).Type().Underlying() != types.Typ[types.Int] {
		return
	}

	q := p.newQuery()
	q.steps -= len(test.Blocks[0].Instrs)
	fixture := frame{query: q, values: make(map[ssa.Value]shape)}

	for _, ins := range test.Blocks[0].Instrs {
		if q.steps < 0 {
			return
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

		p.lengthEvidence(&fixture, call, files)
		fixture.escape(call.Call.Args)
	}
}

// Evidence gives precedence to an actual failing check over a modeled
// example. The bound belongs only to the same call as the chosen evidence.
func (p *Probe) Evidence(param *types.Var, field *types.Selection, files *token.FileSet) string {
	if p.zero == "" && p.cap == "" {
		return ""
	}

	suffix := p.inputScope(param, field, files)
	if p.zero == "" {
		return ". " + p.cap + suffix
	}

	if p.cap != "" {
		return ". " + p.zero + ". " + p.cap + suffix
	}

	return ". " + p.zero + p.choice.message() + suffix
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

func (p *Probe) lengthChecks(call *ssa.Call) iter.Seq[lengthCheck] {
	return func(yield func(lengthCheck) bool) {
		for slot := range call.Call.Signature().Results().Len() {
			v := resultValue(call, slot)
			if v == nil {
				continue
			}

			for check := range resultChecks(v, p.Resolve) {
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

func (p *Probe) lengthEvidence(f *frame, call *ssa.Call, files *token.FileSet) {
	fn := call.Call.StaticCallee()
	if fn == nil {
		return
	}

	var comparison *projection
	for check := range p.lengthChecks(call) {
		if comparison == nil {
			comparison = f.compare(call)
			if comparison == nil {
				return
			}
		}

		p.compareCheck(comparison, check, fn, files.PositionFor(check.pos, false))
	}
}

type projection struct {
	original, zero, capped shape
	forced                 *query
	budget                 *query
}

type scoreEdit uint8

const (
	unchanged scoreEdit = iota
	forceZero
	capAtOne
)

func (f *frame) compare(call *ssa.Call) *projection {
	original, _ := f.project(call, unchanged)

	zero, forced := f.project(call, forceZero)
	if !forced.touched || f.query.steps < 0 {
		return nil
	}

	capped, limited := f.project(call, capAtOne)
	if !limited.touched {
		capped = shape{}
	}

	return &projection{original, zero, capped, forced, f.query}
}

func (p *Probe) compareCheck(
	output *projection,
	check lengthCheck,
	fn *ssa.Function,
	loc token.Position,
) {
	// A failing original check gives no evidence against an edit.
	if _, fails := check.rejects(fn, output.original); fails {
		return
	}

	if bound, fails := check.rejects(fn, output.capped); fails && p.cap == "" {
		p.cap = check.failure(fn, loc, "Capping "+p.Target.Name()+" at 1", bound)
	}

	bound, fails := check.rejects(fn, output.zero)
	if !fails {
		return
	}

	candidate := check.failure(
		fn,
		loc,
		"Forcing "+p.Target.Name()+" to return 0 after its work",
		bound,
	)
	if p.zero == "" {
		p.zero = candidate
	}

	if p.cap != "" || output.forced.selection == nil || p.choice.alternative != nil {
		return
	}

	output.forced.steps = output.budget.steps
	next := output.forced.selectionEvidence()
	output.budget.steps = output.forced.steps

	if p.choice.selector == "" || next.alternative != nil || next.at != nil {
		p.zero, p.choice = candidate, next
	}
}

func (check lengthCheck) rejects(fn *ssa.Function, output shape) (int, bool) {
	if fn.Signature.Results().Len() > 1 {
		output = output.field(check.slot)
	}

	for _, index := range check.indices {
		output = output.field(index)
	}

	lo, hi, ok := output.length().bounds()
	if ok && int64(lo) > check.count {
		return lo, true
	}

	return hi, ok && int64(hi) < check.count
}

// Each edit sees the same fixture and starts with its own alias facts.
// Charge all projections and selector replays to the same test budget.
func (f *frame) project(call *ssa.Call, edit scoreEdit) (shape, *query) {
	run := *f.query
	run.edit = edit
	run.changed = maps.Clone(run.changed)
	run.views = maps.Clone(run.views)
	run.cells = maps.Clone(run.cells)
	input := frame{query: &run, values: f.values}
	value := input.call(call)

	f.query.steps = run.steps
	if run.steps < 0 {
		return shape{}, &run
	}

	return value, &run
}

func (check lengthCheck) failure(
	fn *ssa.Function,
	loc token.Position,
	edit string,
	bound int,
) string {
	relation := "limits that length to"
	if int64(bound) > check.count {
		relation = "makes that length at least"
	}

	return fmt.Sprintf(
		"At %s:%d, the check requires len(%s%s) = %d. %s %s %d when reached",
		filepath.Base(
			loc.Filename,
		),
		loc.Line,
		fn.Name(),
		check.field,
		check.count,
		edit,
		relation,
		bound,
	)
}
