package observe

import (
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// ErrorConstructor identifies standard calls that return a non-nil
// error on every normal exit. The arguments and the call can have effects.
func ErrorConstructor(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Signature().Recv() != nil {
		return false
	}

	path, name := fn.Pkg().Path(), fn.Name()

	return path == "errors" && name == "New" || path == "fmt" && name == "Errorf"
}

// A direct call can decide a later branch without being safe to remove.
// These facts concern normal return values only. Never use them to treat
// a call as a pure operation in a proposed edit.
type returnFacts struct {
	resolve  callResolver
	limit    int
	active   map[*ssa.Function]bool
	known    map[returnSlot][]returnCase
	replay   *replay
	frames   map[*ssa.Function]bindings
	callers  map[*ssa.Function][]*ssa.Function
	original map[returnSlot][]returnCase
	affected map[*ssa.Function]bool
}

type returnCase struct {
	args   arguments
	result normalResult
}

type normalResult struct {
	value   fact
	formula linearDelta
}

type returnSlot struct {
	fn      *ssa.Function
	slot    int
	given   *tupleGuard
	project *resultCheckPath
}

// A direct call has one body for a given suite. Share that lookup,
// including missing bodies, across all inputs and proposed changes.
type callResolver func(*ssa.Call) *ssa.Function

func (index suite) resolver(lookup Lookup) callResolver {
	byCall := make(map[*ssa.Call]*ssa.Function)

	return func(call *ssa.Call) *ssa.Function {
		if fn, ok := byCall[call]; ok {
			return fn
		}

		fn := index.resolve(call, lookup)
		byCall[call] = fn

		return fn
	}
}

func newReturnFacts(resolve callResolver, limit int) *returnFacts {
	return &returnFacts{
		limit:   limit,
		resolve: resolve,
		active:  make(map[*ssa.Function]bool),
		known:   make(map[returnSlot][]returnCase),
	}
}

func (p bindings) result(v ssa.Value) fact {
	call, slot := ResultCallSlot(v)
	if call == nil {
		return fact{}
	}

	if x := lengthOperand(call); x != nil {
		return p.get(x).size()
	}

	obj := staticFunc(call)
	if ErrorConstructor(obj) {
		return fact{NonNil: true}
	}

	if op, _ := stringFunction(obj); op != nil {
		return op.result(p, call.Call.Args, slot)
	}

	if slot == 1 && dateParser(obj) {
		return p.dateError(call.Call.Args)
	}

	if p.returns == nil {
		return fact{}
	}

	return p.directResult(v, call, slot, nil)
}

func (p bindings) directResult(
	v ssa.Value,
	call *ssa.Call,
	slot int,
	project *resultCheckPath,
) fact {
	fn := p.returns.resolve(call)
	if fn == nil || slot >= fn.Signature.Results().Len() {
		return fact{}
	}

	if parents := p.returns.callers; parents != nil {
		parents[fn] = append(parents[fn], call.Parent())
	}

	// Most lookups reuse an existing answer. Keep the common case on
	// the stack and copy the arguments only when recording a new case.
	var local [6]fact

	args := arguments(local[:0])
	for _, arg := range call.Call.Args {
		args = append(args, p.get(arg))
	}

	key := returnSlot{fn: fn, slot: slot, project: project}
	if g := p.given[call]; g != nil && g.part.Index != slot &&
		g.branch != p.returns.replay.forced.branch {
		key.given = g
	}

	result := p.returns.read(key, args)
	if result.formula != nil {
		return p.applyFormula(v, call, fn, result.formula)
	}

	return result.value
}

func dateParser(fn *types.Func) bool {
	return fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "time" &&
		fn.Signature().Recv() == nil &&
		(fn.Name() == "Parse" || fn.Name() == "ParseInLocation")
}

// For a literal calendar date without a zone, the location can affect
// the instant, but cannot turn a valid date into a parse error. Describe
// ONLY a normal return and never assume the identity of time.UTC.
func (p bindings) dateError(args []ssa.Value) fact {
	layout, ok := p.get(args[0]).text()
	if !ok || layout != time.DateOnly {
		return fact{}
	}

	text, ok := p.get(args[1]).text()
	if !ok || len(text) != len(time.DateOnly) {
		return fact{}
	}

	if _, err := time.Parse(layout, text); err != nil {
		return fact{}
	}

	return fact{literal: nilLiteral}
}

// Callee resolves the checked live body behind a static call, including
// imported functions whose SSA object has no body in the caller's package.
func (s Scenarios) Callee(call *ssa.Call) *ssa.Function {
	if s.returns != nil {
		return s.returns.resolve(call)
	}

	return s.resolve(call, s.lookup)
}

// CompatibleExit binds one possible helper result. Reuse its facts for
// all paths through this call site. A nil predicate rules out the exit.
func (s Scenarios) CompatibleExit(
	call *ssa.Call,
	exit *ssa.Return,
	inner map[*ssa.If]bool,
) func(map[*ssa.If]bool) bool {
	child, ok := newBindings(s.returns).enterCall(call, exit.Parent())
	if !ok || !child.permits(inner) {
		return nil
	}

	return child.atExit(call, exit).permits
}

// Keep sibling results together. A caller can use one result as a guard
// on another. Never use a fact from one exit on a later loop iteration.
func (child bindings) atExit(call *ssa.Call, exit *ssa.Return) bindings {
	parent := newBindings(child.returns)

	parent.oneUse = true
	if len(exit.Results) == 1 {
		parent.values[call] = child.get(exit.Results[0])
	} else {
		for _, use := range *call.Referrers() {
			if value, ok := use.(*ssa.Extract); ok && value.Index < len(exit.Results) {
				parent.values[value] = child.get(exit.Results[value.Index])
			}
		}
	}

	return parent
}

func (env bindings) enterCall(call *ssa.Call, fn *ssa.Function) (bindings, bool) {
	if len(fn.Params) != len(call.Call.Args) {
		return bindings{}, false
	}

	child := newBindings(env.returns)
	for i, v := range call.Call.Args {
		child.values[fn.Params[i]] = env.get(v)
	}

	return child, true
}

// ReturnPath keeps actual arguments and reachable blocks together as
// an output is traced across nested helper calls.
type ReturnPath struct {
	env      bindings
	blocks   []bool
	incoming *returnSite
}

// Keep the selected exit with the call. A forwarded status can be
// checked several wrappers above the value it governs.
type returnSite struct {
	parent    *returnSite
	inputs    map[ssa.Value]fact
	call      *ssa.Call
	exit      *ssa.Return
	use, next *ssa.BasicBlock
}

func (s Scenarios) OpenReturns() ReturnPath {
	return ReturnPath{env: newBindings(s.returns)}
}

func (s Scenarios) Accepted(r *Routine, check *ssa.TypeAssert) ReturnPath {
	values := newBindings(s.returns)
	accepted := fact{dynamic: check.AssertedType, NonNil: true}
	values.values[check.X] = accepted
	// Helpers can receive the whole record, even when the type switch
	// reads only one field. Bind the field on its unchanged source.
	if root, path := ValueOrigin(check.X); root != nil && len(path) > 0 {
		for _, index := range slices.Backward(path) {
			accepted = fact{fields: map[int]fact{index: accepted}}
		}

		values.values[root] = accepted
	}

	p := paths{Routine: r}

	return ReturnPath{env: values, blocks: p.route(values)}
}

// ProductionReturns reuses the call-specific paths already visited by
// branch analysis. An open root has no incoming argument constraints.
func (s Scenarios) ProductionReturns(call *ssa.Call) iter.Seq[ReturnPath] {
	return func(yield func(ReturnPath) bool) {
		fn := call.Parent()

		r := s.suite[fn]
		if r == nil {
			yield(s.OpenReturns())
			return
		}

		for _, input := range r.production.inputs {
			env := newBindings(s.returns).bind(fn, input.args)
			if input.reaches(call) && !yield(ReturnPath{env: env, blocks: input.blocks}) {
				return
			}
		}
	}
}

func (p ReturnPath) Enter(call *ssa.Call, fn *ssa.Function) (ReturnPath, bool) {
	if fn.Recover != nil || len(fn.Blocks) == 0 || call.Parent() == fn {
		return ReturnPath{}, false
	}

	for in := p.incoming; in != nil; in = in.parent {
		if in.call.Parent() == fn {
			return ReturnPath{}, false
		}
	}

	values, ok := p.env.enterCall(call, fn)
	if !ok {
		return ReturnPath{}, false
	}

	return p.bindCaptures(fn, values), true
}

// Results filters return tuples by the actual arguments and by the
// caller path that uses one of their values. A phi use also needs the
// selected predecessor edge. Callback targets come from the caller.
func (p ReturnPath) Results(
	call *ssa.Call,
	fn *ssa.Function,
	slot int,
	use, next *ssa.BasicBlock,
) iter.Seq2[ReturnPath, ssa.Value] {
	return func(yield func(ReturnPath, ssa.Value) bool) {
		child, ok := p.Enter(call, fn)
		if !ok || call.Parent() != use.Parent() {
			return
		}

		for _, block := range fn.Blocks {
			exit, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
			if !ok || slot >= len(exit.Results) || !child.Reaches(block) {
				continue
			}

			child.incoming = &returnSite{p.incoming, p.env.values, call, exit, use, next}
			if child.admits() && !yield(child, exit.Results[slot]) {
				return
			}
		}
	}
}

// A cached intermediate may have used a different result at this
// call. Only inputs and unchanged captures survive selection of an exit.
func (site *returnSite) restore(values bindings) {
	fn := site.call.Parent()
	for _, param := range fn.Params {
		if v, ok := site.inputs[param]; ok {
			values.values[param] = v
		}
	}

	for _, free := range fn.FreeVars {
		for _, use := range *free.Referrers() {
			if read, ok := use.(*ssa.UnOp); ok {
				if v, ok := site.inputs[read]; ok {
					values.values[read] = v
				}
			}
		}
	}
}

func (p ReturnPath) admits() bool {
	for site := p.incoming; site != nil; site = site.parent {
		values := p.env.atExit(site.call, site.exit)
		site.restore(values)
		caller := paths{Routine: &Routine{Function: site.call.Parent()}}

		p = ReturnPath{env: values, blocks: caller.route(values)}
		if !p.Reaches(site.use) || site.next != nil && !p.Edge(site.use, site.next) {
			return false
		}
	}

	return true
}

func (p ReturnPath) ExitBlock() *ssa.BasicBlock { return p.incoming.exit.Block() }

func (p ReturnPath) Reaches(b *ssa.BasicBlock) bool { return p.blocks[b.Index] }

// DynamicType returns a concrete type only when this invocation fixes it.
func (p ReturnPath) DynamicType(v ssa.Value) types.Type { return p.env.get(v).dynamic }

func (p ReturnPath) Edge(from, to *ssa.BasicBlock) bool {
	return p.Reaches(from) && p.env.possibleEdge(from, to)
}

// A returned slice can be built by successive appends to the same
// accumulator. Keep that append as the one permitted initializer. All
// other aliases must be read only, including downstream uses of its result.
func (p ReturnPath) Stable(v ssa.Value) bool {
	memory := p.env.memory()

	switch x := v.(type) {
	case *ssa.Call:
		if builtinNamed(x, "append") {
			return memory.stableAppend(x)
		}
	case *ssa.Slice:
		// The variadic operand is copied into the append result. That
		// result has already been checked, including any loop backedge.
		if uses := *x.Referrers(); len(uses) == 1 {
			call, ok := uses[0].(*ssa.Call)
			if ok && builtinNamed(call, "append") && len(call.Call.Args) == 2 &&
				call.Call.Args[1] == x {
				return true
			}
		}
	}

	return memory.stableResult(v)
}

func (env bindings) permits(choices map[*ssa.If]bool) bool {
	for branch, want := range choices {
		if got, known := env.get(branch.Cond).boolean(); known && want != got {
			return false
		}
	}

	return true
}

func (index suite) resolve(call *ssa.Call, lookup Lookup) *ssa.Function {
	obj := staticFunc(call)
	if obj == nil {
		return nil
	}
	// Test helpers aren't in the production declaration index.
	var fn *ssa.Function
	if r := index[call.Call.StaticCallee()]; r != nil {
		fn = r.Function
	} else {
		fn = lookup.Stable(obj)
	}

	if fn == nil || fn.Recover != nil || len(fn.Blocks) == 0 ||
		len(fn.Params) != len(call.Call.Args) ||
		fn.TypeParams().Len() != 0 ||
		fn.Signature.RecvTypeParams().Len() != 0 {
		return nil
	}

	return fn
}

// A nested return query finishes before its caller resumes. Recursion
// is blocked by active, so one empty frame per function suffices for
// all the replays of a predicate. No bindings escape into returned facts.
func (cache *returnFacts) frame(fn *ssa.Function) bindings {
	frames := cache.frames
	if frames == nil {
		return newBindings(cache)
	}

	env, ok := frames[fn]
	if !ok {
		env = newBindings(nil)
		frames[fn] = env
	}

	return env.start(cache)
}

// Reuse only the SSA address and writer index. Each invocation gets
// independent argument, return and symbolic values.
func (env bindings) start(cache *returnFacts) bindings {
	clear(env.values)
	clear(env.formulas)
	env.returns = cache

	return env
}

func (cache *returnFacts) read(key returnSlot, args arguments) normalResult {
	fn := key.fn

	cases := cache.known[key]
	if cases == nil && cache.original != nil && !cache.affected[fn] {
		cases = slices.Clip(cache.original[key])
	}

	for _, c := range cases {
		if args.same(c.args) {
			return c.result
		}
	}

	if cache.active[fn] || len(cache.active) >= cache.limit || len(cases) >= cache.limit ||
		cache.replay != nil && !cache.replay.spend(len(fn.Blocks)) {
		return normalResult{}
	}

	cache.active[fn] = true
	out := cache.frame(fn).bind(fn, args).normalReturns(key)
	delete(cache.active, fn)

	cache.known[key] = append(cases, returnCase{slices.Clone(args), out})

	return out
}

// Read only the requested slot and any sibling that controls whether
// the check can be reached. Other results cannot affect this query.
func (p bindings) normalReturns(key returnSlot) normalResult {
	var out normalResult

	first := true
	linear := key.fn.Recover == nil

	walkBlocks(key.fn, nil, func(last ssa.Instruction) outcome {
		// Once the normal exits disagree on everything, visiting more
		// paths cannot restore a common value or formula.
		if !first && !out.known() {
			return 0
		}

		values := p

		var ret *ssa.Return

		switch x := last.(type) {
		case *ssa.If:
			if linear {
				values, ret = p.rangeReturn(x)
			}

			if ret == nil {
				take, known := p.decide(x)
				linear = linear && known

				return branchOutcome(take, known)
			}
		case *ssa.Return:
			ret = x
		default:
			return either
		}

		if g := key.given; g != nil && !g.possible(values.atReturn(ret, g.part.Index)) {
			return 0
		}

		next := values.returnedValue(ret, key)
		if first {
			out = next
			first = false
		} else {
			out = out.common(next)
		}

		return 0
	})

	return out
}

func (r normalResult) known() bool { return r.value.known() || r.formula != nil }

func (p bindings) returnedValue(ret *ssa.Return, key returnSlot) normalResult {
	v := ret.Results[key.slot]

	out := normalResult{value: p.atReturn(ret, key.slot)}
	if q := key.project; q != nil {
		if passes, known := q.demand.accepts(out.value.selectPath(v.Type(), q.path)); known {
			return normalResult{value: truth(passes)}
		}

		return normalResult{value: p.project(v, *q)}
	}

	if !out.value.known() {
		out.formula = p.returnFormula(v)
	}

	return out
}

// Retain a symbolic result only if every feasible exit supplies
// the same expression in the formal parameters.
func (r normalResult) common(other normalResult) normalResult {
	if r.formula != nil && maps.Equal(r.formula, other.formula) {
		return r
	}

	return normalResult{value: r.value.common(other.value)}
}

// A direct guard can constrain an opaque value at a return. A redirect
// chooses its successor independently of the comparison. That comparison
// can no longer be used to infer anything about the returned value.
func (p bindings) atReturn(ret *ssa.Return, slot int) fact {
	v := ret.Results[slot]

	value := p.get(v)
	if value.known() {
		return value
	}

	var skip *ssa.If
	if p.returns != nil && p.returns.replay != nil {
		skip = p.returns.replay.forced.branch
	}

	for b := ret.Block(); b != nil; b = b.Idom() {
		if len(b.Preds) != 1 {
			continue
		}

		pred := b.Preds[0]

		branch, ok := pred.Instrs[len(pred.Instrs)-1].(*ssa.If)
		if !ok || branch == skip || pred.Succs[0] == pred.Succs[1] {
			continue
		}

		if f := guardValue(branch.Cond, v, pred.Succs[0] == b); f.known() {
			return f
		}
	}

	return fact{}
}

func guardValue(cond, v ssa.Value, taken bool) fact {
	if cond == v {
		return truth(taken)
	}

	cmp, ok := cond.(*ssa.BinOp)
	if !ok || cmp.Op != token.EQL && cmp.Op != token.NEQ {
		return fact{}
	}

	other := cmp.Y
	if v == cmp.Y {
		other = cmp.X
	} else if v != cmp.X {
		return fact{}
	}

	if taken != (cmp.Op == token.EQL) {
		if model.IsNilConstant(other) {
			return fact{NonNil: true}
		}

		return fact{}
	}

	if c, ok := other.(*ssa.Const); ok && (c.IsNil() || c.Value != nil) {
		return constantFact(c)
	}

	return fact{}
}

// String ranges have a finite sequence of immutable index and rune values.
// Keep a single set of facts only while every successor is determined.
// On a merge we cannot resolve, leave both paths to the ordinary join.
func (p bindings) rangeReturn(branch *ssa.If) (bindings, *ssa.Return) {
	okField, ok := branch.Cond.(*ssa.Extract)
	if !ok || okField.Index != 0 {
		return bindings{}, nil
	}

	next, ok := okField.Tuple.(*ssa.Next)
	if !ok || !next.IsString || next.Block() != branch.Block() {
		return bindings{}, nil
	}

	iter, ok := next.Iter.(*ssa.Range)
	if !ok {
		return bindings{}, nil
	}

	text, known := p.get(iter.X).text()
	if !known {
		return bindings{}, nil
	}

	loop := stringLoop{next: next, text: text, remaining: instructionBudget}
	values := newBindings(p.returns)
	maps.Copy(values.values, p.values)
	maps.Copy(values.formulas, p.formulas)

	return values, values.followRange(&loop, iter.Block(), branch.Block())
}

type stringLoop struct {
	next      *ssa.Next
	text      string
	index     int
	row       [3]fact
	parallel  []fact
	remaining int
}

func (p bindings) followRange(loop *stringLoop, prev, block *ssa.BasicBlock) *ssa.Return {
	// If the body always returns, SSA can put Range and Next in one
	// block. The prefix has already been analyzed up to the iterator.
	if prev == block {
		prev = nil
	}

	for p.enterRange(loop, prev, block) {
		prev = block
		switch x := block.Instrs[len(block.Instrs)-1].(type) {
		case *ssa.Return:
			return x
		case *ssa.Jump:
			block = block.Succs[0]
		case *ssa.If:
			take, known := p.decide(x)
			if !known {
				return nil
			}

			block = block.Succs[0]
			if !take {
				block = prev.Succs[1]
			}
		default:
			return nil
		}
		// An unrelated cycle has no bound from the string.
		if block != loop.next.Block() && block.Dominates(prev) {
			return nil
		}
	}

	return nil
}

// Phi assignments are simultaneous. Read every incoming edge before
// replacing any of the previous iteration's values (including a,b=b,a).
func (p bindings) enterRange(loop *stringLoop, prev, b *ssa.BasicBlock) bool {
	cost := len(b.Instrs) + len(b.Preds)

	loop.remaining -= cost
	if loop.remaining < 0 || p.returns.replay != nil && !p.returns.replay.spend(cost) {
		return false
	}

	var start int
	if prev == nil {
		start = slices.Index(b.Instrs, ssa.Instruction(loop.next))
	} else {
		edge := slices.Index(b.Preds, prev)
		if edge < 0 {
			return false
		}

		loop.parallel = loop.parallel[:0]

		for _, ins := range b.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}

			loop.parallel = append(loop.parallel, p.get(phi.Edges[edge]))
		}

		for i, f := range loop.parallel {
			p.values[b.Instrs[i].(*ssa.Phi)] = f
		}

		start = len(loop.parallel)
	}

	for _, ins := range b.Instrs[start:] {
		if v, ok := ins.(ssa.Value); ok && !p.refreshRange(loop, v) {
			return false
		}
	}

	return true
}

