package design

import (
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Each lane is one real path through one implementation. Keep the
// unaligned operations, including calls to helpers, for the edit plan.
type workflowLane struct {
	root         *workflowBody
	path, shared []*workflowStep
	edges        []workflowLink
	output       *workflowOutput
}

type workflowFamily struct {
	members            []workflowLane
	links              []workflowLink
	reuse              []workflowReuse
	classes            workflowClasses
	state              bool
	best, worst, total int
}

// Two ways of identifying the same work: a result reaches the same
// input of a later call, or different helpers update the same state.
// An ordinary literal initialization is never a state change.
func newFamily(a, b workflowLane) *workflowFamily {
	missing := a.unmatched()
	if !a.substantial() {
		return nil
	}

	calls, fields := map[string]bool{}, map[string]bool{}

	for i, step := range a.shared {
		if !step.anchor || !b.shared[i].anchor {
			continue
		}

		switch step.ins.(type) {
		case ssa.CallInstruction:
			calls[step.action] = true
		case *ssa.Store:
			fields[step.action] = true
		}
	}

	if len(calls) < workflowCalls {
		return nil
	}

	classes, _ := a.traceInputs(nil)

	f := &workflowFamily{
		members: []workflowLane{a}, classes: classes, links: a.edges,
		best: missing, worst: missing, total: missing,
		state: len(fields) >= workflowFields && a.crossesHelpers(),
	}

	if !f.add(b) {
		return nil
	}

	return f
}

// Require at least half the operations in the family to be common.
// Each member must also meet that threshold with at least one peer.
// Recompute both conditions when projecting to a smaller set of steps.
// Returns and expanded call boundaries are not separate operations.
func (l workflowLane) unmatched() int {
	delta, next := 0, 0
	for _, step := range l.path {
		aligned := next < len(l.shared) && step == l.shared[next]
		if aligned {
			next++
		}

		if _, exit := step.ins.(*ssa.Return); exit || step.exit != nil {
			continue
		}

		if aligned {
			delta--
		} else {
			delta++
		}
	}

	return delta
}

func (l workflowLane) crossesHelpers() bool {
	var fn *ssa.Function

	for _, step := range l.shared {
		if step.anchor {
			if fn != nil && step.owner() != fn {
				return true
			}

			fn = step.owner()
		}
	}

	return false
}

func (f *workflowFamily) add(l workflowLane) bool {
	if !f.members[0].output.matches(l.output) {
		return false
	}

	missing := l.unmatched()

	best, worst := min(f.best, missing), max(f.worst, missing)
	if missing+f.total > 0 || best+worst > 0 || !l.substantial() {
		return false
	}

	state := f.state && l.crossesHelpers()

	classes, reuse := l.traceInputs(f.classes)

	links := intersection(f.links, l.edges)
	if !state && !l.connected(links, reuse, 0, len(l.shared)) {
		return false
	}

	f.best, f.worst, f.total = best, worst, f.total+missing
	f.links, f.reuse, f.state, f.classes = links, reuse, state, classes
	f.members = append(f.members, l)

	return true
}

func intersection[T comparable](a, b []T) []T {
	return slices.DeleteFunc(
		slices.Clone(a),
		func(edge T) bool { return !slices.Contains(b, edge) },
	)
}

// Connect the actual call sites before counting distinct operations.
// Repeated calls to one function can process entirely unrelated data.
type workflowComponent struct {
	parent  *workflowComponent
	result  bool
	actions map[string]bool
}

func (group *workflowComponent) root() *workflowComponent {
	for group.parent != nil {
		group = group.parent
	}

	return group
}

func (group *workflowComponent) join(peer *workflowComponent) *workflowComponent {
	a, b := group.root(), peer.root()
	if a != b {
		b.parent = a
	}

	a.result = a.result || b.result

	return a
}

func (group *workflowComponent) include(action string) bool {
	root := group.root()
	if !root.result {
		return false
	}

	if root.actions == nil {
		root.actions = map[string]bool{}
	}

	root.actions[action] = true

	return len(root.actions) == workflowStages
}

// Find one connected set of three distinct calls with a result handoff.
// State writes also carry inputs for reporting, but cannot supply a call.
func (l workflowLane) connected(links []workflowLink, reuse []workflowReuse, first, end int) bool {
	if len(links) == 0 {
		return false
	}

	groups := make([]workflowComponent, end)
	for _, link := range links {
		if link.from < first || link.to >= end {
			continue
		}

		if _, call := l.shared[link.to].ins.(ssa.CallInstruction); call {
			groups[link.from].join(&groups[link.to]).result = true
		}
	}

	for _, e := range reuse {
		if e.first.step >= first && e.second.step < end {
			groups[e.first.step].join(&groups[e.second.step])
		}
	}

	for i := first; i < end; i++ {
		if groups[i].include(l.shared[i].action) {
			return true
		}
	}

	return false
}

func (l workflowLane) project(columns []int) workflowLane {
	shared := make([]*workflowStep, len(columns))
	for i, k := range columns {
		shared[i] = l.shared[k]
	}

	if len(shared) != len(l.shared) {
		l.output = nil
	}

	l.shared = shared
	l.edges = nil

	return l
}

// The common implementation B of A/B and B/C must use the same
// instructions on both paths. Agreement on names alone cannot justify
// a merge, nor can two different pairs of operations in B.
func (l workflowLane) intersect(other workflowLane) ([]int, []int) {
	var left, right []int

	j := 0
	for i, s := range l.shared {
		at := slices.IndexFunc(other.shared[j:], func(t *workflowStep) bool {
			return t.ins == s.ins && t.action == s.action
		})
		if at != -1 {
			j += at

			left, right = append(left, i), append(right, j)
			j++
		}
	}

	return left, right
}

// When narrowing would lose the last common dependency, leave the
// other pair available for its own family. Never infer A/C from A/B
// and B/C unless every member shares the same protocol.
func (f *workflowFamily) join(current, common, candidate workflowLane) bool {
	old, other := current.intersect(common)
	if len(old) < workflowStages {
		return false
	}

	candidate = candidate.project(other)
	if len(old) == len(current.shared) {
		return f.add(candidate)
	}

	reduced := newFamily(f.members[0].project(old), f.members[1].project(old))
	if reduced == nil {
		return false
	}

	for _, member := range f.members[2:] {
		if !reduced.add(member.project(old)) {
			return false
		}
	}

	if !reduced.add(candidate) {
		return false
	}

	*f = *reduced

	return true
}

type workflowNeighbors struct {
	edges  map[*workflowBody][]*workflowMatch
	joined map[*workflowMatch]bool
}

func (neighbors workflowNeighbors) extend(f *workflowFamily) {
	seen := map[*workflowBody]bool{f.members[0].root: true, f.members[1].root: true}
	// Joining a candidate appends another set of edges to explore.
	for i := 0; i != len(f.members); i++ {
		root := f.members[i].root
		for _, m := range neighbors.edges[root] {
			// An edge already used elsewhere may still connect this family.
			if seen[m.left] && seen[m.right] {
				continue
			}

			common, candidate := m.aligned()
			if root == m.right {
				common, candidate = candidate, common
			}

			if f.join(f.members[i], common, candidate) {
				seen[candidate.root] = true
				neighbors.joined[m] = true
			}
		}
	}
}

// Mark operations, not their enclosing declarations. Another workflow
// in the same function can have a different set of consumers.
type workflowCoverage map[ssa.Instruction][]*workflowFamily

// A family is covered only if a single other family includes every site.
// Overlapping matches can both contain an operation, so a new match must
// not erase an earlier membership.
func (c workflowCoverage) containing(lanes ...workflowLane) []*workflowFamily {
	var common []*workflowFamily

	for _, l := range lanes {
		for _, step := range l.shared {
			if !step.anchor {
				continue
			}

			if common == nil {
				common = c[step.ins]
			} else {
				common = intersection(common, c[step.ins])
			}

			if len(common) == 0 {
				return nil
			}
		}
	}

	return common
}

func (s *workflowSearch) proposals(matches []*workflowMatch) []edit {
	neighbors := workflowNeighbors{
		edges:  make(map[*workflowBody][]*workflowMatch),
		joined: make(map[*workflowMatch]bool),
	}
	for _, m := range matches {
		neighbors.edges[m.left] = append(neighbors.edges[m.left], m)
		neighbors.edges[m.right] = append(neighbors.edges[m.right], m)
	}

	covered := make(workflowCoverage)

	var families []*workflowFamily

	for _, m := range matches {
		if neighbors.joined[m] {
			continue
		}

		neighbors.joined[m] = true

		a, b := m.aligned()
		if len(covered.containing(a, b)) > 0 {
			continue
		}

		f := newFamily(a, b)
		neighbors.extend(f)

		if len(f.members) > 2 && len(covered.containing(f.members...)) > 0 {
			continue
		}

		covered.add(f)
		families = append(families, f)
	}

	// Match coverage and edit coverage differ. For example, two
	// callers can also share an operation after building a record, yet
	// the best extraction can be exactly the same record as in ten callers.
	slices.SortStableFunc(
		families,
		func(a, b *workflowFamily) int { return len(b.members) - len(a.members) },
	)

	var edits []edit

	chosen := make(workflowCoverage)

	for _, f := range families {
		if len(covered.containing(f.members...)) != 1 {
			continue
		}

		e := s.proposal(f)

		w := e.plan.Workflow
		if w.FirstStep == 0 || chosen.selectRegion(f, w.FirstStep-1, w.LastStep) {
			edits = append(edits, e)
		}
	}

	markWorkflowOverlaps(edits)

	return edits
}

func (c workflowCoverage) selectRegion(f *workflowFamily, first, end int) bool {
	region := &workflowFamily{members: slices.Clone(f.members)}
	for i, l := range region.members {
		region.members[i].shared = l.shared[first:end]
	}

	for _, other := range c.containing(region.members...) {
		if len(other.members) > len(region.members) && other.includes(region.members) {
			return false
		}
	}

	c.add(region)

	return true
}

// Shared anchors can still surround different checks. Suppress a
// smaller plan only when every selected step is already represented.
func (f *workflowFamily) includes(members []workflowLane) bool {
	for _, l := range members {
		if !slices.ContainsFunc(f.members, func(other workflowLane) bool {
			return other.root == l.root &&
				slices.EqualFunc(l.shared, other.shared, func(a, b *workflowStep) bool {
					return a.ins == b.ins && a.action == b.action && a.taken == b.taken
				})
		}) {
			return false
		}
	}

	return true
}

func (c workflowCoverage) add(f *workflowFamily) {
	for _, member := range f.members {
		for _, step := range member.shared {
			active := c[step.ins]
			if step.anchor && (len(active) == 0 || active[len(active)-1] != f) {
				c[step.ins] = append(active, f)
			}
		}
	}
}
