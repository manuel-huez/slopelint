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

	switch fn.FullName() {
	case "errors.New", "fmt.Errorf":
		return true
	}

	return false
}

// A direct call can decide a later branch without being safe to remove.
// These facts concern normal return values only. Never use them to treat
// a call as a pure operation in a proposed edit.
type returnFacts struct {
	lookup func(*ssa.Call) *ssa.Function
	limit  int
	active map[*ssa.Function]bool
	known  map[*ssa.Function][]returnCase
	replay *replay
}

type returnCase struct {
	args    arguments
	results []fact
}

func newReturnFacts(index suite, lookup Lookup, limit int) *returnFacts {
	return &returnFacts{
		limit: limit,
		lookup: func(call *ssa.Call) *ssa.Function {
			obj := staticFunc(call)
			if obj == nil {
				return nil
			}
			// Test helpers aren't in the production declaration index.
			if r := index[call.Call.StaticCallee()]; r != nil {
				return r.Function
			}

			return lookup.Stable(obj)
		},
		active: make(map[*ssa.Function]bool),
		known:  make(map[*ssa.Function][]returnCase),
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

func (cache *returnFacts) resolve(call *ssa.Call) *ssa.Function {
	fn := cache.lookup(call)

	if fn == nil || fn.Recover != nil || len(fn.Blocks) == 0 ||
		len(fn.Params) != len(call.Call.Args) ||
		fn.TypeParams().Len() != 0 ||
		fn.Signature.RecvTypeParams().Len() != 0 {
		return nil
	}

	return fn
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
	out := args.bind(fn, cache).normalReturns(fn)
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
