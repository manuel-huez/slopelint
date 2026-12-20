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

// Report describes the decisions in production functions reached from
// test inputs. A known result applies only if execution reaches the check.
type Report struct {
	Unavailable        string          `json:"unavailable,omitempty"`
	Functions          int             `json:"functions"`
	Decisions          int             `json:"decisions"`
	Fixed              int             `json:"fixed"`
	Both               int             `json:"both"`
	Unknown            int             `json:"unknown"`
	Obstacles          []Obstacle      `json:"obstacles,omitempty"`
	Assertions         int             `json:"assertions"`
	FailureSites       int             `json:"failureSites"`
	Constrained        int             `json:"constrained"`
	Traced             int             `json:"traced"`
	Evaluated          int             `json:"evaluated"`
	Requirements       []Requirement   `json:"requirements,omitempty"`
	AssertionObstacles []Obstacle      `json:"assertionObstacles,omitempty"`
	Tests              int             `json:"tests"`
	IndexedTests       int             `json:"indexedTests"`
	IndexedCases       int             `json:"indexedCases"`
	UnverifiedMatches  int             `json:"unverifiedMatches"`
	Candidates         int             `json:"candidates"`
	Modeled            int             `json:"modeled"`
	Counterexamples    int             `json:"counterexamples"`
	Different          int             `json:"different"`
	Edits              int             `json:"edits"`
	Equivalent         int             `json:"equivalent"`
	Unasserted         int             `json:"unasserted"`
	Rejected           int             `json:"rejected"`
	Required           int             `json:"required"`
	Removals           []Removal       `json:"removals,omitempty"`
	Inputs             []InputImpact   `json:"inputs,omitempty"`
	Consolidations     []Consolidation `json:"consolidations,omitempty"`
	Combined           *Combined       `json:"combined,omitempty"`
	Refactorings       []Refactoring   `json:"refactorings,omitempty"`
	Comparisons        Comparisons     `json:"comparisons"`
	Changes            []Change        `json:"changes,omitempty"`
	TestOverlap        []TestOverlap   `json:"testOverlap,omitempty"`
}

// Refactoring describes one alternative design in the unchanged program.
// Evidence identifies related source, not a deletion range. Only the union
// of Removed contributes to RemovedLines. Tests are never counted as savings.
type Refactoring struct {
	Kind        string            `json:"kind"`
	Position    string            `json:"position"`
	Target      Span              `json:"target"`
	Action      string            `json:"action"`
	Evidence    []Span            `json:"evidence,omitempty"`
	Steps       []string          `json:"steps,omitempty"`
	Differences []string          `json:"differences,omitempty"`
	Limits      []string          `json:"limits,omitempty"`
	Tests       []Span            `json:"tests,omitempty"`
	Families    []StateFamily     `json:"families,omitempty"`
	Routes      []StateRoute      `json:"routes,omitempty"`
	Variants    []StateVariant    `json:"variants,omitempty"`
	Callers     []SpecializedCall `json:"callers,omitempty"`
	Workflow    *WorkflowPlan     `json:"workflow,omitempty"`
	*DecisionCount
	Impact       *Removal `json:"impact,omitempty"`
	Removed      []Span   `json:"removed,omitempty"`
	RemovedLines int      `json:"removedLines,omitempty"`
	AddedLines   int      `json:"addedLines,omitempty"`
	NetLines     int      `json:"netLines,omitempty"`
}

// WorkflowPlan describes an extraction from the first member. The steps
// of that member supply the common body. Every addition is one new line
// in the proposed helper or a caller, not an edit to the program.
type WorkflowPlan struct {
	Limit            string              `json:"limit,omitempty"`
	OverlappingLines int                 `json:"overlappingLines,omitempty"`
	FirstStep        int                 `json:"firstStep,omitempty"`
	LastStep         int                 `json:"lastStep,omitempty"`
	Members          []Span              `json:"members"`
	Connections      []string            `json:"connections,omitempty"`
	SharedInputs     []string            `json:"sharedInputs,omitempty"`
	Variations       []WorkflowVariation `json:"variations,omitempty"`
	Additions        []string            `json:"additions,omitempty"`
}

// WorkflowVariation compares a single argument, field, exit or intervening
// operation. Values are in the same order as WorkflowPlan.Members.
type WorkflowVariation struct {
	At     string   `json:"at"`
	Kind   string   `json:"kind"`
	Values []string `json:"values"`
}

// DecisionCount compares the original layer with all projected copies.
type DecisionCount struct {
	Before int `json:"decisionsBefore"`
	After  int `json:"decisionsAfter"`
}

// LineEstimate expresses the net change after paying for replacement code.
func LineEstimate(saved int) string {
	switch saved {
	case 0:
		return ". No estimated line saving"
	case 1:
		return ". Estimated saving of 1 line"
	case -1:
		return ". Sharing may add 1 line"
	}

	if saved < 0 {
		return fmt.Sprintf(". Sharing may add %d lines", -saved)
	}

	return fmt.Sprintf(". Estimated saving of %d lines", saved)
}

