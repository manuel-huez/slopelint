package design

import (
	"cmp"
	"go/ast"
	"go/token"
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
	root bool
}

type workflowMatch struct {
	a, b workflowPath
	workflowPair
	rows      []workflowRow
	score     int
	qualified bool
}

// A row is either one shared operation, a pair of different helper
// calls whose own operations follow, or a gap on one side.
type workflowRow struct {
	a, b *workflowStep
}

func (r workflowRow) common() bool {
	return r.a != nil && r.b != nil && r.a.action != "" && r.a.action == r.b.action
}

type workflowSearch struct {
	program   *deadcode.Program
	bodies    map[*ssa.Function]*workflowBody
	clients   map[string][]*workflowBody
	callbacks map[ssa.CallInstruction][]*workflowBody
	cache     [workflowDepth + 1]map[comparison]*workflowMatch
}

func (d *index) workflows() []edit {
	search := workflowSearch{program: d.program, bodies: make(map[*ssa.Function]*workflowBody)}
	for i := range search.cache {
		search.cache[i] = make(map[comparison]*workflowMatch)
	}

	decls := search.index(d.declarations, d.functions)

	pairs := search.seeds(d.fields, decls)
	if len(pairs) == 0 {
		return nil
	}

	var matches []*workflowMatch

	visited := make(map[workflowPair]bool)

	for depth := 0; depth <= workflowDepth; depth++ {
		next := make(map[workflowPair]bool)

		for pair := range pairs {
			if visited[pair] {
				continue
			}

			visited[pair] = true
			if !search.related(pair, workflowDepth) {
				continue
			}

			matches = search.recordMatches(matches, pair)

			m, related := search.match(pair)
			if m != nil {
				matches = append(matches, m)
			}

			if depth < workflowDepth && related {
				pair.callers(next)
			}
		}

		pairs = next
	}

	// Prefer a complete dispatch-to-effect chain over its repeated suffix.
	slices.SortFunc(matches, func(a, b *workflowMatch) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(a.left.key(), b.left.key()),
			cmp.Compare(a.right.key(), b.right.key()),
		)
	})

	return search.proposals(matches)
}

// Distinct implementations of a helper can be much larger than the
// common caller. Keep the helper as a variation when inlining it would
// obscure the workflow around it.
func (s *workflowSearch) match(pair workflowPair) (*workflowMatch, bool) {
	key := comparison{workflowPair: pair, a: allPaths, b: allPaths, root: true}
	for depth := workflowDepth; depth >= 0; depth-- {
		m := s.compare(key, depth)
		if m == nil {
			continue
		}

		if m.qualified {
			return m, true
		}

		if m.score < workflowStages {
			return nil, true
		}
	}

	return nil, s.cache[0][key] != nil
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
		meet(common, pairs, s.fieldSites(field, decls), workflowFields)
	}

	// A repeated protocol can also be expressed entirely by calls. Index
	// direct clients of each operation once. Do not compare every pair of
	// functions, or let a single popular helper generate a quadratic pass.
	clear(common)

	for _, clients := range s.clients {
		meet(common, pairs, clients, workflowCalls)
	}

	// A caller can contain one of the shared operations directly and
	// delegate the rest to private helpers.
	clear(common)

	for _, clients := range s.clients {
		if len(clients) > 1 && len(clients) <= workflowFanout {
			meet(common, pairs, includingCallers(clients), workflowStages)
		}
	}

	s.linkedClients(pairs)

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

			if threshold > 1 {
				common[pair]++
				if common[pair] < threshold {
					continue
				}
			}

			pairs[pair] = true
		}
	}
}

