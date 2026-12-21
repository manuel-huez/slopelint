package sharing

import (
	"cmp"
	"go/ast"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

const (
	maxStatements  = 12
	minNodes       = 16
	minWindowLines = 3
	minCopies      = 2
)

// The fingerprint nominates complete statements for either reuse or
// extraction. Never use a matching key as evidence of equal behavior.
type fingerprint struct {
	hash   uint64
	length int
	whole  bool
}

func (f *fingerprint) add(s Statement) {
	const prime = 16777619

	f.hash = f.hash*prime ^ s.Key
	f.length++
}

type window struct {
	block *Block
	stmts []Statement
	whole bool
}

type cluster struct {
	members []window
	size    int
}

func (w window) fingerprint() (fingerprint, int) {
	k, size := fingerprint{whole: w.whole}, 0
	for _, st := range w.stmts {
		k.add(st)
		size += st.Nodes
	}

	return k, size
}

func (b *Block) windows(p rewrite.Package, add func(fingerprint, window, int)) {
	if b.top() && supported(p.TypesInfo.Defs[b.Decl.Name].(*types.Func).Signature()) {
		w := window{b, b.Statements, true}
		if k, size := w.fingerprint(); size <= maxNodes {
			add(k, w, size)
		}
	}

	for i := range b.Statements {
		k, size := fingerprint{}, 0
		for j, st := range b.Statements[i:] {
			size += st.Nodes
			if st.Exits || size > maxNodes || j >= maxStatements {
				break
			}

			k.add(st)

			if size >= minNodes && (j > 0 || structured(st.Node)) {
				add(k, window{b, b.Statements[i : i+j+1], false}, size)
			}
		}
	}
}

func (x *index) windows(p rewrite.Package, owners map[fingerprint][]*template) []cluster {
	var groups []cluster

	seen := map[fingerprint]int{}

	add := func(k fingerprint, w window, size int) {
		if len(owners[k]) <= maxMembers {
			for _, t := range owners[k] {
				x.match(t, w)
			}
		}

		i, ok := seen[k]
		if !ok {
			i = len(groups)
			seen[k] = i

			groups = append(groups, cluster{size: size})
		}

		g := &groups[i]
		if len(g.members) <= maxMembers {
			g.members = append(g.members, w)
		}
	}
	for _, b := range x.blocks[p.TypesPkg] {
		b.windows(p, add)
	}

	groups = slices.DeleteFunc(groups, func(g cluster) bool {
		if len(g.members) > maxMembers {
			x.stats.Limited++
		}

		return len(g.members) < minCopies || len(g.members) > maxMembers
	})
	// Prefer the most repeated work, then the longest single region.
	slices.SortStableFunc(groups, func(a, b cluster) int {
		return cmp.Or(
			cmp.Compare(b.size*(len(b.members)-1), a.size*(len(a.members)-1)),
			cmp.Compare(b.size, a.size),
		)
	})

	return groups
}

func (b *Block) top() bool { return b.Decl.Body.List[0] == b.Statements[0].Node }

func structured(stmt ast.Stmt) bool {
	switch stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.IfStmt, *ast.SwitchStmt:
		return true
	}

	return false
}

func (w window) site() Site {
	if w.whole {
		return Site{Decl: w.block.Decl}
	}

	return Site{w.block.Decl, w.stmts[0].Node.Pos(), w.stmts[len(w.stmts)-1].Node.End()}
}

func (x *index) describe(w window, p rewrite.Package) *pattern {
	fn := w.block.Decl
	if w.whole {
		if !eligible(p, fn) {
			return nil
		}

		b := scope(p, fn)
		b.arguments(p.TypesInfo.Defs[fn.Name].(*types.Func).Signature())

		return b.describe()
	}

	site := w.site()

	f := p.FSet.File(site.Start)
	if f.Line(site.End-1)-f.Line(site.Start)+1 < minWindowLines {
		return nil
	}

	s := x.section(w.block, w.stmts)
	if s == nil {
		return nil
	}

	x.stats.Sections++
	s.pattern.signature = types.NewSignatureType(
		nil,
		nil,
		nil,
		nil,
		types.NewTuple(s.outputs...),
		false,
	)

	return s.pattern
}

type occupied map[*ast.FuncDecl][]Site

func (taken occupied) overlaps(s Site) bool {
	for _, other := range taken[s.Decl] {
		if !s.Start.IsValid() || !other.Start.IsValid() ||
			s.Start < other.End && s.End > other.Start {
			return true
		}
	}

	return false
}

func (taken occupied) mark(sites []Site) {
	for _, s := range sites {
		taken[s.Decl] = append(taken[s.Decl], s)
	}
}

func (x *index) extract(p rewrite.Package, groups []cluster, taken occupied) []Match {
	var matches []Match

	names := map[string]bool{}

	for _, g := range groups {
		if x.checks[p.TypesPkg] >= maxChecks {
			x.stats.Limited++
			break
		}

		var candidates []*pattern

		for _, w := range g.members {
			if taken.overlaps(w.site()) {
				continue
			}

			if m := x.describe(w, p); m != nil {
				candidates = append(candidates, m)
			}
		}

		for _, group := range groupPatterns(p, candidates) {
			group = taken.independent(group)
			if len(group) < minCopies {
				continue
			}

			x.stats.Pairs += len(group) - 1
			h := helper{search: &x.Search, members: group, used: maps.Clone(names)}

			edits := h.changes(p)
			if len(edits) == 0 {
				continue
			}

			if !x.reserve(p.TypesPkg) {
				return matches
			}

			if m, ok := h.check(p, edits); ok {
				matches = append(matches, m)
				names[m.Name] = true
				taken.mark(m.Members)
			}
		}
	}

	return matches
}

func (taken occupied) independent(patterns []*pattern) []*pattern {
	seen := occupied{}

	return slices.DeleteFunc(patterns, func(m *pattern) bool {
		if taken.overlaps(m.site) || seen.overlaps(m.site) {
			return true
		}

		seen[m.site.Decl] = append(seen[m.site.Decl], m.site)

		return false
	})
}