// SpecializedCall describes the work retained at one call after binding
// its inputs. Code used by several calls can still require a shared helper.
type SpecializedCall struct {
	Evaluations []Span   `json:"evaluations,omitempty"`
	Constant    string   `json:"constantResult,omitempty"`
	Caller      Span     `json:"caller"`
	Test        bool     `json:"test,omitempty"`
	Inputs      []string `json:"inputs,omitempty"`
	Unused      []string `json:"unusedParameters,omitempty"`
	Retained    []Span   `json:"retained,omitempty"`
}

// StateVariant identifies concrete writes and the assertions that accept
// their type. Neither a type match nor an assertion implies execution.
type StateVariant struct {
	Type    string `json:"type"`
	Writes  []Span `json:"writes,omitempty"`
	Inputs  []Span `json:"inputs,omitempty"`
	Accepts []Span `json:"accepts,omitempty"`
}

// StateFamily measures the surface of an interface dispatch. Scope and
// fallback lines include behavior which may be essential.
type StateFamily struct {
	Method          string `json:"method"`
	Invocations     []Span `json:"invocations"`
	Implementations []Span `json:"implementations"`
	ScopeLines      int    `json:"scopeLines"`
	Consumers       int    `json:"consumers"`
	Switches        int    `json:"typeSwitches"`
	FallbackLines   int    `json:"fallbackLines"`
}

