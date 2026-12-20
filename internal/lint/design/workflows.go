package design

import (
	"cmp"
	"go/ast"
	"go/token"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"golang.org/x/tools/go/ssa"
)

const (
	workflowStages = 3
	workflowDepth  = 2
	workflowFanout = 32
	workflowFields = 2
	workflowCalls  = 2
)

type workflowPair struct {
	left, right *workflowBody
}

// A helper can have a longer failure path than its success path. Include
// the permitted exits in the cache key so each caller gets a valid match.
type pathSet uint16

const allPaths pathSet = (1 << workflowPaths) - 1

type comparison struct {
	workflowPair
	a, b pathSet
}

type workflowMatch struct {
	a, b workflowPath
	workflowPair
	rows  []workflowRow
	score int
}

// A row is either one shared operation, a pair of different helper
// calls whose own operations follow, or a gap on one side.
type workflowRow struct {
	a, b *workflowStep
}

func (r workflowRow) common() bool {
	return r.a != nil && r.b != nil && r.a.action == r.b.action
}

type workflowSearch struct {
	program *deadcode.Program
	bodies  map[*ssa.Function]*workflowBody
	cache   [workflowDepth + 1]map[comparison]*workflowMatch
}

func (d *index) workflows() []edit {
	search := workflowSearch{program: d.program, bodies: make(map[*ssa.Function]*workflowBody)}
	for i := range search.cache {
		search.cache[i] = make(map[comparison]*workflowMatch)
	}

	decls := make(map[*ast.FuncDecl]*workflowBody)

	for _, owner := range d.functions {
		fn := owner.routine.Function
		if len(fn.Blocks) > 0 && len(fn.Blocks) <= workflowBlocks {
			b := &workflowBody{owner: owner}
			decls[owner.fn], search.bodies[fn] = b, b
		}
	}

	search.link()

	pairs := search.seeds(d.fields, decls)
	if len(pairs) == 0 {
		return nil
	}

	var matches []*workflowMatch

	for depth := 0; depth <= workflowDepth; depth++ {
		next := make(map[workflowPair]bool)

		for pair := range pairs {
			if !pair.related() {
				continue
			}

			m := search.compare(comparison{pair, allPaths, allPaths}, workflowDepth)
			if m.substantial() {
				matches = append(matches, m)
			}

			if depth < workflowDepth && m != nil {
				pair.callers(next)
			}
		}

		pairs = next
	}

	// Prefer a complete dispatch-to-effect chain over its repeated suffix.
	slices.SortFunc(matches, func(a, b *workflowMatch) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(a.left.owner.key, b.left.owner.key),
			cmp.Compare(a.right.owner.key, b.right.owner.key),
		)
	})

	return search.proposals(matches)
}

// Start at the state being changed, not a popular operation such as
// printing a diagnostic. The usage index already resolves each field
// to its declaring type and separates explicit writes from literals.
func (s *workflowSearch) seeds(
	fields map[string]deadcode.Field,
	decls map[*ast.FuncDecl]*workflowBody,
) map[workflowPair]bool {
	pairs := make(map[workflowPair]bool)

	common := make(map[workflowPair]int)
	for _, field := range fields {
		meet(common, pairs, workflowFieldSites(field, decls), workflowFields)
	}

	// A repeated protocol can also be expressed entirely by calls. Index
	// direct clients of each operation once. Do not compare every pair of
	// functions, or let a single popular helper generate a quadratic pass.
	clear(common)

	for _, operation := range s.bodies {
		if len(operation.parents) > 1 && len(operation.parents) <= workflowFanout {
			meet(common, pairs, slices.Collect(maps.Keys(operation.parents)), workflowCalls)
		}
	}

	return pairs
}

func meet(
	common map[workflowPair]int,
	pairs map[workflowPair]bool,
	clients []*workflowBody,
	threshold int,
) {
	if len(clients) > workflowFanout {
		return
	}

	for i, a := range clients {
		for _, b := range clients[i+1:] {
			pair := orderedWorkflow(a, b)

			common[pair]++
			if common[pair] >= threshold {
				pairs[pair] = true
			}
		}
	}
}

func workflowFieldSites(
	field deadcode.Field,
	decls map[*ast.FuncDecl]*workflowBody,
) []*workflowBody {
	var writers []*workflowBody

	for _, site := range field.Sites {
		b := decls[site.Func]
		if b == nil || site.Test || site.Selector == nil || site.InClosure {
			continue
		}

		if b.writes == nil {
			b.writes = make(map[token.Pos]string)
		}

		b.writes[site.Selector.Sel.Pos()] = "." + site.Selector.Sel.Name + " on " + field.Owner.String()
		if len(writers) <= workflowFanout && !slices.Contains(writers, b) {
			writers = append(writers, b)
		}
	}

	return writers
}

