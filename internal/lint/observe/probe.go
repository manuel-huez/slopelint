package observe

import (
	"fmt"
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
// A later test or subtest can reject a change that earlier cases allow.
// Give each straight-line setup its own memory. Values from a previous
// branch or a captured variable stay unknown. All cases share one budget.
func (p *Probe) CheckTest(test *ssa.Function, files *token.FileSet) {
	if p.Target == nil || test == nil || p.Limit <= 0 {
		return
	}

	results := p.Target.Signature.Results()
	if results.Len() != 1 || results.At(0).Type().Underlying() != types.Typ[types.Int] {
		return
	}

	remaining := instructionBudget
	pending := []*ssa.Function{test}
	seen := make(map[*ssa.Function]bool)
	enqueue := func(child *ssa.Function) {
		if !seen[child] {
			seen[child] = true
			pending = append(pending, child)
		}
	}

	for len(pending) > 0 {
		body := pending[0]
		pending = pending[1:]

		for _, block := range body.Blocks {
			remaining -= len(block.Instrs)
			if remaining < 0 || (p.zero != "" && p.cap != "") {
				return
			}

			q := p.newQuery()
			q.steps = remaining
			p.checkBlock(block, q, files, enqueue)
			remaining = q.steps
		}
	}
}

func testingRun(fn *types.Func) bool {
	return fn != nil && fn.FullName() == "(*testing.T).Run"
}

// Merely declaring a closure in test code gives no reason to count checks
// in that closure. Only follow callbacks supplied directly to t.Run.
func subtest(call *ssa.Call) *ssa.Function {
	const runArgs = 3 // receiver, name and callback

	if len(call.Call.Args) != runArgs {
		return nil
	}

	if !testingRun(staticFunc(call)) {
		return nil
	}

	arg := call.Call.Args[runArgs-1]
	if closure, ok := arg.(*ssa.MakeClosure); ok {
		arg = closure.Fn
	}

	test, _ := arg.(*ssa.Function)
	if test == nil || test.Parent() != call.Parent() {
		return nil
	}

	return test
}

func (p *Probe) checkBlock(
	block *ssa.BasicBlock,
	q *query,
	files *token.FileSet,
	enqueue func(*ssa.Function),
) {
	fixture := frame{query: q, values: make(map[ssa.Value]shape)}
	for _, ins := range block.Instrs {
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

		if child := subtest(call); child != nil {
			enqueue(child)
		} else {
			p.numericEvidence(&fixture, call, files)
		}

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

const instructionBudget = 65536

func (p Probe) newQuery() *query {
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

// Replay all original scores before narrowing the edit to a single return.
// Other exits of the same function can compute unrelated penalties.
func (q *query) noteScore(ret *ssa.Return, v shape) {
	if q.largeReturns == nil || ret.Parent() != q.target {
		return
	}

	if _, hi, ok := v.bounds(); !ok || hi > 1 {
		q.largeReturns[ret] = true
	}
}

// inputScope checks what the scorer can return for small inputs. Only the
// length of the direct slice field is fixed. Other arguments, fields and
// the list elements are unknown.
func (p *Probe) inputScope(param *types.Var, field *types.Selection, files *token.FileSet) string {
	if param == nil || field == nil || len(field.Index()) != 1 {
		return ""
	}

	if _, ok := param.Type().Underlying().(*types.Struct); !ok {
		return ""
	}

	if _, ok := field.Type().Underlying().(*types.Slice); !ok {
		return ""
	}

	for i, formal := range p.Target.Params {
		if formal.Object() == param {
			return p.lengthScope(i, field.Index()[0], param.Name()+"."+field.Obj().Name(), files)
		}
	}

	return ""
}

func (p *Probe) lengthScope(arg, field int, name string, files *token.FileSet) string {
	args := make([]shape, len(p.Target.Params))
	args[arg] = shape{}.with(field, shape{kind: list})
	q := p.newQuery()

	result := q.run(p.Target, args)
	if !result.numeric() || result.n != 0 || q.steps < 0 {
		return ""
	}

	msg := fmt.Sprintf(". %s returns 0 when %s is empty", p.Target.Name(), name)
	if p.choice.at == nil || p.cap != "" {
		return msg
	}

	loc := files.PositionFor(p.choice.at.Pos(), false)
	if !loc.IsValid() {
		return msg
	}

	args[arg] = shape{}.with(field, shape{kind: list, n: 1})
	q = p.newQuery()
	q.focus(p.choice.at.Block())

	_, hi, ok := q.run(p.Target, args).bounds()
	if !ok || q.steps < 0 || hi > 1 {
		return msg
	}

	return msg + fmt.Sprintf(
		". Only %s:%d can exceed 1 in this call. That return is already at most 1 for one item",
		filepath.Base(loc.Filename),
		loc.Line,
	)
}

// Keep all predecessors of the selected return, including loops. A path
// that cannot reach this statement cannot affect a bound on its value.
func (q *query) focus(exit *ssa.BasicBlock) {
	q.toReturn = map[*ssa.BasicBlock]bool{exit: true}

	pending := []*ssa.BasicBlock{exit}
	for len(pending) > 0 {
		last := len(pending) - 1
		block := pending[last]
		pending = pending[:last]

		for _, pred := range block.Preds {
			if !q.toReturn[pred] {
				q.toReturn[pred] = true
				pending = append(pending, pred)
			}
		}
	}
}

func (q *query) excluded(block *ssa.BasicBlock) bool {
	return q.toReturn != nil && block.Parent() == q.target && !q.toReturn[block]
}

type numericCheck struct {
	resultCheck
	slot int
}

// ChecksScore keeps only direct assertions on the Go int result. Logging
// or ignoring it must not exhaust the budget for comparing test cases.
func (lookup Lookup) ChecksScore(call *ssa.Call) bool {
	if call != nil && call.Type().Underlying() == types.Typ[types.Int] {
		for range numericChecks(call, lookup.Stable) {
			return true
		}
	}

	return false
}

func numericChecks(call *ssa.Call, resolve func(*types.Func) *ssa.Function) iter.Seq[numericCheck] {
	return func(yield func(numericCheck) bool) {
		for slot := range call.Call.Signature().Results().Len() {
			v := resultValue(call, slot)
			if v == nil {
				continue
			}

			for check := range resultChecks(v, resolve) {
				if check.number.op != token.ILLEGAL &&
					!yield(numericCheck{resultCheck: check, slot: slot}) {
					return
				}
			}
		}
	}
}

func (p *Probe) numericEvidence(f *frame, call *ssa.Call, files *token.FileSet) {
	fn := call.Call.StaticCallee()
	if fn == nil {
		return
	}

	var comparison *projection
	for check := range numericChecks(call, p.Resolve) {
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
	check numericCheck,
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

func (check numericCheck) rejects(fn *ssa.Function, output shape) (int, bool) {
	if fn.Signature.Results().Len() > 1 {
		output = output.field(check.slot)
	}

	for _, index := range check.indices {
		output = output.field(index)
	}

	if check.length {
		output = output.length()
	}

	lo, hi, ok := output.bounds()
	if !ok {
		return 0, false
	}

	return check.number.rejects(lo, hi)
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

func (check numericCheck) failure(
	fn *ssa.Function,
	loc token.Position,
	edit string,
	bound int,
) string {
	name, what := fn.Name()+check.field, observedValue
	if fn.Signature.Results().Len() > 1 {
		name = fmt.Sprintf("result %d of %s", check.slot+1, name)
	}

	if check.length {
		name, what = "len("+name+")", "length"
	}

	wanted := check.number.op.String()
	if check.number.op == token.EQL {
		wanted = "="
	}

	relation := "limits that " + what + " to"
	if check.number.op == token.NEQ {
		relation = "makes that " + what + " exactly"
	} else if int64(bound) > check.number.value || check.number.op == token.LSS {
		relation = "makes that " + what + " at least"
	}

	return fmt.Sprintf(
		"At %s:%d, the check requires %s %s %d. %s %s %d when reached",
		filepath.Base(
			loc.Filename,
		),
		loc.Line,
		name,
		wanted,
		check.number.value,
		edit,
		relation,
		bound,
	)
}
