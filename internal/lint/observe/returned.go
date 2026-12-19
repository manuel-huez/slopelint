package observe

import (
	"go/constant"
	"go/types"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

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
	resolve callResolver
	limit   int
	active  map[*ssa.Function]bool
	known   map[*ssa.Function][]returnCase
	replay  *replay
	frames  map[*ssa.Function]bindings
}

type returnCase struct {
	args    arguments
	results []fact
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
		known:   make(map[*ssa.Function][]returnCase),
	}
}

func (p bindings) result(v ssa.Value) fact {
	slot := 0
	if x, ok := v.(*ssa.Extract); ok {
		v, slot = x.Tuple, x.Index
	}

	call, ok := v.(*ssa.Call)
	if !ok {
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

	if p.returns == nil {
		return fact{}
	}

	fn := p.returns.resolve(call)
	if fn == nil || slot >= fn.Signature.Results().Len() {
		return fact{}
	}

	args := make(arguments, len(fn.Params))
	for i, arg := range call.Call.Args {
		args[i] = p.get(arg)
	}

	return p.returns.read(fn, args, slot)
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
	} else {
		clear(env.values)
		clear(env.locals)
	}

	env.returns = cache

	return env
}

func (cache *returnFacts) read(fn *ssa.Function, args arguments, slot int) fact {
	cases := cache.known[fn]
	for _, c := range cases {
		if args.same(c.args) {
			return c.results[slot]
		}
	}

	if cache.active[fn] || len(cache.active) >= cache.limit || len(cases) >= cache.limit ||
		cache.replay != nil && !cache.replay.spend(len(fn.Blocks)) {
		return fact{}
	}

	cache.active[fn] = true
	out := args.bind(fn, cache.frame(fn)).normalReturns(fn)
	delete(cache.active, fn)

	cache.known[fn] = append(cases, returnCase{args, out})

	return out[slot]
}

// Keep each tuple slot independent. Any unknown or different return for
// that slot vetoes its proof, even if the remaining results agree.
func (p bindings) normalReturns(fn *ssa.Function) []fact {
	out := make([]fact, fn.Signature.Results().Len())
	first := true
	linear := fn.Recover == nil

	walkBlocks(fn, nil, func(last ssa.Instruction) outcome {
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

		for i, v := range ret.Results {
			if first {
				out[i] = values.get(v)
			} else if out[i].known() {
				out[i] = out[i].common(values.get(v))
			}
		}

		first = false

		return 0
	})

	return out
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