func (s *workflowSearch) fieldSites(
	field deadcode.Field,
	decls map[*ast.FuncDecl]*workflowBody,
) []*workflowBody {
	var writers []*workflowBody

	for _, site := range field.Sites {
		b := decls[site.Func]
		if b == nil || site.Test || site.Selector == nil {
			continue
		}

		if site.InClosure {
			b = s.nestedWrite(b.fn, site.Selector.Pos())
			if b == nil {
				continue
			}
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
	if a.key() > b.key() {
		return workflowPair{b, a}
	}

	return workflowPair{a, b}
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

	left := s.outlined(pair.left, pair.right, pair.a, depth)
	right := s.outlined(pair.right, pair.left, pair.b, depth)

	// Most pairs of paths are discarded. Keep the winning alignment
	// intact and reuse the other row buffer for the next comparison.
	trial := &workflowMatch{workflowPair: pair.workflowPair}
	for i, a := range pair.left.trace() {
		if pair.a&(1<<i) == 0 {
			continue
		}

		for j, b := range pair.right.trace() {
			if pair.b&(1<<j) == 0 {
				continue
			}

			trial.a, trial.b = a, b

			trial.rows, trial.score = trial.rows[:0], 0
			if s.align(trial, left[i].steps, right[j].steps, depth) &&
				trial.preferred(best, pair.root) {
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

// A longer path without a shared data dependency must not hide a
// shorter qualifying path. A helper can still contribute a single
// operation to its caller, so keep its best unfiltered alignment.
func (m *workflowMatch) preferred(best *workflowMatch, root bool) bool {
	better := m.betterThan(best)
	if !root {
		return better
	}

	if !better && best.qualified {
		return false
	}

	m.qualified = m.score >= workflowStages && newFamily(m.aligned()) != nil
	if best != nil && m.qualified != best.qualified {
		return m.qualified
	}

	return better
}

// A failed and a completed path may contain exactly the same calls.
// Prefer the path returning their useful value to a zero/error exit.
func (m *workflowMatch) betterThan(best *workflowMatch) bool {
	if best == nil || m.score != best.score {
		return best == nil || m.score > best.score
	}

	// On equal outputs, prefer the implementation with fewer unrelated
	// steps. A single loop iteration can otherwise hide a shorter path
	// to the very same return and result dependency.
	return cmp.Or(
		cmp.Compare(m.a.outputs+m.b.outputs, best.a.outputs+best.b.outputs),
		cmp.Compare(len(best.rows), len(m.rows)),
	) > 0
}

// Match common operations in control-flow order. Unique work can occur
// anywhere between them. A shared operation moved across another is
// not an ordered match. Descend only between the same two anchors.
func (s *workflowSearch) align(m *workflowMatch, a, b []*workflowStep, depth int) bool {
	left, right := 0, 0
	local := false

	for i, step := range a {
		if !step.anchor {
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
		m.rows = append(m.rows, workflowRow{x.enter(child.a.exit), b[at].enter(child.b.exit)})
		m.rows = append(m.rows, child.rows...)
		m.score += child.score
		start, b = i+1, b[at+1:]
	}

	m.variants(a[start:], b)
}

// Bind a particular call site to its selected exit. The same SSA
// instruction may have different results on another path.
func (step workflowStep) enter(exit *ssa.Return) *workflowStep {
	step.exit = exit
	return &step
}

// Check errors, collection operations and variants only after anchoring
// helper calls. An error check before a helper is different from one
// after it and must not prevent comparing the helpers themselves.
func (m *workflowMatch) variants(a, b []*workflowStep) {
	for _, x := range a {
		if !x.anchor && x.action != "" {
			i := slices.IndexFunc(
				b,
				func(y *workflowStep) bool { return !y.anchor && x.action == y.action },
			)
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
		if !s.related(pair, depth-1) {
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
		if m != nil && m.betterThan(best) {
			best, at = m, j
		}
	}

	return best, at
}

func (b *workflowBody) called(step *workflowStep) *workflowBody {
	if step.exit != nil {
		return nil
	}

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
	paths := s.bodies[call.Parent()].trace()
	for _, outer := range paths {
		outer.allowed[call] = 0
	}

	for i, path := range child.trace() {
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

// The same operations can live on opposite sides of a helper
// boundary. Match an inlined operation against a direct one, but do
// not compare a caller with its own implementation.
func (s *workflowSearch) related(pair workflowPair, depth int) bool {
	a, b := pair.left, pair.right
	if a == b || !s.possible(a) || !s.possible(b) || a.parents[b] || b.parents[a] {
		return false
	}

	a.trace()
	b.trace()

	return a.contributes(b, depth) || b.contributes(a, depth)
}

func (b *workflowBody) contributes(other *workflowBody, depth int) bool {
	if found, ok := b.matchesBody[depth][other]; ok {
		return found
	}

	if b.matchesBody[depth] == nil {
		b.matchesBody[depth] = map[*workflowBody]bool{}
	}

	result := b.sharesOperation(other, depth)
	b.matchesBody[depth][other] = result

	return result
}

func (b *workflowBody) sharesOperation(other *workflowBody, depth int) bool {
	b.trace()

	for action := range b.anchors {
		if other.anchors[action] {
			return true
		}
	}

	if depth > 0 {
		for _, child := range b.calls {
			if child != other && child.onlyCaller() == b && child.contributes(other, depth-1) {
				return true
			}
		}
	}

	return false
}

func (m *workflowMatch) aligned() (workflowLane, workflowLane) {
	makeLane := func(b *workflowBody) workflowLane {
		return workflowLane{
			root:   b,
			path:   make([]*workflowStep, 0, len(m.rows)),
			shared: make([]*workflowStep, 0, m.score),
		}
	}

	a, b := makeLane(m.left), makeLane(m.right)
	for _, row := range m.rows {
		if row.a != nil {
			a.path = append(a.path, row.a)
		}

		if row.b != nil {
			b.path = append(b.path, row.b)
		}

		if row.common() {
			if row.differentOutputs() {
				return workflowLane{}, workflowLane{}
			}

			a.shared = append(a.shared, row.a)
			b.shared = append(b.shared, row.b)
		}
	}

	if left := a.constructor(); left.output != nil {
		if right := b.constructor(); right.output != nil {
			return left, right
		}
	}

	return a, b
}
