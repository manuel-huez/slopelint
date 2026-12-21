package observe

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// Routine has a complete list of direct calls, or no caller information.
// An unindexed caller is an open entry point, never an empty set of inputs.
type Routine struct {
	Body
	callbacks      []callback
	Callers        Callers
	Arms           FixedArms
	Calls          []CallSite
	TestOnly       bool
	TestEntry      bool
	CompileOnlyUse bool // Some arguments must type-check but cannot execute.
	Limit          int
	Reported       []int // Result slots already reported on the signature.
}

// Gap describes a specific difference between production and test paths.
type Gap struct {
	keep    bool
	Guard   token.Position // Physical condition associated with a statement or operand.
	Pos     token.Pos
	Files   *token.FileSet
	Kind    string
	Message string
}

// NamedTest identifies a Go test with one *testing.T parameter.
func (d Routine) NamedTest() bool {
	fn := d.Function
	if !d.TestEntry || fn == nil || !astutil.TestName(fn.Name(), "Test") ||
		len(fn.Params) != 1 || fn.Signature.Results().Len() != 0 ||
		fn.Signature.Recv() != nil || fn.TypeParams().Len() != 0 {
		return false
	}

	pointer, ok := types.Unalias(fn.Params[0].Type()).(*types.Pointer)
	if !ok {
		return false
	}

	t, ok := types.Unalias(pointer.Elem()).(*types.Named)

	return ok && t.Obj().Pkg() != nil && t.Obj().Pkg().Path() == "testing" && t.Obj().Name() == "T"
}

type outcome uint8

const (
	takesTrue outcome = 1 << iota
	takesFalse
	either = takesTrue | takesFalse
)

type paths struct {
	*Routine
	next         []transfer
	inputs       []*sample
	open         bool
	choices      map[*ssa.If]outcome
	observations map[*ssa.If]observation
}

type routine struct {
	Routine
	tests, production paths
	partial           bool
}

func (r *routine) hasTestInputs() bool {
	return r != nil && len(r.tests.inputs) != 0
}

type transfer struct {
	target *paths
	site   *CallSite
}

type suite map[*ssa.Function]*routine

// Scenarios holds the possible production and test inputs of each function.
type Scenarios struct {
	suite
	ordered         []*routine
	decls           []Routine
	report          *Report
	lookup          Lookup
	returns         *returnFacts
	productionEdits map[*Change]Gap
}

// Submit all proposed edits together. The solver shares the compiled
// function but changes exactly one decision in each query.
func (s Scenarios) compareFunction(
	d Routine,
	candidates []alternative,
) map[model.Edit]model.Result {
	if len(candidates) == 0 {
		return nil
	}

	for fn := d.Function; fn != nil; fn = fn.Parent() {
		if fn.TypeParams().Len() != 0 || fn.Signature.RecvTypeParams().Len() != 0 {
			return nil
		}
	}

	q := model.Query{Function: d.Function, Limit: d.Limit, Examples: s.report != nil}
	if s.returns != nil {
		q.Resolve = s.returns.resolve
	}

	for _, a := range candidates {
		if a.guard.cond != nil && !a.guard.switchCase {
			q.Branches = append(q.Branches, a.branch)
		}
	}

	if r := s.suite[d.Function]; r != nil && r.completeInputs() && !r.CompileOnlyUse {
		q.Production = r.production.rows()
		q.Tests = r.tests.rows()
	}

	return q.Check()
}

func (p *paths) rows() []model.Row {
	rows := make([]model.Row, len(p.inputs))
	for i, input := range p.inputs {
		rows[i] = func(arg, field int) model.Constraint {
			if arg >= len(input.args) {
				return model.Constraint{}
			}

			v := input.args[arg]
			if field >= 0 {
				t := p.Function.Params[arg].Type().Underlying().(*types.Struct)
				v = v.field(field, t.Field(field).Type())
			}

			return model.Constraint{
				Value:  v.Value,
				Nil:    v.IsNil(),
				NonNil: v.NonNil,
				Length: v.size().Value,
			}
		}
	}

	return rows
}

// TraceCalls propagates arguments across the given graph. An exclusion
// can change the graph, so observations belong to this pass alone.
func TraceCalls(decls []Routine, lookup Lookup, report *Report) Scenarios {
	s := make(suite, len(decls))

	ordered := make([]*routine, 0, len(decls))
	for _, d := range decls {
		f := d.Function
		if !d.direct() {
			continue
		}

		r := &routine{Routine: d}

		r.tests.Routine = &r.Routine
		if report != nil && !d.TestOnly {
			r.tests.observations = make(map[*ssa.If]observation)
		}

		r.production.Routine = &r.Routine

		s[f] = r

		for i := range d.Calls {
			d.Calls[i].observed = false
			s[d.Calls[i].Call.Call.StaticCallee()] = r
		}

		ordered = append(ordered, r)
	}

	scenarios := Scenarios{suite: s, ordered: ordered, decls: decls, report: report, lookup: lookup}
	if len(ordered) > 0 {
		scenarios.returns = newReturnFacts(s.resolver(lookup), ordered[0].Limit)
		scenarios.run()
	}

	return scenarios
}