func orderedWorkflow(a, b *workflowBody) workflowPair {
	if a.owner.key > b.owner.key {
		return workflowPair{b, a}
	}

	return workflowPair{a, b}
}

func (s *workflowSearch) link() {
	for fn, b := range s.bodies {
		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				call, ok := ins.(*ssa.Call)
				if !ok {
					continue
				}

				callee := s.bodies[s.program.Scenarios.Callee(call)]
				if callee == nil || callee == b {
					continue
				}

				if b.calls == nil {
					b.calls = make(map[*ssa.Call]*workflowBody)
				}

				b.calls[call] = callee
				if callee.parents == nil {
					callee.parents = make(map[*workflowBody]bool)
				}

				callee.parents[b] = true
			}
		}
	}
}

func (p workflowPair) callers(next map[workflowPair]bool) {
	if len(p.left.parents)*len(p.right.parents) > workflowFanout {
		return
	}

	for a := range p.left.parents {
		for b := range p.right.parents {
			if a != b {
				next[orderedWorkflow(a, b)] = true
			}
		}
	}
}

func (s *workflowSearch) compare(pair comparison, depth int) *workflowMatch {
	cache := s.cache[depth]
	if m, ok := cache[pair]; ok {
		return m
	}

	var best *workflowMatch

	// Most pairs of paths are discarded. Keep the winning alignment
	// intact and reuse the other row buffer for the next comparison.
	trial := &workflowMatch{workflowPair: pair.workflowPair}
	for i, a := range pair.left.paths {
		if pair.a&(1<<i) == 0 {
			continue
		}

		for j, b := range pair.right.paths {
			if pair.b&(1<<j) == 0 {
				continue
			}

			trial.a, trial.b = a, b

			trial.rows, trial.score = trial.rows[:0], 0
			if s.align(trial, a.steps, b.steps, depth) &&
				(best == nil || trial.score > best.score) {
				trial, best = best, trial
				if trial == nil {
					trial = &workflowMatch{workflowPair: pair.workflowPair}
				}
			}
		}
	}

	cache[pair] = best

	return best
}

// Match common operations in control-flow order. Unique work can occur
// anywhere between them. A shared operation moved across another is
// not an ordered match. Descend only between the same two anchors.
func (s *workflowSearch) align(m *workflowMatch, a, b []*workflowStep, depth int) bool {
	left, right := 0, 0
	local := false

	for i, step := range a {
		if !step.anchor || !m.right.anchors[step.action] {
			continue
		}

		same := func(other *workflowStep) bool { return other.anchor && other.action == step.action }

		j := slices.IndexFunc(b[right:], same)
		if j < 0 {
			if slices.ContainsFunc(b[:right], same) {
				return false
			}

			continue
		}

		j += right
		s.gap(m, a[left:i], b[right:j], depth)
		m.rows = append(m.rows, workflowRow{step, b[j]})
		local = true
		m.score++

		left, right = i+1, j+1
	}

	if local {
		s.gap(m, a[left:], b[right:], depth)
	}

	return local
}

func (s *workflowSearch) gap(m *workflowMatch, a, b []*workflowStep, depth int) {
	start := 0

	for i, x := range a {
		child, at := s.child(m, x, b, depth)
		if child == nil {
			continue
		}

		m.variants(a[start:i], b[:at])
		m.rows = append(m.rows, workflowRow{x, b[at]})
		m.rows = append(m.rows, child.rows...)
		m.score += child.score
		start, b = i+1, b[at+1:]
	}

	m.variants(a[start:], b)
}

// Check errors, collection operations and variants only after anchoring
// helper calls. An error check before a helper is different from one
// after it and must not prevent comparing the helpers themselves.
func (m *workflowMatch) variants(a, b []*workflowStep) {
	for _, x := range a {
		if !x.anchor && x.action != "" {
			i := slices.IndexFunc(b, func(y *workflowStep) bool { return x.action == y.action })
			if i >= 0 {
				m.rightOnly(b[:i])
				m.rows = append(m.rows, workflowRow{x, b[i]})
				b = b[i+1:]

				continue
			}
		}

		m.rows = append(m.rows, workflowRow{a: x})
	}

	m.rightOnly(b)
}

func (m *workflowMatch) rightOnly(steps []*workflowStep) {
	for _, step := range steps {
		m.rows = append(m.rows, workflowRow{b: step})
	}
}

