package sibling

import (
	"cmp"
	"fmt"
	"go/ast"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const (
	maxLabels     = 3
	helperLines   = 2 // signature and closing brace
	minSaving     = 3
	minStatements = 2
)

type family struct {
	reference region
	members   []region
	shared    []int
	added     Cost
	matching  []correspondence
	evidence  string
}

func (g *family) saving() int { return len(g.shared)*len(g.members) - g.added.Total() }

func (g *family) describe() observe.FunctionGroup {
	group := observe.FunctionGroup{
		Reference: g.reference.span(),
		Section:   !g.reference.whole(),
		Evidence:  g.evidence,
		Runs:      g.runs(),
	}
	for _, r := range g.members {
		group.Section = group.Section || !r.whole()
		group.Siblings = append(group.Siblings, r.span())
	}

	return group
}

func families(methods []sequence, pairs []pair, stats *observe.Comparisons) []Match {
	frequency := usage(methods)

	options := repeatedSections(methods, stats, frequency)
	for _, p := range pairs {
		left, right := &methods[p.left], &methods[p.right]

		if left.reserved || right.reserved {
			continue
		}

		o := opportunity{
			header: Cost{Lines: 1}, caller: Cost{Lines: 1},
			left: region{left, 0, len(left.rows)}, right: region{right, 0, len(right.rows)},
			alignment: align(*left, *right), score: p,
		}
		if o.distinctive(frequency) {
			options = append(options, o)
		}
	}

	slices.SortFunc(options, compareSavings)

	return selectFamilies(options)
}

func usage(methods []sequence) map[string]int {
	freq := make(map[string]int)
	for _, f := range methods {
		seen := make(map[string]bool)
		for _, step := range f.Steps {
			if step.Label != "" && !seen[step.Label] {
				freq[step.Label]++
				seen[step.Label] = true
			}
		}
	}

	return freq
}

// Do not treat ubiquitous library operations as the only evidence for
// sharing code. At lower similarities require several independent anchors.
func (o *opportunity) distinctive(freq map[string]int) bool {
	const (
		closeMatch = 70
		minCommon  = 2
	)

	// Do not reward wrapping one large call or literal onto more lines.
	if len(o.statements) < minStatements || len(o.rows) <= o.cost() || len(o.rows) < seedLines {
		return false
	}

	slices.SortFunc(
		o.common,
		func(x, y string) int { return cmp.Or(cmp.Compare(freq[x], freq[y]), cmp.Compare(x, y)) },
	)
	o.common = slices.Compact(o.common)
	distinct := 0

	for _, name := range o.common {
		if freq[name] <= maxBucket {
			distinct++
		}
	}

	if distinct >= minCommon {
		return true
	}

	if distinct > 0 && o.score.detail >= closeMatch {
		return true
	}

	return o.uniformTemplate()
}

// A fully aligned operation sequence can expose the same algorithm
// repeated across types even when all the names change.
func (o *opportunity) uniformTemplate() bool {
	const minDetailPercent = 80

	return o.score.shape == percent && o.score.detail >= minDetailPercent &&
		len(o.rows) >= MinLines &&
		o.gaps == 0 &&
		len(o.conflicts) == 0
}

func compareSavings(a, b opportunity) int {
	return cmp.Or(cmp.Compare(len(b.rows)-b.cost(), len(a.rows)-a.cost()),
		cmp.Compare(b.score.detail, a.score.detail),
		cmp.Compare(b.score.shape, a.score.shape),
		cmp.Compare(a.left.fn.index, b.left.fn.index), cmp.Compare(a.left.start, b.left.start),
		cmp.Compare(a.right.fn.index, b.right.fn.index), cmp.Compare(a.right.start, b.right.start),
		cmp.Compare(b.left.end, a.left.end), cmp.Compare(b.right.end, a.right.end))
}

type occupied map[*sequence][]region

func (used occupied) overlaps(r region) bool {
	for _, other := range used[r.fn] {
		if r.start < other.end && other.start < r.end {
			return true
		}
	}

	return false
}

// Rank complete groups, so a short repeated sequence can pay for a
// helper across many callers even when a single pair would save little.
func selectFamilies(options []opportunity) []Match {
	byReference := make(map[region][]opportunity)

	var order []region

	for _, o := range options {
		if len(byReference[o.left]) == 0 {
			order = append(order, o.left)
		}

		byReference[o.left] = append(byReference[o.left], o)
	}

	var groups []*family

	for _, ref := range order {
		g := assemble(ref, byReference[ref], nil)
		if g.saving() >= minSaving {
			groups = append(groups, g)
		}
	}

	slices.SortStableFunc(
		groups,
		func(a, b *family) int { return cmp.Compare(b.saving(), a.saving()) },
	)

	used := make(occupied)
	owners := make(map[*ast.FuncDecl]*family)

	var selected []*family

	for _, g := range groups {
		if used.overlaps(g.reference) {
			continue
		}

		if slices.ContainsFunc(g.members, used.overlaps) {
			g = assemble(g.reference, byReference[g.reference], used)
			if g.saving() < minSaving {
				continue
			}
		}

		selected = append(selected, g)
		for _, r := range append(slices.Clone(g.members), g.reference) {
			used[r.fn] = append(used[r.fn], r)
			if r.whole() {
				owners[r.fn.Decl] = g
			}
		}
	}

	return joinCallers(selected, owners)
}

// All members match the reference directly. Only lines common to every
// member count. Adding a copy must improve the saving for the whole group.
func assemble(ref region, options []opportunity, used occupied) *family {
	g := &family{reference: ref, added: options[0].header}

	var statements []int

	local := make(occupied)
	for _, o := range options {
		if used.overlaps(o.right) || local.overlaps(o.right) {
			continue
		}

		// Do not let a third copy shrink the common code to a
		// single call spread over several lines.
		common := intersection(statements, o.statements)
		if len(common) < minStatements {
			continue
		}

		shared := intersection(g.shared, o.rows)

		added := g.added.Add(Cost{Lines: o.cost(), Result: o.caller.Result})
		if len(shared) < seedLines || len(shared)*(len(g.members)+1)-added.Total() <= g.saving() {
			continue
		}

		if len(g.members) == 0 {
			g.evidence = o.reason()
		}

		g.shared, g.added, statements = shared, added, common
		g.members = append(g.members, o.right)
		g.matching = append(g.matching, correspondence{o.rows, o.peers})
		local[o.right.fn] = append(local[o.right.fn], o.right)
	}

	if len(g.members) > 1 {
		g.evidence = fmt.Sprintf(
			"%d lines match across all %d implementations. For the first pair, %s",
			len(g.shared),
			1+len(g.members),
			g.evidence,
		)
	}

	return g
}

func (o opportunity) reason() string {
	a := o.alignment

	text := fmt.Sprintf(
		"%d lines share an operation pattern",
		len(a.rows),
	)
	if len(a.common) > 0 {
		text += ". Both use " + strings.Join(a.common[:min(maxLabels, len(a.common))], ", ")
	}

	if o.left.fn.Signature != o.right.fn.Signature {
		text += ". Signatures differ"
	}

	if len(a.conflicts) > 0 {
		text += ". Local inputs differ"
	}

	switch {
	case len(a.differences) > 0:
		text += ". Compare " + strings.Join(
			a.differences[:min(maxLabels, len(a.differences))],
			", ",
		)
	case len(a.substitutions) == 1:
		text += ". One value varies"
	case len(a.substitutions) > 1:
		text += fmt.Sprintf(". %d values vary", len(a.substitutions))
	}

	if a.gaps == 1 {
		text += ". One gap in the common sequence"
	} else if a.gaps > 1 {
		text += fmt.Sprintf(". %d gaps in the common sequence", a.gaps)
	}

	return text
}

// Join pairs only when corresponding call sites invoke distinct members of
// the same second family. A common library call cannot connect groups.
func joinCallers(groups []*family, owners map[*ast.FuncDecl]*family) []Match {
	var matches []Match

	visited := make(map[*family]bool)
	roots, links := linkedHelpers(groups, owners)

	for _, root := range append(roots, groups...) {
		if visited[root] {
			continue
		}

		match := Match{
			Target:           root.members[0].fn.Decl,
			ReferencePackage: root.reference.fn.Package,
			Evidence:         root.evidence,
		}
		if !root.members[0].whole() {
			match.Start = root.members[0].position()
		}

		queue := []*family{root}
		for len(queue) > 0 {
			current := queue[0]
			queue = queue[1:]

			if visited[current] {
				continue
			}

			visited[current] = true
			match.Groups = append(match.Groups, current.describe())
			match.Matched += len(current.shared) * len(current.members)
			match.Added += current.added.Total()
			queue = append(queue, links[current]...)
		}

		matches = append(matches, match)
	}

	return matches
}

func linkedHelpers(
	groups []*family,
	owners map[*ast.FuncDecl]*family,
) ([]*family, map[*family][]*family) {
	called := make(map[*family]bool)
	links := make(map[*family][]*family)

	for _, group := range groups {
		for a, b := range group.calls {
			target := owners[a]
			if target != nil && target != group && target == owners[b] {
				links[group] = append(links[group], target)
				called[target] = true
			}
		}
	}

	// Start at roots. A second pass also handles recursive components.
	roots := make([]*family, 0, len(groups))
	for _, g := range groups {
		if !called[g] {
			roots = append(roots, g)
		}
	}

	return roots, links
}
