package model

import (
	"go/constant"
	"go/types"
	"time"

	"github.com/go-air/gini"
	"github.com/go-air/gini/logic"
	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Query describes one function and its proposed single-edge edits. A nil
// input set means unrestricted entry. Each row describes one possible
// invocation, preserving correlations between parameters.
type Query struct {
	Function          *ssa.Function
	Branches          []*ssa.If
	Resolve           func(*ssa.Call) *ssa.Function
	Production, Tests []Row
	Limit             int
	Examples          bool
}

// Row returns a constraint on an argument or one of its fields (-1 for
// the argument itself). Zero fields of Constraint impose no restriction.
type Row func(arg int, field int) Constraint

type Constraint struct {
	Value       constant.Value
	Nil, NonNil bool
	Length      constant.Value
}

type Edit struct {
	Branch *ssa.If
	Keep   bool
}

// A proof applies only to its indicated input set. A counterexample at
// function entry need not be reachable through the program's callers.
type Result struct {
	All, Production, Tests bool
	Fixed                  bool
	Example                *Example
}

const (
	maxNodes       = 24 * 1024
	maxStates      = 128
	branchOutcomes = 2
	workPerState   = 32
	solveLimit     = 200 * time.Millisecond
)

// Check compares the two executions on every bit pattern. Exhaustion,
// unresolved cycles and dissimilar effects cannot establish equivalence.
func (q Query) Check() map[Edit]Result {
	limit := min(maxStates, q.Limit)
	if len(q.Branches) == 0 || len(q.Branches) > limit || len(q.Function.Blocks) == 0 ||
		len(q.Function.Blocks) > limit*branchOutcomes+1 {
		return nil
	}

	large := q.encode(largeBits, limit)
	if large == nil {
		return nil
	}

	results := make(map[Edit]Result, len(q.Branches)*branchOutcomes)
	verified := large.compare(results)
	// A smaller word cannot rescue an edit that failed on the wider
	// architecture. Only positive proofs require the second circuit.
	if !large.program.native || !verified {
		return results
	}

	small := q.encode(smallBits, limit)
	if small == nil {
		return nil
	}

	small.compare(results)

	return results
}

func (r Result) proven() bool {
	return r.All || r.Production || r.Tests
}

func (m *comparison) compare(results map[Edit]Result) bool {
	p := m.program
	screen := p.screen()
	verified := false

	for _, b := range p.query.Branches {
		yes, no := Edit{b, true}, Edit{b, false}
		if p.intBits == smallBits && !results[yes].proven() && !results[no].proven() {
			continue
		}

		diff := screen.disagreements(m, p.selectors[b], m.original.reached[b.Block().Index])

		for _, edit := range []Edit{no, yes} {
			prior, second := results[edit]
			if second && !prior.proven() {
				continue
			}

			r := m.check(edit, differences{screen, diff})
			if second {
				r = prior.bothWidths(r)
			}

			results[edit] = r
			verified = verified || r.proven()
		}

		screen[p.selectors[b].Var()] = 0
	}

	return verified
}

func (r Result) bothWidths(other Result) Result {
	if r.Example == nil {
		r.Example = other.Example
	}

	return Result{
		All: r.All && other.All, Production: r.Production && other.Production,
		Tests: r.Tests && other.Tests, Fixed: r.Fixed && other.Fixed, Example: r.Example,
	}
}

type comparison struct {
	program           *program
	original, changed *frame
	production, tests z.Lit
	difference        z.Lit
	solver            *gini.Gini
}

func (q Query) program(width, limit int) *program {
	c := logic.NewC()

	p := &program{
		C: c, intBits: width,
		query: q, symbols: make(map[ssa.Value]value),
		selectors: make(map[*ssa.If]z.Lit), active: make(map[*ssa.Function]bool),
		budget: limit * workPerState, effects: c.F, opaque: c.F,
	}
	for _, branch := range q.Branches {
		p.selectors[branch] = c.Lit()
	}

	return p
}

func (q Query) encode(width, limit int) *comparison {
	p := q.program(width, limit)
	p.cutLoops()

	orig := p.build(nil)
	if orig == nil {
		return nil
	}

	changed := p.build(orig)
	if changed == nil || len(orig.results) != len(changed.results) {
		return nil
	}

	return p.compareFrames(orig, changed)
}

func (p *program) compareFrames(orig, changed *frame) *comparison {
	m := &comparison{program: p, original: orig, changed: changed}
	m.difference = m.disagreement()
	m.production = p.domain(p.query.Production)

	m.tests = p.domain(p.query.Tests)
	if p.invalid || p.Len() > maxNodes {
		return nil
	}

	return m
}

func (m *comparison) disagreement() z.Lit {
	p := m.program
	before, after := m.original, m.changed

	diff := p.Or(p.effects, p.Xor(before.returned, after.returned))

	diff = p.Or(diff, m.loopDifference())
	for i, x := range before.results {
		diff = p.Or(diff, p.And(before.returned, p.distinct(x, after.results[i])))
	}

	return diff
}

func (p *program) domain(rows []Row) z.Lit {
	if rows == nil {
		return p.T
	}

	domain := p.F
	for _, row := range rows {
		same := p.T
		for i, arg := range p.query.Function.Params {
			same = p.And(same, p.match(arg.Type(), p.symbols[arg], row(i, -1)))
			for _, field := range p.fields {
				if field.arg == arg {
					t := arg.Type().Underlying().(*types.Struct).Field(field.field).Type()
					same = p.And(same, p.match(t, field.value, row(i, field.field)))
				}
			}
		}

		domain = p.Or(domain, same)
		if domain == p.T || p.Len() > maxNodes {
			return p.T
		}
	}

	return domain
}

func (p *program) match(t types.Type, v value, x Constraint) z.Lit {
	if v.text != nil && x.Value != nil && x.Value.Kind() == constant.String {
		return p.matchesText(v, constant.StringVal(x.Value))
	}

	width := p.width(t)
	if n, ok := number(x.Value, width, t); ok {
		return p.different(v.data, p.literal(n, width)).Not()
	}

	possible := p.T
	if x.Nil != x.NonNil && nilable(t) {
		nonzero := p.Ors(v.data...)
		if x.Nil {
			possible = nonzero.Not()
		} else {
			possible = nonzero
		}
	}

	if n, ok := number(
		x.Length,
		p.intBits,
		types.Typ[types.Int],
	); ok && v.size != nil &&
		constant.Sign(x.Length) >= 0 {
		eq := p.different(v.size, p.literal(n, p.intBits)).Not()
		possible = p.And(possible, eq)
	}

	return possible
}

// One solver and one pair of circuits per function and word width.
// Assumptions change only the selected edge and input domain.
func (m *comparison) check(edit Edit, diff differences) Result {
	p := m.program

	cond := m.original.get(edit.Branch.Cond).data[0]
	if edit.Keep {
		cond = cond.Not()
	}

	changed := m.original.reached[edit.Branch.Block().Index]

	assumptions := []z.Lit{m.difference, changed, cond}

	for _, b := range p.query.Branches {
		selectEdit := p.selectors[b]
		if b != edit.Branch {
			selectEdit = selectEdit.Not()
		}

		assumptions = append(assumptions, selectEdit)
	}

	diff.lanes &= diff.values.read(cond)
	if diff.lanes == 0 {
		switch m.disagrees(assumptions) {
		case -1:
			// Is taking the other edge impossible, or immaterial? An
			// observed input already rules out a fixed condition.
			fixed := !diff.values.possible(changed, cond) && m.solve(assumptions[1:], p.T) == -1
			return Result{All: true, Production: true, Tests: true, Fixed: fixed}
		case 0:
			return Result{}
		}
	}

	proves := func(domain z.Lit) bool {
		return domain != p.T && !diff.any(domain) && m.solve(assumptions, domain) == -1
	}
	r := Result{Production: proves(m.production)}
	// No test entry is not evidence that a test accepts an edit. For a
	// closed production-only helper use the production proof alone.
	if p.query.Tests != nil && len(p.query.Tests) == 0 {
		r.Tests = r.Production
	} else {
		r.Tests = proves(m.tests)
	}

	r.Example = m.example(assumptions, diff)

	return r
}

func (m *comparison) disagrees(assumptions []z.Lit) int {
	if m.conflict(assumptions) {
		return -1
	}

	return m.solve(assumptions, m.program.T)
}

func (m *comparison) solve(assumptions []z.Lit, domain z.Lit) int {
	p := m.program
	if m.solver == nil {
		// Encode only gates that feed an actual question. Most SSA values
		// cannot affect the result of redirecting a particular decision.
		roots := []z.Lit{m.difference, m.production, m.tests, p.opaque}
		for _, b := range p.query.Branches {
			roots = append(
				roots,
				m.original.reached[b.Block().Index],
				m.original.get(b.Cond).data[0],
			)
		}

		m.solver = gini.NewVc(p.Len(), p.Len())
		p.ToCnfFrom(m.solver, roots...)
	}

	m.solver.Assume(assumptions...)
	m.solver.Assume(domain)

	return m.solver.Try(solveLimit)
}
