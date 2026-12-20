package flow

import (
	"maps"
	"slices"
	"strings"
)

// stateBudget is the most path states kept at one program point (-max-states).
// More states merge into one, which keeps only facts all paths share.
type stateBudget int

func (b stateBudget) normalize(states []state) []state {
	// Compare each state to at most the configured budget. Once it
	// overflows, every input must participate in the common facts.
	var out []state
	for _, st := range states {
		if slices.ContainsFunc(out, st.same) {
			continue
		}

		if len(out) >= int(b) {
			return []state{mergeStates(states)}
		}

		out = append(out, st)
	}

	return out
}

func (b stateBudget) normalizeLabeled(in map[string][]state) map[string][]state {
	if len(in) == 0 {
		return nil
	}

	out := make(map[string][]state, len(in))
	for label, states := range in {
		normalized := b.normalize(states)
		if len(normalized) == 0 {
			continue
		}

		out[label] = normalized
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func (s *state) copyFactsFrom(src state, lhs, rhs symbol) {
	for key, f := range src.facts {
		if key == rhs.key || isSameOrChild(key, rhs.key) {
			newKey := lhs.key + strings.TrimPrefix(key, rhs.key)
			s.facts[newKey] = f
		}
	}
}

// mergeStates needs at least one state.
func mergeStates(states []state) state {
	out := states[0].clone()
	for key := range out.facts {
		common := commonFact(states, key)
		if common.empty() {
			delete(out.facts, key)
		} else {
			out.facts[key] = common
		}
	}

	for _, other := range states[1:] {
		maps.DeleteFunc(out.bindings, func(key string, b resultBinding) bool {
			next, ok := other.bindings[key]
			return !ok || !b.same(next)
		})

		for key, peers := range out.aliases {
			maps.DeleteFunc(peers, func(peer string, _ struct{}) bool {
				_, ok := other.aliases[key][peer]
				return !ok
			})

			if len(peers) == 0 {
				delete(out.aliases, key)
			}
		}

		out.order = out.order.common(other.order)
	}

	return out
}

func commonFact(states []state, key string) fact {
	first := states[0].facts[key]

	out := fact{input: first.input}
	if first.input != nil && slices.ContainsFunc(states[1:], func(st state) bool {
		return st.facts[key].input != first.input
	}) {
		out.input = nil
	}

	same := true

	for _, st := range states {
		f := st.facts[key]
		if f.exact == nil {
			// A path that knows only exclusions bounds the set of possible
			// shared facts. Test its exclusions against every path, including
			// any that fixed the variable to a different exact value.
			out.not = maps.Clone(f.not)
			maps.DeleteFunc(out.not, func(value Scalar, _ evidence) bool {
				return slices.ContainsFunc(states, func(st state) bool {
					return !st.facts[key].excludes(value)
				})
			})

			return out
		}

		same = same && f.exact.value == first.exact.value
	}

	if same {
		out.exact = first.exact
	}

	return out
}

func (f fact) excludes(value Scalar) bool {
	if f.exact != nil {
		return f.exact.value != value
	}

	_, ok := f.not[value]

	return ok
}