func (s *workflowSearch) child(
	parent *workflowMatch,
	x *workflowStep,
	b []*workflowStep,
	depth int,
) (*workflowMatch, int) {
	left := parent.left.called(x)
	if depth == 0 || left == nil {
		return nil, 0
	}

	var best *workflowMatch

	at := 0

	for j, y := range b {
		right := parent.right.called(y)
		if right == nil || right == left {
			continue
		}

		pair := workflowPair{left, right}
		if !pair.related() {
			continue
		}

		key := comparison{
			workflowPair: pair,
			a:            s.allowed(parent.a, x, left),
			b:            s.allowed(parent.b, y, right),
		}
		if key.a == 0 || key.b == 0 {
			continue
		}

		m := s.compare(key, depth-1)
		if m != nil && (best == nil || m.score > best.score) {
			best, at = m, j
		}
	}

	return best, at
}

func (b *workflowBody) called(step *workflowStep) *workflowBody {
	call, _ := step.ins.(*ssa.Call)
	return b.calls[call]
}

func (s *workflowSearch) allowed(
	parent workflowPath,
	step *workflowStep,
	child *workflowBody,
) pathSet {
	call := step.ins.(*ssa.Call)
	if choices, ok := parent.allowed[call]; ok {
		return choices
	}

	// The same invocation occurs on several paths. Bind each child exit
	// once, then compare the caller conditions using that same binding.
	paths := s.bodies[call.Parent()].paths
	for _, outer := range paths {
		outer.allowed[call] = 0
	}

	for i, path := range child.paths {
		permits := s.program.Scenarios.CompatibleExit(call, path.exit, path.choices)
		if permits == nil {
			continue
		}

		for _, outer := range paths {
			if slices.Contains(outer.steps, step) && permits(outer.choices) {
				outer.allowed[call] |= 1 << i
			}
		}
	}

	return parent.allowed[call]
}

// Evaluate the caller's arguments and the helper's possible exits only
// after finding a shared operation. Most pairs have no common step.
func (p workflowPair) related() bool {
	if p.left.parents[p.right] || p.right.parents[p.left] {
		return false
	}

	p.left.trace()
	p.right.trace()

	for key := range p.left.anchors {
		if p.right.anchors[key] {
			return true
		}
	}

	return false
}

func (r workflowRow) anchored() bool {
	return r.common() && r.a.anchor && r.b.anchor
}

// A few matching calls in long, different workflows are incidental.
// Require at least half the operations in the two paths to align. Each
// matched operation accounts for one operation in each implementation.
func (m *workflowMatch) sharedCore() bool {
	common, other := 0, 0

	for _, r := range m.rows {
		// Returning a result is structural, not a shared operation.
		if _, ok := cmp.Or(r.a, r.b).ins.(*ssa.Return); ok {
			continue
		}

		if r.common() {
			common += 2
			continue
		}

		if r.a != nil {
			other++
		}

		if r.b != nil {
			other++
		}
	}

	return common >= other
}

func (m *workflowMatch) substantial() bool {
	if m == nil || m.score < workflowStages || !m.sharedCore() {
		return false
	}

	fields := make(map[string]bool)
	calls := make(map[*ssa.Function]bool)
	bodies := make(map[*ssa.Function]bool)

	for _, r := range m.rows {
		if !r.anchored() {
			continue
		}

		switch r.a.ins.(type) {
		case *ssa.Call:
			calls[r.a.call] = true
		case *ssa.Store:
			fields[r.a.action] = true
		}

		bodies[r.a.ins.Parent()] = true
	}

	if len(bodies) <= 1 || len(calls) < workflowCalls {
		return false
	}

	return len(fields) >= workflowFields || len(calls) >= workflowStages && m.connected()
}

// In a call-only protocol, require an actual result to be consumed by
// the same later operation on both paths. Matching a series of method
// names on unrelated receivers would group independent work.
func (m *workflowMatch) connected() bool {
	paired := make(map[*ssa.Call]*ssa.Call)

	for _, row := range m.rows {
		if !row.anchored() {
			continue
		}

		left, ok := row.a.ins.(*ssa.Call)

		right, other := row.b.ins.(*ssa.Call)
		if !ok || !other || len(left.Call.Args) != len(right.Call.Args) {
			continue
		}

		for i, arg := range left.Call.Args {
			a, output := producedBy(arg)

			b, slot := producedBy(right.Call.Args[i])
			if a != nil && b != nil && output == slot && paired[a] == b {
				return true
			}
		}

		paired[left] = right
	}

	return false
}

func producedBy(v ssa.Value) (*ssa.Call, int) {
	slot := 0
	if part, ok := v.(*ssa.Extract); ok {
		slot = part.Index
		v = part.Tuple
	}

	call, _ := v.(*ssa.Call)

	return call, slot
}
