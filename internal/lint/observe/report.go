package observe

import (
	"cmp"
	"fmt"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

const (
	observedValue = "value"
	allInputs     = "all inputs"
)

// Report records the evidence for individual changes in the selected build.
type Report struct {
	Unavailable     string          `json:"unavailable,omitempty"`
	Modeled         int             `json:"modeled"`
	Counterexamples int             `json:"counterexamples"`
	Different       int             `json:"different"`
	Equivalent      int             `json:"equivalent"`
	Unasserted      int             `json:"unasserted"`
	Rejected        int             `json:"rejected"`
	Removals        []Removal       `json:"removals,omitempty"`
	Inputs          []InputImpact   `json:"inputs,omitempty"`
	Consolidations  []Consolidation `json:"consolidations,omitempty"`
	Combined        *Combined       `json:"combined,omitempty"`
	Refactorings    []Refactoring   `json:"refactorings,omitempty"`
	Changes         []Change        `json:"changes,omitempty"`
	TestOverlap     []TestOverlap   `json:"testOverlap,omitempty"`
}

// Refactoring describes one alternative design in the unchanged program.
// RemovedLines counts overlapping ranges once and excludes tests.
type Refactoring struct {
	Kind         string         `json:"kind"`
	Position     string         `json:"position"`
	Target       Span           `json:"target"`
	Action       string         `json:"action"`
	Limits       []string       `json:"limits,omitempty"`
	Tests        []Span         `json:"tests,omitempty"`
	Routes       []StateRoute   `json:"routes,omitempty"`
	Variants     []StateVariant `json:"variants,omitempty"`
	Impact       *Removal       `json:"impact,omitempty"`
	Removed      []Span         `json:"removed,omitempty"`
	RemovedLines int            `json:"removedLines,omitempty"`
}

// StateVariant identifies concrete writes and the assertions that accept
// their type. Neither a type match nor an assertion implies execution.
type StateVariant struct {
	Type    string `json:"type"`
	Writes  []Span `json:"writes,omitempty"`
	Inputs  []Span `json:"inputs,omitempty"`
	Accepts []Span `json:"accepts,omitempty"`
}

// StateRoute distinguishes actual argument facts from the set of types
// a consumer accepts. Rejected inputs are possible mismatches, even if a
// different, earlier guard might stop the caller in an unmodeled function.
type StateRoute struct {
	Delivery      *Delivery `json:"delivery,omitempty"`
	Switch        bool      `json:"typeSwitch,omitempty"`
	Consumer      Span      `json:"consumer"`
	Accepts       []string  `json:"accepts"`
	Production    []string  `json:"production,omitempty"`
	Tests         []string  `json:"tests,omitempty"`
	Rejected      []string  `json:"rejected,omitempty"`
	RejectedTests []string  `json:"rejectedTests,omitempty"`
	Unresolved    bool      `json:"unresolved"`
	Fallback      *Span     `json:"fallback,omitempty"`
}

// Delivery records the upper bound at one assertion. A writer can be
// possible without executing, for example when a worker is cancelled.
type Delivery struct {
	Through []Span        `json:"through,omitempty"`
	Origins []StateOrigin `json:"origins,omitempty"`
	Blocked []StateOrigin `json:"blocked,omitempty"`
}

type StateOrigin struct {
	At     Span   `json:"at"`
	Type   string `json:"type,omitempty"`
	Reason string `json:"reason,omitempty"`
	Test   bool   `json:"test,omitempty"`
}

// InputImpact estimates the production changes under a single field
// assumption. Tests can require the excluded values.
type InputImpact struct {
	Field           string   `json:"field"`
	Position        string   `json:"position"`
	Kind            string   `json:"kind"`
	Assumption      string   `json:"assumption"`
	ExposedLines    int      `json:"exposedLines"`
	ProductionReads []Span   `json:"productionReads,omitempty"`
	TestAssignments []Span   `json:"testAssignments,omitempty"`
	Impact          *Removal `json:"impact,omitempty"`
}

// Consolidation identifies duplicate code. Only a checked edit has a line count.
type Consolidation struct {
	Kind           string          `json:"kind"`
	Groups         []FunctionGroup `json:"groups"`
	Evidence       string          `json:"evidence"`
	NetLines       int             `json:"netLines,omitempty"`
	Impact         *Removal        `json:"impact,omitempty"`
	Implementation *Implementation `json:"implementation,omitempty"`
}

// Implementation is one type-checked change to the original source. Line
// counts refer to nonblank lines in the edited production files only.
type Implementation struct {
	Proof       string       `json:"proof"`
	Assumptions []string     `json:"assumptions,omitempty"`
	Edits       []SourceEdit `json:"edits"`
	Measured
}

// Redirecting to an existing definition can add package qualifiers but
// remove an entire implementation. A new helper has to shrink the code
// itself, not just put it on fewer lines.
func (m *Implementation) Improves() bool {
	return m.AfterLines < m.BeforeLines && m.After <= m.Before &&
		(m.Delta.Functions < 0 || m.Delta.Tokens < 0)
}

// Combined is present only when all published implementations type-check
// together. Semantic evidence is specific to the individual proposals.
type Combined struct {
	Proposals int `json:"proposals"`
	EditCount int `json:"editCount"`
	Measured
}

type Measured struct {
	BeforeLines int  `json:"linesBefore"`
	AfterLines  int  `json:"linesAfter"`
	Before      int  `json:"decisionsBefore"`
	After       int  `json:"decisionsAfter"`
	Delta       Cost `json:"delta"`
}

// Cost counts additions minus removals across the edited production files.
// Functions and parameters count declarations. Call expressions and
// their arguments include conversions, even on a syntax-only cache hit.
// A moved export both leaves one package and enters another.
type Cost struct {
	Tokens     int      `json:"tokens"`
	Functions  int      `json:"functions"`
	Parameters int      `json:"parameters"`
	Calls      int      `json:"calls"`
	Arguments  int      `json:"arguments"`
	Imports    int      `json:"imports"`
	Introduced []string `json:"introducedExports,omitempty"`
	Retired    []string `json:"retiredExports,omitempty"`
}

// Compare ranks checked edits first. Use interface
// costs to break ties between edits that remove the same amount of code.
func (c Consolidation) Compare(other Consolidation) int {
	a, b := c.Implementation, other.Implementation
	switch {
	case a != nil && b == nil:
		return -1
	case a == nil && b != nil:
		return 1
	case a != nil:
		return cmp.Or(a.Delta.Compare(b.Delta), cmp.Compare(other.NetLines, c.NetLines))
	}

	return 0
}

func (c Cost) Compare(other Cost) int {
	return cmp.Or(cmp.Compare(c.Tokens, other.Tokens),
		cmp.Compare(len(c.Introduced), len(other.Introduced)),
		cmp.Compare(c.Functions, other.Functions), cmp.Compare(c.Parameters, other.Parameters),
		cmp.Compare(c.Arguments, other.Arguments), cmp.Compare(c.Calls, other.Calls),
		cmp.Compare(c.Imports, other.Imports))
}

// Reduction describes a measured improvement without including estimates.
func (m Measured) Reduction() string {
	text := fmt.Sprintf("reduces nonblank production lines by %d", m.BeforeLines-m.AfterLines)
	if m.Before > m.After {
		text += fmt.Sprintf(" and control statements by %d", m.Before-m.After)
	}

	if m.Delta.Tokens != 0 {
		text += fmt.Sprintf(
			" (Go tokens %+d, function declarations %+d, call arguments including conversions %+d)",
			m.Delta.Tokens,
			m.Delta.Functions,
			m.Delta.Arguments,
		)
	}

	if len(m.Delta.Introduced) > 0 {
		text += ". New exports include " + strings.Join(m.Delta.Introduced, ", ")
	}

	return text
}

// SourceEdit replaces [Start, End) in the original file. Columns count bytes.
type SourceEdit struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Text  string `json:"text"`
	// Preserve original positions for the combined type check. These
	// offsets are local to the current compilation.
	Package  string    `json:"-"`
	From, To token.Pos `json:"-"`
}