// Keep storage proofs with the ordinary load analysis. A store has to
// be unique and dominate its load even when the block is reached again.
func (p bindings) refreshRange(loop *stringLoop, v ssa.Value) bool {
	delete(p.values, v)
	delete(p.formulas, v)

	switch x := v.(type) {
	case *ssa.Range:
		return false
	case *ssa.Next:
		if x != loop.next {
			return false
		}

		r, n := utf8.DecodeRuneInString(loop.text[loop.index:])
		loop.row = [3]fact{
			truth(n > 0),
			exactFact(constant.MakeInt64(int64(loop.index))),
			exactFact(constant.MakeInt64(int64(r))),
		}
		loop.index += n
	case *ssa.Extract:
		if x.Tuple == loop.next {
			p.values[x] = loop.row[x.Index]
		}
	}

	return true
}

// Only match direct calls to these standard library functions. A value
// summary describes a normal return, not permission to discard a call.
type stringOperation func(a, b string, slot int) fact

// The second result identifies the narrower set of pure scalar queries.
func stringFunction(fn *types.Func) (stringOperation, bool) {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "strings" ||
		fn.Signature().Recv() != nil {
		return nil, false
	}

	if query := stringQueries[fn.Name()]; query != nil {
		return query, true
	}

	return stringOperations[fn.Name()], false
}

