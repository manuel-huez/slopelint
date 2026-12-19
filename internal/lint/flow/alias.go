package flow

import (
	"maps"
	"slices"
)

func aliasClosure(st state, key string) []string {
	seen := map[string]struct{}{key: {}}
	queue := []string{key}

	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]

		for peer := range st.aliases[current] {
			if _, ok := seen[peer]; ok {
				continue
			}

			seen[peer] = struct{}{}
			queue = append(queue, peer)
		}
	}

	return slices.Sorted(maps.Keys(seen))
}

func linkAlias(st state, left, right string) state {
	if left == right {
		return st
	}

	out := st.clone()
	addAliasEdge(&out, left, right)
	addAliasEdge(&out, right, left)

	return out
}

func addAliasEdge(st *state, left, right string) {
	if st.aliases == nil {
		st.aliases = make(map[string]map[string]struct{})
	}

	if st.aliases[left] == nil {
		st.aliases[left] = make(map[string]struct{})
	}

	st.aliases[left][right] = struct{}{}
}

func removeAliasPrefix(st *state, prefix string) {
	for key := range st.aliases {
		if !isSameOrChild(key, prefix) {
			continue
		}

		for peer := range st.aliases[key] {
			delete(st.aliases[peer], key)

			if len(st.aliases[peer]) == 0 {
				delete(st.aliases, peer)
			}
		}

		delete(st.aliases, key)
	}
}