// Branches compares two over-approximations of the same program.
// Test support functions propagate their inputs but never receive findings.
func (s Scenarios) Branches(
	fixed Arguments,
	inactive map[ast.Node]bool,
	target func(types.Object) bool,
	reported map[*ssa.Function][]int,
) []Gap {
	var out []Gap

	// Use the same candidate order and limits for normal diagnostics and
	// explanations. Only a proven production edit needs a rejecting test.
	edits := make(changes)
	s.productionEdits = make(map[*Change]Gap)

	// Prefer a local equivalence proof over one that depends on callers.
	for _, d := range s.decls {
		if !d.TestOnly && d.Function != nil && !d.TargetDependent {
			d.Reported = reported[d.Function]
			out = append(out, s.comparisons(d, edits)...)
		}
	}

	counts := make(map[causes]*Obstacle)

	for _, r := range s.ordered {
		r.shareInputs(fixed)

		if r.TestOnly {
			continue
		}

		if s.report != nil && r.hasTestInputs() {
			r.tests.summarize(s.report, counts)
		}

		out = append(out, r.gaps()...)
	}

	if s.report != nil {
		s.report.Obstacles = rankObstacles(counts)
	}

	out = append(out, s.checkAssertions(edits, inactive, target)...)
	for edit, gap := range s.productionEdits {
		if warning, ok := edit.testWarning(gap); ok {
			out = append(out, warning)
		}
	}

	return out
}

func (d Routine) direct() bool {
	f := d.Function
	if len(d.Calls) == 0 || f == nil || len(f.Blocks) == 0 || d.TargetDependent ||
		f.TypeParams().Len() != 0 || f.Signature.RecvTypeParams().Len() != 0 {
		return false
	}

	obj, ok := f.Object().(*types.Func)
	if !ok {
		return false
	}

	for _, site := range d.Calls {
		fn := staticFunc(site.Call)
		if fn == nil || fn.Origin().FullName() != obj.FullName() ||
			len(site.Call.Call.Args) != len(f.Params) {
			return false
		}
	}

	return true
}

// Use one queue across packages. Preserve correlations between arguments.
// On overflow, the unconstrained input subsumes every pending or later row.
type worklist struct {
	pending []work
	returns *returnFacts
	entries map[*ssa.Function]bindings
}

// Keep the incoming calls for each input together. A test of F(false)
// cannot establish that the result of F(true) is required.
type sample struct {
	literals map[ssa.Value]fact // Unchanged arguments when following a use into a helper.
	blocks   []bool
	args     arguments
	clients  []client
}

// An open caller or a helper reached by a changed argument can run any block.
func (in *sample) reaches(ins ssa.Instruction) bool {
	return in == nil || in.blocks == nil || in.blocks[ins.Block().Index]
}

type client struct {
	site   *CallSite
	caller *sample
}

// Every proof about a value must account for all reachable uses and
// for every caller of the input that produced it. Stop at cycles, open
// callers and the work limit.
type useTrace struct {
	suite  suite
	steps  int
	active map[ssa.Value]bool
}

func (s suite) trace() useTrace {
	return useTrace{suite: s, steps: instructionBudget, active: make(map[ssa.Value]bool)}
}

func (p *useTrace) spend(steps int) bool {
	p.steps -= steps
	return p.steps >= 0
}

func (p *useTrace) eachUse(
	v ssa.Value,
	refs []ssa.Instruction,
	in *sample,
	check func(ssa.Instruction) bool,
) bool {
	if p.active[v] || !p.spend(1+len(refs)) {
		return false
	}

	p.active[v] = true
	defer delete(p.active, v)

	for i, ref := range refs {
		// SSA records one reference per operand. A single visit already
		// checks every occurrence of this value in the instruction.
		if i > 0 && refs[i-1] == ref {
			continue
		}

		if join, ok := ref.(*ssa.Phi); ok && !p.spend(len(join.Edges)) {
			return false
		}

		if in.uses(v, ref) && !check(ref) {
			return false
		}
	}

	return true
}

// A join may run even when the predecessor supplying this value cannot.
// The same value may occur on more than one incoming edge.
func (in *sample) uses(v ssa.Value, ref ssa.Instruction) bool {
	if !in.reaches(ref) {
		return false
	}

	join, ok := ref.(*ssa.Phi)
	if !ok || in == nil || in.blocks == nil {
		return true
	}

	for i, edge := range join.Edges {
		if edge == v && in.blocks[join.Block().Preds[i].Index] {
			return true
		}
	}

	return false
}

