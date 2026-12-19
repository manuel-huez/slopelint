package observe

import (
	"cmp"
	"fmt"
	"go/token"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// Report describes the decisions in production functions reached from
// test inputs. A known result applies only if execution reaches the check.
type Report struct {
	Unavailable       string        `json:"unavailable,omitempty"`
	Functions         int           `json:"functions"`
	Decisions         int           `json:"decisions"`
	Fixed             int           `json:"fixed"`
	Both              int           `json:"both"`
	Unknown           int           `json:"unknown"`
	Obstacles         []Obstacle    `json:"obstacles,omitempty"`
	Assertions        int           `json:"assertions"`
	Evaluated         int           `json:"evaluated"`
	Tests             int           `json:"tests"`
	IndexedTests      int           `json:"indexedTests"`
	IndexedCases      int           `json:"indexedCases"`
	UnverifiedMatches int           `json:"unverifiedMatches"`
	Candidates        int           `json:"candidates"`
	Edits             int           `json:"edits"`
	Equivalent        int           `json:"equivalent"`
	Unasserted        int           `json:"unasserted"`
	Rejected          int           `json:"rejected"`
	Required          int           `json:"required"`
	Removals          []Removal     `json:"removals,omitempty"`
	Changes           []Change      `json:"changes,omitempty"`
	TestOverlap       []TestOverlap `json:"testOverlap,omitempty"`
}

// TestOverlap groups tests with the same nonempty set of changes that
// turn passing predicates into failures. Other behavior can still differ.
type TestOverlap struct {
	Tests   []string   `json:"tests"`
	Changes []Redirect `json:"changes"`
}

// Redirect forces one source condition or short-circuit operand to
// produce Keep after evaluation. Position points to the if or operand.
type Redirect struct {
	Position string `json:"position"`
	Keep     bool   `json:"keep"`
	Operand  bool   `json:"operand,omitempty"`
}

// Removal measures one edit in isolation. Lines is the union of the
// skipped statements and declarations that lose their last reference.
type Removal struct {
	Position   string `json:"position"`
	Kind       string `json:"kind"`
	Keep       bool   `json:"keep"`
	Lines      int    `json:"lines"`
	Statements Span   `json:"statements"`
	Unused     []Span `json:"unused,omitempty"`
	TestOnly   []Span `json:"testOnly,omitempty"`
}

// Message extends an existing diagnostic only for additional declarations.
func (r Removal) Message() string {
	var text string
	if len(r.Unused) > 0 {
		text = fmt.Sprintf(
			". Skipping these statements also leaves %d declarations unused, including %q (%d source lines in all)",
			len(r.Unused),
			r.Unused[0].Name,
			r.Lines,
		)
	}

	if len(r.TestOnly) > 0 {
		text += fmt.Sprintf(
			". Test code can still reference %d declarations, including %q",
			len(r.TestOnly),
			r.TestOnly[0].Name,
		)
	}

	return text
}

// Span includes the source lines between its first and last token.
type Span struct {
	Name     string `json:"name,omitempty"`
	Position string `json:"position"`
	Lines    int    `json:"lines"`
}

// Change describes evidence for redirecting one conditional edge.
type Change struct {
	Redirect
	Function string      `json:"function"`
	Proof    string      `json:"proof"`
	Checks   []Rejection `json:"checks,omitempty"`
}

// Rejection identifies a failing check if reached after the edit.
// Baseline states whether the original predicate was known to pass.
type Rejection struct {
	Test     string     `json:"test"`
	Check    string     `json:"check"`
	Via      []TestCall `json:"via,omitempty"`
	Row      int        `json:"row,omitempty"`
	Baseline string     `json:"baseline"`
}

// TestCall records a call to a test helper and, for literal tables,
// the one-based row that supplied its arguments.
type TestCall struct {
	Call string `json:"call"`
	Row  int    `json:"row,omitempty"`
}

func compareChecks(a, b Rejection) int {
	return cmp.Or(strings.Compare(a.Test, b.Test), strings.Compare(a.Check, b.Check),
		cmp.Compare(a.Row, b.Row), slices.CompareFunc(a.Via, b.Via, func(x, y TestCall) int {
			return cmp.Or(strings.Compare(x.Call, y.Call), cmp.Compare(x.Row, y.Row))
		}), strings.Compare(a.Baseline, b.Baseline))
}

// Obstacle counts a decision once per cause, even across many test inputs.
// Alone is the number for which no other cause was observed.
type Obstacle struct {
	Reason    string `json:"reason"`
	Decisions int    `json:"decisions"`
	Alone     int    `json:"alone"`
	Example   string `json:"example"`
}

type causes uint16

const (
	unknownInput causes = 1 << iota
	memoryRead
	fieldRead
	elementRead
	joined
	unavailableCall
	dynamicCall
	varyingReturn
	limited
	operation
)

var reasons = map[causes]string{
	unknownInput:    "unknown argument",
	memoryRead:      "memory read",
	fieldRead:       "unknown field",
	elementRead:     "collection access",
	joined:          "merged values",
	unavailableCall: "call without a usable body",
	dynamicCall:     "indirect call",
	varyingReturn:   "unresolved return value",
	limited:         "input limit",
	operation:       "unsupported operation or value",
}

type observation struct {
	certain outcome
	missing causes
}

// Diagnostics must never add facts to the proof or spend its analysis
// budget. Read only the values already evaluated for this input.
func (p *paths) observe(b *ssa.If, value, known bool, values bindings) {
	evidence := p.observations[b]

	switch {
	case known && value:
		evidence.certain |= takesTrue
	case known:
		evidence.certain |= takesFalse
	default:
		const maxOperands = 128

		remaining := maxOperands

		missing := values.obstacles(b.Cond, &remaining)
		if p.open && missing&unknownInput != 0 {
			missing = missing&^unknownInput | limited
		}

		evidence.missing |= missing
	}

	p.observations[b] = evidence
}

func (p bindings) obstacles(v ssa.Value, remaining *int) causes {
	if *remaining <= 0 {
		return operation
	}

	*remaining--

	switch x := v.(type) {
	case *ssa.Parameter:
		return unknownInput
	case *ssa.Phi:
		return joined
	case *ssa.Extract:
		return p.obstacles(x.Tuple, remaining)
	case *ssa.Call:
		return p.callObstacle(x, remaining)
	case *ssa.Field, *ssa.FieldAddr:
		return fieldRead
	case *ssa.Lookup, *ssa.Index, *ssa.IndexAddr, *ssa.Range, *ssa.Next:
		return elementRead
	case *ssa.ChangeType:
		return p.obstacles(x.X, remaining)
	case *ssa.Convert:
		return p.operandObstacles([]ssa.Value{x.X}, remaining)
	case *ssa.UnOp:
		return p.readObstacle(x, remaining)
	case *ssa.BinOp:
		return p.operandObstacles([]ssa.Value{x.X, x.Y}, remaining)
	}

	return operation
}

func (p bindings) operandObstacles(args []ssa.Value, remaining *int) causes {
	var missing causes

	for _, arg := range args {
		if !p.values[arg].known() {
			missing |= p.obstacles(arg, remaining)
		}
	}

	if missing == 0 {
		return operation
	}

	return missing
}

func (p bindings) readObstacle(x *ssa.UnOp, remaining *int) causes {
	if x.Op == token.NOT || x.Op == token.SUB {
		return p.operandObstacles([]ssa.Value{x.X}, remaining)
	}

	if x.Op != token.MUL {
		return operation
	}

	switch x.X.(type) {
	case *ssa.FieldAddr:
		return fieldRead
	case *ssa.IndexAddr:
		return elementRead
	}

	return memoryRead
}

func (p bindings) callObstacle(call *ssa.Call, remaining *int) causes {
	if arg := lengthOperand(call); arg != nil {
		return p.obstacles(arg, remaining)
	}

	if op, _ := stringFunction(staticFunc(call)); op != nil {
		return p.operandObstacles(call.Call.Args, remaining)
	}

	switch {
	case call.Call.StaticCallee() == nil:
		if _, ok := call.Call.Value.(*ssa.Builtin); ok {
			return operation
		}

		return dynamicCall
	case p.returns.resolve(call) == nil:
		return unavailableCall
	default:
		return varyingReturn
	}
}

func (p *paths) summarize(r *Report, counts map[causes]*Obstacle) {
	r.Functions++
	for branch, observation := range p.observations {
		r.Decisions++

		switch {
		case observation.certain == either:
			r.Both++
		case observation.missing == 0:
			r.Fixed++
		default:
			r.Unknown++

			pos := branch.Cond.Pos()
			if !pos.IsValid() {
				pos = p.Function.Pos()
			}

			observation.count(counts, p.Function.String()+" at "+sourcePoint(p.Files, pos))
		}
	}
}

func (r *Report) rankObstacles(counts map[causes]*Obstacle) {
	for _, item := range counts {
		r.Obstacles = append(r.Obstacles, *item)
	}

	slices.SortFunc(r.Obstacles, func(a, b Obstacle) int {
		return cmp.Or(
			cmp.Compare(b.Alone, a.Alone),
			cmp.Compare(b.Decisions, a.Decisions),
			strings.Compare(a.Reason, b.Reason),
		)
	})
}

func (o observation) count(counts map[causes]*Obstacle, example string) {
	for bit, reason := range reasons {
		if o.missing&bit == 0 {
			continue
		}

		if counts[bit] == nil {
			counts[bit] = &Obstacle{Reason: reason, Example: example}
		}

		item := counts[bit]

		item.Decisions++
		if o.missing == bit {
			item.Alone++
		}

		if example < item.Example {
			item.Example = example
		}
	}
}

// Only retain the witness search index while an explanation is requested.
type changes map[*ssa.If]*choices
type choices [branchArms]Change

func (edits changes) add(d Routine, a alternative) *choices {
	if edits == nil || a.guard.switchCase {
		return nil
	}

	c := new(choices)
	for i := range c {
		c[i] = Change{
			Position: d.Files.PositionFor(a.guard.pos, false).String(),
			Keep:     (i == 0) != a.guard.negated,
			Operand:  a.guard.operand,
			Function: d.Function.String(),
		}
	}

	edits[a.branch] = c

	return c
}

const (
	equivalentProof = "equivalent"
	unassertedProof = "test outcomes unchanged"
	rejectedProof   = "check rejects change"
	requiredProof   = "forces failure if checked"
	unknownProof    = "unresolved"
)

func (c *choices) record(keep int, proof string) {
	if c != nil {
		c[keep].Proof = proof
	}
}

func (r *Report) collectChanges(edits changes) {
	r.Candidates = len(edits) * len(choices{})
	for _, pair := range edits {
		for _, change := range pair {
			if change.Proof == "" {
				continue
			}

			r.Edits++

			switch change.Proof {
			case equivalentProof:
				r.Equivalent++
			case unassertedProof:
				r.Unasserted++
			case rejectedProof:
				r.Rejected++
			case requiredProof:
				r.Required++
			default:
				continue
			}

			slices.SortFunc(change.Checks, compareChecks)
			change.Checks = slices.CompactFunc(
				change.Checks,
				func(a, b Rejection) bool { return compareChecks(a, b) == 0 },
			)
			r.Changes = append(r.Changes, change)
		}
	}

	slices.SortFunc(r.Changes, func(a, b Change) int {
		if a.Position != b.Position {
			return strings.Compare(a.Position, b.Position)
		}

		if a.Keep == b.Keep {
			return strings.Compare(a.Function, b.Function)
		}

		if a.Keep {
			return -1
		}

		return 1
	})

	r.collectOverlap()
}

func (r *Report) collectOverlap() {
	// Each row or helper can reject a change more than once. Compare
	// sorted sets per test without building a quadratic table of pairs.
	byTest := make(map[string][]int)

	for id, edit := range r.Changes {
		for _, check := range edit.Checks {
			ids := byTest[check.Test]
			if check.Baseline == originalPass && (len(ids) == 0 || ids[len(ids)-1] != id) {
				byTest[check.Test] = append(ids, id)
			}
		}
	}

	groups := make(map[string]*TestOverlap)

	var ordered []*TestOverlap

	for _, name := range slices.Sorted(maps.Keys(byTest)) {
		ids := byTest[name]
		key := fmt.Sprint(ids)

		group := groups[key]
		if group == nil {
			group = new(TestOverlap)
			groups[key] = group
			ordered = append(ordered, group)

			for _, id := range ids {
				group.Changes = append(group.Changes, r.Changes[id].Redirect)
			}
		}

		group.Tests = append(group.Tests, name)
	}

	for _, group := range ordered {
		if len(group.Tests) > 1 {
			r.TestOverlap = append(r.TestOverlap, *group)
		}
	}
}
