package observe

import (
	"go/types"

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

	if ErrorConstructor(staticFunc(call)) {
		return fact{NonNil: true}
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

	walkBlocks(fn, nil, func(last ssa.Instruction) (bool, bool) {
		switch x := last.(type) {
		case *ssa.If:
			return p.decide(x)
		case *ssa.Return:
			for i, v := range x.Results {
				if first {
					out[i] = p.get(v)
				} else if out[i].known() {
					out[i] = out[i].common(p.get(v))
				}
			}

			first = false
		}

		return false, false
	})

	return out
}