func (in *sample) eachResult(slot int, check func(ssa.Value, client) bool) bool {
	if in == nil || len(in.clients) == 0 {
		return false
	}

	for _, c := range in.clients {
		value := resultValue(c.site.Call, slot)
		if value == nil || !check(value, c) {
			return false
		}
	}

	return true
}

type work struct {
	target *paths
	input  *sample
}

func (s Scenarios) run() {
	q := worklist{
		returns: s.returns,
		entries: make(map[*ssa.Function]bindings),
	}

	for _, r := range s.ordered {
		q.connect(r, s.suite)
	}

	q.entries = nil

	for len(q.pending) > 0 {
		w := q.pending[0]

		q.pending = q.pending[1:]

		if w.target.open && w.input != w.target.inputs[0] {
			continue
		}

		q.visit(w)
	}
}

// Closed callers contribute only from blocks that their own inputs can
// reach. Open callers still supply literal arguments at each call.
func (q *worklist) connect(r *routine, s suite) {
	for i := range r.Calls {
		site := &r.Calls[i]

		var test, prod *paths
		if caller := s[site.Call.Parent()]; caller != nil {
			test, prod = &caller.tests, &caller.production
		}

		if site.TestPath {
			q.link(test, transfer{&r.tests, site})
		}

		if site.Production {
			q.link(prod, transfer{&r.production, site})
		}
	}
}

func (q *worklist) link(source *paths, edge transfer) {
	if source == nil {
		// All calls in an open caller share the same unknown parameters.
		// Reuse the values of earlier calls in a chain of assignments.
		fn := edge.site.Call.Parent()

		values, ok := q.entries[fn]
		if !ok {
			values = newBindings(q.returns)
			q.entries[fn] = values
		}

		q.forward(edge, values, nil)

		return
	}

	source.next = append(source.next, edge)
}

func (q *worklist) include(p *paths, args arguments, from client) {
	for _, input := range p.inputs {
		if p.open || input.args.same(args) {
			input.clients = append(input.clients, from)
			return
		}
	}

	input := &sample{args: args, clients: []client{from}}

	if len(p.inputs) >= p.Limit {
		// Widen to one unconstrained case. Retain every incoming use,
		// including callers of cases we already explored.
		p.open = true

		input.args = nil
		for _, other := range p.inputs {
			input.clients = append(input.clients, other.clients...)
		}

		p.inputs = nil
	}

	p.inputs = append(p.inputs, input)
	q.pending = append(q.pending, work{p, input})
}

func (q *worklist) forward(edge transfer, values bindings, caller *sample) {
	dest := edge.target
	site := edge.site
	site.observed = true

	from := client{site, caller}
	if dest.open {
		q.include(dest, nil, from)
		return
	}

	args := site.arguments(values)

	if len(site.Rows) == 0 {
		q.include(dest, args, from)
		return
	}

	for _, row := range site.Rows {
		joined := slices.Clone(args)

		joined.overlay(row)
		q.include(dest, joined, from)
	}
}

func (args arguments) overlay(row []Input) {
	offset := len(args) - len(row)
	for i, x := range row {
		if x.Value != nil || x.NonNil || x.IsNil() {
			args[offset+i] = fact{Input: x}
		}
	}
}

// A build-specific expression may already have become a literal in
// SSA. For such callers trust only arguments proven at the source.
func (site *CallSite) arguments(values bindings) arguments {
	args := make(arguments, len(site.Call.Call.Args))

	offset := len(args) - len(site.Direct)
	for i, v := range site.Call.Call.Args {
		if !site.TargetDependent {
			args[i] = values.get(v)
		} else if offset >= 0 && i >= offset {
			args[i] = fact{Input: site.Direct[i-offset]}
		}
	}

	return args
}

func (env bindings) bind(fn *ssa.Function, args arguments) bindings {
	for i, arg := range args {
		env.values[fn.Params[i]] = arg
	}

	return env
}

func (q *worklist) visit(w work) {
	p := w.target
	values := newBindings(q.returns).bind(p.Function, w.input.args)

	w.input.blocks = p.route(values)

	for _, edge := range p.next {
		if w.input.reaches(edge.site.Call) {
			q.forward(edge, values, w.input)
		}
	}
}

func branchOutcome(take, known bool) outcome {
	if !known {
		return either
	}

	return chosenEdge(take)
}