func (op stringOperation) result(p bindings, args []ssa.Value, slot int) fact {
	a, ok := p.get(args[0]).text()

	var b string

	if len(args) > 1 {
		// Record both arguments for the explanation even if the first
		// is unknown. An unevaluated literal would look unsupported.
		var known bool

		b, known = p.get(args[1]).text()
		if !known {
			return fact{}
		}
	}

	if !ok {
		return fact{}
	}

	return op(a, b, slot)
}

// These scalar queries always finish and read only their argument bytes.
// In particular, they never consult mutable Unicode tables or expose
// the backing storage of either string.
var stringQueries = map[string]stringOperation{
	"Contains":  predicateOf(strings.Contains),
	"HasPrefix": predicateOf(strings.HasPrefix),
	"HasSuffix": predicateOf(strings.HasSuffix),
	"Index":     indexOf(strings.Index),
	"LastIndex": indexOf(strings.LastIndex),
}

var stringOperations = map[string]stringOperation{
	"ContainsAny":  predicateOf(strings.ContainsAny),
	"IndexAny":     indexOf(strings.IndexAny),
	"LastIndexAny": indexOf(strings.LastIndexAny),
	"Count":        indexOf(strings.Count),
	"Compare":      indexOf(strings.Compare),
	"CutPrefix":    splitWith(strings.CutPrefix),
	"CutSuffix":    splitWith(strings.CutSuffix),
	"EqualFold": func(a, b string, _ int) fact {
		if ascii(a) && ascii(b) {
			return truth(strings.EqualFold(a, b))
		}

		return fact{}
	},
	"Trim":       trimWith(strings.Trim),
	"TrimLeft":   trimWith(strings.TrimLeft),
	"TrimRight":  trimWith(strings.TrimRight),
	"TrimPrefix": trimWith(strings.TrimPrefix),
	"TrimSuffix": trimWith(strings.TrimSuffix),
	"TrimSpace":  asciiTransform(strings.TrimSpace),
	"ToLower":    asciiTransform(strings.ToLower),
	"ToUpper":    asciiTransform(strings.ToUpper),
	"Cut": func(a, b string, slot int) fact {
		left, right, found := strings.Cut(a, b)

		switch slot {
		case 0:
			return textFact(left)
		case 1:
			return textFact(right)
		default:
			return truth(found)
		}
	},
}

func splitWith(f func(string, string) (string, bool)) stringOperation {
	return func(a, b string, slot int) fact {
		value, found := f(a, b)
		if slot == 1 {
			return truth(found)
		}

		return textFact(value)
	}
}

func predicateOf(f func(string, string) bool) stringOperation {
	return func(a, b string, _ int) fact { return truth(f(a, b)) }
}

func indexOf(f func(string, string) int) stringOperation {
	return func(a, b string, _ int) fact { return exactFact(constant.MakeInt64(int64(f(a, b)))) }
}

func trimWith(f func(string, string) string) stringOperation {
	return func(a, b string, _ int) fact { return textFact(f(a, b)) }
}

// The Unicode tables used to build the target can differ from ours.
// Byte operations above do not depend on these tables.
func ascii(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func asciiTransform(f func(string) string) stringOperation {
	return func(a, _ string, _ int) fact {
		if !ascii(a) {
			return fact{}
		}

		return textFact(f(a))
	}
}