type FunctionGroup struct {
	Reference Span   `json:"reference"`
	Siblings  []Span `json:"siblings"`
	Section   bool   `json:"section,omitempty"`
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
// Signatures and test dependencies describe the final state of the
// chain. Neither counts as deleted source.
type Removal struct {
	Delivery    *Delivery         `json:"delivery,omitempty"`
	Position    string            `json:"position"`
	Kind        string            `json:"kind"`
	Keep        bool              `json:"keep"`
	Lines       int               `json:"lines"`
	Statements  Span              `json:"statements"`
	Unused      []Span            `json:"unused,omitempty"`
	TestOnly    []Span            `json:"testOnly,omitempty"`
	Signatures  []SignatureChange `json:"signatures,omitempty"`
	Tests       []Span            `json:"tests,omitempty"`
	TestHelpers []Span            `json:"testHelpers,omitempty"`
	Cascade     []Removal         `json:"cascade,omitempty"`
	Truncated   bool              `json:"truncated,omitempty"`
}

// SignatureChange describes one surviving function's parameter or result.
// Index is one-based. Value is populated for newly fixed slots.
type SignatureChange struct {
	Function string `json:"function"`
	Position string `json:"position"`
	Kind     string `json:"kind"`
	Index    int    `json:"index"`
	Name     string `json:"name,omitempty"`
	Value    string `json:"value,omitempty"`
}

func (s SignatureChange) label() string {
	slot := s.Name
	if slot == "" || slot == "_" {
		slot = strconv.Itoa(s.Index)
	}

	if s.Value != "" {
		slot += " = " + s.Value
	}

	return fmt.Sprintf("%q (%s %s)", s.Function, strings.ReplaceAll(s.Kind, "_", " "), slot)
}

type affectedDeclarations struct {
	total int
	first string
}

func (group *affectedDeclarations) add(spans []Span) {
	if len(spans) > 0 && group.total == 0 {
		group.first = spans[0].Name
	}

	group.total += len(spans)
}

func (group affectedDeclarations) label() string {
	if group.total == 1 {
		return fmt.Sprintf("%q", group.first)
	}

	return fmt.Sprintf("%d declarations, including %q", group.total, group.first)
}

// Message describes further consequences of the isolated edit.
func (r Removal) Message() string {
	var text string

	switch len(r.Cascade) {
	case 0:
	case 1:
		text = ". Rechecking the remaining calls exposes another redundant branch at " + filepath.Base(
			r.Cascade[0].Position,
		)
	default:
		text = fmt.Sprintf(
			". Rechecking the remaining calls exposes %d more redundant branches, starting at %s",
			len(r.Cascade),
			filepath.Base(r.Cascade[0].Position),
		)
	}

	var unused, tests affectedDeclarations
	unused.add(r.Unused)
	tests.add(r.TestOnly)

	for _, step := range r.Cascade {
		unused.add(step.Unused)
		tests.add(step.TestOnly)
	}

	if unused.total > 0 {
		text += ". This also removes the last use of " + unused.label()
	}

	if unused.total > 0 || len(r.Cascade) > 0 {
		text += fmt.Sprintf(" (%d source lines affected before replacement)", r.Lines)
	}

	if len(r.Signatures) > 0 {
		text += ". Recheck " + r.Signatures[0].label()
	}

	text += r.testMessage(tests)
	if r.Truncated {
		text += ". The analysis stopped before checking all further simplifications"
	}

	return text
}

func (r Removal) testMessage(tests affectedDeclarations) string {
	var text string
	if tests.total > 0 {
		text += ". Test code can still reference " + tests.label()
	}

	if len(r.Tests) > 0 {
		text += fmt.Sprintf(". Review test dependencies including %q", r.Tests[0].Name)
	}

	return text
}

// Span includes the source lines between its first and last token.
type Span struct {
	Start    token.Position `json:"-"`
	Name     string         `json:"name,omitempty"`
	Position string         `json:"position"`
	Lines    int            `json:"lines"`
}

// Change describes evidence for redirecting one conditional edge.
type Change struct {
	Redirect
	Function       string         `json:"function"`
	Proof          string         `json:"proof"`
	EquivalentFor  string         `json:"equivalentFor,omitempty"`
	Counterexample *model.Example `json:"counterexample,omitempty"`
	Checks         []TestCheck    `json:"checks,omitempty"`
}

func (r *Report) comparison(change *Change, result model.Result) {
	if r != nil {
		r.Modeled++
	}

	if change.Proof == "" {
		change.Proof = unknownProof
	}

	switch {
	case result.All || change.EquivalentFor == allInputs:
		change.EquivalentFor = allInputs
		change.Proof = equivalentProof
	case result.Production && result.Tests:
		change.EquivalentFor = "production and test callers"
		change.Proof = equivalentProof
	case change.Proof == equivalentProof:
		// A consumer can discard a real difference at function exit.
		// Retain the wider consumer proof alongside that example.
	case result.Production:
		change.EquivalentFor = productionScope
	case result.Tests:
		change.EquivalentFor = "test callers"
	}

	if r != nil && result.Example != nil {
		change.Counterexample = result.Example
		r.Counterexamples++
	}
}

// TestCheck identifies a check that passes before the change and fails after it, if reached.
type TestCheck struct {
	Test  string     `json:"test"`
	Check string     `json:"check"`
	Via   []TestCall `json:"via,omitempty"`
	Row   int        `json:"row,omitempty"`
}

// TestCall records a call to a test helper and, for literal tables,
// the one-based row that supplied its arguments.
type TestCall struct {
	Call string `json:"call"`
	Row  int    `json:"row,omitempty"`
}

func compareInvocations(a, b TestCheck) int {
	return cmp.Or(strings.Compare(a.Test, b.Test), strings.Compare(a.Check, b.Check),
		cmp.Compare(a.Row, b.Row), slices.CompareFunc(a.Via, b.Via, func(x, y TestCall) int {
			return cmp.Or(strings.Compare(x.Call, y.Call), cmp.Compare(x.Row, y.Row))
		}))
}

// A change can acquire an assertion witness after its local comparison.
// Store printable source locations only for the detailed report.
type changes map[*ssa.If]*choices
type choices [branchArms]Change

func (edits changes) add(d Routine, a alternative, explain bool) *choices {
	if a.guard.switchCase {
		return nil
	}

	c := new(choices)
	for i := range c {
		c[i].Keep = a.guard.outcome(i)
		c[i].Operand = a.guard.operand

		if explain {
			c[i].Position = d.Files.PositionFor(a.guard.pos, false).String()
			c[i].Function = d.Function.String()
		}
	}

	edits[a.branch] = c

	return c
}

const (
	productionScope = "production callers"
	equivalentProof = "equivalent"
	unassertedProof = "test outcomes unchanged"
	rejectedProof   = "check rejects change"
	differentProof  = "different return"
	unknownProof    = "unresolved"
)

func (c *choices) equivalent(keep int, scope string) {
	if c != nil {
		c[keep].Proof = equivalentProof
		c[keep].EquivalentFor = scope
	}
}

func (edits changes) summarize(r *Report) {
	for _, pair := range edits {
		for _, change := range pair {
			if change.Proof == "" {
				continue
			}

			if change.Proof == unknownProof && change.Counterexample != nil {
				change.Proof = differentProof
			}

			if !r.recordProof(change) {
				continue
			}

			slices.SortFunc(change.Checks, compareInvocations)
			change.Checks = slices.CompactFunc(
				change.Checks,
				func(a, b TestCheck) bool { return compareInvocations(a, b) == 0 },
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

func (r *Report) recordProof(change Change) bool {
	switch change.Proof {
	case equivalentProof:
		r.Equivalent++
	case unassertedProof:
		r.Unasserted++
	case rejectedProof:
		r.Rejected++
	case differentProof:
		r.Different++
	default:
		return change.EquivalentFor != ""
	}

	return true
}

func (r *Report) collectOverlap() {
	// Each row or helper can reject a change more than once. Compare
	// sorted sets per test without building a quadratic table of pairs.
	byTest := make(map[string][]int)

	for id, edit := range r.Changes {
		for _, check := range edit.Checks {
			ids := byTest[check.Test]
			if len(ids) == 0 || ids[len(ids)-1] != id {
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

// Lines counts the union of physical source lines in a simulated edit.
type Lines map[token.Position]struct{}

func (lines Lines) Add(files *token.FileSet, name string, start, end token.Pos) Span {
	first := files.PositionFor(start, false)

	last := files.PositionFor(end-1, false)
	if lines != nil {
		for line := first.Line; line <= last.Line; line++ {
			lines[token.Position{Filename: first.Filename, Line: line}] = struct{}{}
		}
	}

	return Span{
		Start: first, Name: name, Position: first.String(), Lines: last.Line - first.Line + 1,
	}
}

// BySource orders evidence by physical source location and then by name.
func BySource(a, b Span) int {
	return cmp.Or(
		cmp.Compare(a.Start.Filename, b.Start.Filename),
		cmp.Compare(a.Start.Line, b.Start.Line),
		cmp.Compare(a.Start.Column, b.Start.Column),
		cmp.Compare(a.Position, b.Position),
		cmp.Compare(a.Name, b.Name),
	)
}