// StateRoute distinguishes actual argument facts from the set of types
// a consumer accepts. Rejected inputs are possible mismatches, even if a
// different, earlier guard might stop the caller in an unmodeled function.
type StateRoute struct {
	Delivery      *Delivery         `json:"delivery,omitempty"`
	Switch        bool              `json:"typeSwitch,omitempty"`
	Transitions   []StateTransition `json:"transitions,omitempty"`
	Consumer      Span              `json:"consumer"`
	Accepts       []string          `json:"accepts"`
	Production    []string          `json:"production,omitempty"`
	Tests         []string          `json:"tests,omitempty"`
	Rejected      []string          `json:"rejected,omitempty"`
	RejectedTests []string          `json:"rejectedTests,omitempty"`
	Unresolved    bool              `json:"unresolved"`
	Fallback      *Span             `json:"fallback,omitempty"`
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

// StateTransition is a field write on the data flow into a result from
// one type-switch arm. Its caller may or may not feed that result back.
type StateTransition struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Write Span   `json:"write"`
	Via   []Span `json:"via,omitempty"`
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

// Comparisons describes the search space, independently of any findings.
type Comparisons struct {
	Functions int `json:"functions"`
	Indexed   int `json:"indexed"`
	Pairs     int `json:"pairs"`
	Limited   int `json:"limited"`
	Sections  int `json:"sections"`
}

// Consolidation covers one change. A caller and its repeated helpers
// form separate groups within the same change. Impact includes the original
// deletion, so its span must not be added to the estimated saving.
type Consolidation struct {
	Kind         string          `json:"kind"`
	Groups       []FunctionGroup `json:"groups"`
	Evidence     string          `json:"evidence"`
	MatchedLines int             `json:"matchedLines"`
	AddedLines   int             `json:"addedLines"`
	// NetLines is measured when Implementation is present and estimated
	// otherwise. Do not add a separate graph impact to the measured change.
	NetLines       int             `json:"netLines"`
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

// Improves requires a shorter result without adding control statements.
func (m *Implementation) Improves() bool {
	return m != nil && m.AfterLines < m.BeforeLines && m.After <= m.Before
}

// Combined is present only when all published implementations type-check
// together. Semantic evidence is specific to the individual proposals.
type Combined struct {
	Proposals int `json:"proposals"`
	EditCount int `json:"editCount"`
	Measured
}

type Measured struct {
	BeforeLines int `json:"linesBefore"`
	AfterLines  int `json:"linesAfter"`
	DecisionCount
}

// Reduction describes a measured improvement without including estimates.
func (m Measured) Reduction() string {
	text := fmt.Sprintf("reduces nonblank production lines by %d", m.BeforeLines-m.AfterLines)
	if m.Before > m.After {
		text += fmt.Sprintf(" and control statements by %d", m.Before-m.After)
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
	Reference Span          `json:"reference"`
	Siblings  []Span        `json:"siblings"`
	Section   bool          `json:"section,omitempty"`
	Evidence  string        `json:"evidence,omitempty"`
	Runs      []SharedLines `json:"runs,omitempty"`
}

// SharedLines names a contiguous run in the reference and in each
// sibling, in group order. Line numbers are one-based source lines.
type SharedLines struct {
	Reference int   `json:"reference"`
	Siblings  []int `json:"siblings"`
	Lines     int   `json:"lines"`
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
	Delivery      *Delivery         `json:"delivery,omitempty"`
	Position      string            `json:"position"`
	Kind          string            `json:"kind"`
	Keep          bool              `json:"keep"`
	Lines         int               `json:"lines"`
	Statements    Span              `json:"statements"`
	Unused        []Span            `json:"unused,omitempty"`
	TestOnly      []Span            `json:"testOnly,omitempty"`
	Signatures    []SignatureChange `json:"signatures,omitempty"`
	Tests         []Span            `json:"tests,omitempty"`
	TestHelpers   []Span            `json:"testHelpers,omitempty"`
	RepeatedTests []RepeatedTest    `json:"repeatedTests,omitempty"`
	Cascade       []Removal         `json:"cascade,omitempty"`
	Truncated     bool              `json:"truncated,omitempty"`
}

// RepeatedTest is conditional on both the arm and parameter removal.
type RepeatedTest struct {
	Name     string `json:"name"`
	Position string `json:"position"`
	SameAs   string `json:"sameAs"`
	Original string `json:"original"`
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

	if len(r.RepeatedTests) != 0 {
		test := r.RepeatedTests[0]
		text += fmt.Sprintf(
			". After removing unused parameters, %s repeats %s",
			test.Name,
			test.SameAs,
		)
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
	Checks         []Rejection    `json:"checks,omitempty"`
}

func (r *Report) comparison(change *Change, result model.Result) {
	if r != nil {
		r.Modeled++
	}

	if change.Proof == "" {
		change.Proof = unknownProof
	}

	switch {
	case result.All:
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

// TestCheck locates one invocation of a failure check.
type TestCheck struct {
	Test  string     `json:"test"`
	Check string     `json:"check"`
	Via   []TestCall `json:"via,omitempty"`
	Row   int        `json:"row,omitempty"`
}

// Requirement describes the original program. If the check passes, a
// normal return supplying its value cannot have used an excluded edge.
// Redirecting that edge can invalidate the premise. Recheck each edit.
type Requirement struct {
	TestCheck
	Predicate string     `json:"predicate"`
	Want      string     `json:"want"`
	Baseline  string     `json:"baseline"`
	Excludes  []Redirect `json:"excludes,omitempty"`
}

// Rejection identifies a failing check if reached after the edit.
// Baseline states whether the original predicate was known to pass.
type Rejection struct {
	TestCheck
	Baseline string `json:"baseline"`
}

// TestCall records a call to a test helper and, for literal tables,
// the one-based row that supplied its arguments.
type TestCall struct {
	Call string `json:"call"`
	Row  int    `json:"row,omitempty"`
}

func compareChecks(a, b Rejection) int {
	return cmp.Or(
		compareInvocations(a.TestCheck, b.TestCheck),
		strings.Compare(a.Baseline, b.Baseline),
	)
}

func compareInvocations(a, b TestCheck) int {
	return cmp.Or(strings.Compare(a.Test, b.Test), strings.Compare(a.Check, b.Check),
		cmp.Compare(a.Row, b.Row), slices.CompareFunc(a.Via, b.Via, func(x, y TestCall) int {
			return cmp.Or(strings.Compare(x.Call, y.Call), cmp.Compare(x.Row, y.Row))
		}))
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

const maxOperands = 128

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

	// Control flow can hide a check even if every input is known.
	unreachedCheck
	sharedFailure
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
	unreachedCheck:  "check ruled out by earlier control flow",
	sharedFailure:   "another path to the same failure",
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

func rankObstacles(counts map[causes]*Obstacle) []Obstacle {
	ranked := make([]Obstacle, 0, len(counts))
	for _, item := range counts {
		ranked = append(ranked, *item)
	}

	slices.SortFunc(ranked, func(a, b Obstacle) int {
		return cmp.Or(
			cmp.Compare(b.Alone, a.Alone),
			cmp.Compare(b.Decisions, a.Decisions),
			strings.Compare(a.Reason, b.Reason),
		)
	})

	return ranked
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
	requiredProof   = "forces failure if checked"
	differentProof  = "different return"
	unknownProof    = "unresolved"
)

func (c *choices) equivalent(keep int, scope string) {
	if c != nil {
		c[keep].Proof = equivalentProof
		c[keep].EquivalentFor = scope
	}
}

func (c *choices) record(keep int, proof string) {
	if c != nil {
		c[keep].Proof = proof
	}
}

func (edits changes) summarize(r *Report) {
	r.Candidates = len(edits) * len(choices{})
	for _, pair := range edits {
		for _, change := range pair {
			if change.Proof == "" {
				continue
			}

			if change.Proof == unknownProof && change.Counterexample != nil {
				change.Proof = differentProof
			}

			r.Edits++
			if !r.recordProof(change) {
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

func (r *Report) recordProof(change Change) bool {
	switch change.Proof {
	case equivalentProof:
		r.Equivalent++
	case unassertedProof:
		r.Unasserted++
	case rejectedProof:
		r.Rejected++
	case requiredProof:
		r.Required++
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