func chosenEdge(take bool) outcome {
	if take {
		return takesTrue
	}

	return takesFalse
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

// Use the same branch decisions for direct and receiver-bound inputs.
func (p *paths) route(values bindings) []bool {
	return walkBlocks(p.Function, nil, func(last ssa.Instruction) outcome {
		branch, ok := last.(*ssa.If)
		if !ok {
			return either
		}

		v, known := values.get(branch.Cond).boolean()
		choice := branchOutcome(v, known)

		if p.choices == nil {
			p.choices = make(map[*ssa.If]outcome)
		}

		p.choices[branch] |= choice

		if p.observations != nil {
			p.observe(branch, v, known, values)
		}

		return choice
	})
}

// DispatchInputs holds correlated receiver and argument observations.
// They supplement direct calls in a design estimate only. A recorded
// invocation never closes a method's input set for a blocking proof.
type DispatchInputs map[*ssa.Function]*dispatched

type dispatched struct {
	production, tests []*sample
}

// Dispatched binds a known concrete recipient to the arguments from
// that invocation. Do not combine independent sets of possible types.
func (s Scenarios) Dispatched(methods map[string]*Routine, production []*Routine) DispatchInputs {
	names := make(map[string]bool)
	for _, fn := range methods {
		names[fn.Function.Name()] = true
	}

	out := make(DispatchInputs)

	visit := func(owner *Routine) {
		if owner.TargetDependent {
			return
		}

		for _, b := range owner.Function.Blocks {
			for _, ins := range b.Instrs {
				call, ok := ins.(ssa.CallInstruction)
				if ok && names[methodName(call.Common())] {
					s.bindDispatch(out, methods, owner, call)
				}
			}
		}
	}
	for _, owner := range production {
		visit(owner)
	}

	for i := range s.decls {
		if s.decls[i].TestOnly {
			visit(&s.decls[i])
		}
	}

	return out
}

func methodName(c *ssa.CallCommon) string {
	if c.IsInvoke() {
		return c.Method.Name()
	}

	if fn := c.StaticCallee(); fn != nil && fn.Signature.Recv() != nil {
		return fn.Name()
	}

	return ""
}

func (s Scenarios) bindDispatch(
	out DispatchInputs,
	methods map[string]*Routine,
	owner *Routine,
	call ssa.CallInstruction,
) {
	s.eachInput(owner, func(in *sample, test bool) {
		if !in.reaches(call) {
			return
		}

		env := newBindings(s.returns)
		if in != nil {
			env = env.bind(owner.Function, in.args)
		}

		c := call.Common()

		method, offset := env.recipient(c)
		if method == nil {
			return
		}

		target := methods[method.FullName()]
		if target == nil || len(c.Args)+offset != len(target.Function.Params) {
			return
		}

		// Closed direct callers already have indexed samples. Additional
		// observations are only for methods with open or indirect inputs.
		if direct := s.suite[target.Function]; offset == 0 && direct != nil &&
			direct.completeInputs() {
			return
		}

		out.add(env, target, c, offset, test)
	})
}

func (out DispatchInputs) add(
	env bindings,
	target *Routine,
	c *ssa.CallCommon,
	offset int,
	test bool,
) {
	fn := target.Function
	if out[fn] == nil {
		out[fn] = &dispatched{}
	}

	p := &out[fn].production
	if test {
		p = &out[fn].tests
	}

	if len(*p) >= target.Limit {
		return
	}

	args := make(arguments, len(fn.Params))
	for i, v := range c.Args {
		args[i+offset] = env.get(v).copied(v.Type(), instructionBudget)
	}

	path := paths{Routine: target}
	blocks := path.route(newBindings(env.returns).bind(fn, args))
	*p = append(*p, &sample{args: args, blocks: blocks})
}

func (s Scenarios) eachInput(owner *Routine, bind func(*sample, bool)) {
	if r := s.suite[owner.Function]; r != nil {
		for _, input := range r.production.inputs {
			bind(input, false)
		}

		for _, input := range r.tests.inputs {
			bind(input, true)
		}
	} else if !owner.TestOnly || owner.TestEntry {
		bind(nil, owner.TestOnly)
	}
}

// A promoted method can involve a nil embedded receiver or an implicit
// dereference. Leave that transfer unknown.
func (env bindings) recipient(c *ssa.CallCommon) (*types.Func, int) {
	if !c.IsInvoke() {
		method, _ := c.StaticCallee().Object().(*types.Func)
		return method, 0
	}

	t := env.get(c.Value).dynamic
	if t == nil {
		return nil, 0
	}

	obj, path, indirect := types.LookupFieldOrMethod(t, false, c.Method.Pkg(), c.Method.Name())

	method, ok := obj.(*types.Func)
	if !ok || len(path) != 1 || indirect && !types.Identical(method.Signature().Recv().Type(), t) {
		return nil, 0
	}

	return method, 1
}
