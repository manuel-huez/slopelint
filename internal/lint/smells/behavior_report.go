package smells

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
	"github.com/manuel-huez/slopelint/internal/lint/sharing"
	"github.com/manuel-huez/slopelint/internal/lint/smells/sibling"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// SiblingClone is advisory. Similar operations alone cannot prove equivalence.
const SiblingClone = "sibling_clone"

// Consolidations is collected by the standalone driver. The Go analysis
// driver cannot distinguish a warning from a blocking diagnostic.
type Consolidations struct {
	FixedUTC     bool
	Reuse        rewrite.Reuse
	ReuseOutputs func(a, b *ssa.Function) (bool, func())
	Comparisons  observe.Comparisons
	Plans        []Plan
}

// Only equivalent whole functions have a redirect to simulate.
type Plan struct {
	Keep, Drop *ast.FuncDecl
	Proposal   observe.Consolidation
}

type behaviorReport struct {
	source, target *behaviorCandidate
	kind, message  string
	plan           *Plan
	parameters     int
	sameDecision   bool
}

type behaviorReports []behaviorReport

func cloneReports(candidates []behaviorCandidate) behaviorReports {
	var reports behaviorReports

	for _, match := range exactBehaviorMatches(candidates) {
		r := behaviorReport{
			source:  match.source,
			target:  match.target,
			kind:    behaviorCloneKind,
			message: behaviorCloneMessage(match),
		}
		if (r.source.effects|r.target.effects)&behaviorEffectOpaque != 0 {
			r.conditional()
		}

		reports = append(reports, r)
	}

	for _, group := range parametricGroups(candidates) {
		matches := parametricFindings(group)
		if slices.ContainsFunc(
			group,
			func(c *behaviorCandidate) bool { return c.effects&behaviorEffectOpaque != 0 },
		) {
			for i := range matches {
				matches[i].conditional()
			}
		}

		reports = append(reports, matches...)
	}

	return reports
}

func (r *behaviorReport) conditional() {
	if r.kind == behaviorCloneKind && r.target.kind == behaviorCandidateFunction {
		r.message = fmt.Sprintf(
			"compare %q with %q at %s. The operations match",
			r.target.name,
			r.source.name,
			r.source.pkg.TypesPkg.Path()+"/"+behaviorPositionText(r.source),
		)
	}

	r.kind = SiblingClone
	r.message += ". Check whether a callback or external call depends on its caller"
}

func (p *Package) excludedBody(n ast.Node) bool {
	return astutil.TargetDependent(
		p.TypesInfo,
		n,
		func(obj types.Object) bool { return p.Excluded[obj] },
	)
}

func (reports behaviorReports) compare(
	pkgs []*Package,
	analysis *behaviorSSAAnalysis,
	plans *Consolidations,
	lists []*behaviorBlockList,
) behaviorReports {
	byDecl := make(map[*ast.FuncDecl]*behaviorCandidate)

	for _, pkg := range pkgs {
		for _, fn := range analysis.named[pkg] {
			decl := fn.syntax.(*ast.FuncDecl)
			byDecl[decl] = &behaviorCandidate{
				pkg:  pkg,
				fn:   decl,
				name: fn.name,
				pos:  fn.pos.start,
				end:  fn.pos.end,
				kind: behaviorCandidateFunction,
			}
		}
	}

	if plans != nil {
		plans.Comparisons.Functions = len(byDecl)
		reports = append(reports, reports.decisions(pkgs, analysis, byDecl, plans)...)
	}

	for _, match := range algorithmMatches(pkgs, analysis, plans != nil && plans.FixedUTC) {
		if !match.proven && plans == nil {
			continue
		}

		left, right := byDecl[match.left], byDecl[match.right]

		kind := behaviorCloneKind
		if !match.proven {
			kind = SiblingClone
		}

		reports = append(
			reports,
			behaviorReport{source: left, target: right, kind: kind, message: fmt.Sprintf(
				"compare %q with %q at %s. %s",
				right.name,
				left.name,
				left.pkg.TypesPkg.Path()+"/"+behaviorPositionText(left),
				match.evidence,
			)},
		)
	}

	if plans != nil {
		reports = append(
			reports,
			reports.siblings(pkgs, analysis, byDecl, plans, lists)...)
	}

	return reports
}

// Keep one source from each existing clone group in the comparison. A
// third implementation can agree on the result without sharing the code.
// Visit short implementations first so each alternative gets its own target.
func (reports behaviorReports) decisions(
	pkgs []*Package,
	analysis *behaviorSSAAnalysis,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
	plans *Consolidations,
) behaviorReports {
	existing := make(map[*ast.FuncDecl]bool)

	for _, r := range reports {
		if r.kind == behaviorCloneKind {
			existing[r.target.fn] = true
		}
	}

	type candidate struct {
		fn    behaviorSSAFunction
		dst   *behaviorCandidate
		lines int
	}

	var choices []candidate

	eligible := make(map[*ssa.Function]bool)

	for _, pkg := range pkgs {
		for _, fn := range analysis.candidates[pkg] {
			decl, ok := fn.syntax.(*ast.FuncDecl)
			if !ok || !algorithmBounded(decl.Body.List) {
				continue
			}

			eligible[fn.fn] = true

			if existing[decl] {
				continue
			}

			dst := byDecl[decl]
			choices = append(choices, candidate{fn, dst, dst.bodyLines()})
		}
	}

	slices.SortStableFunc(choices, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.lines, b.lines), cmp.Compare(a.fn.name, b.fn.name))
	})

	index := model.Decisions{Eligible: eligible, Reuse: plans.ReuseOutputs}

	var matches behaviorReports

	for _, choice := range choices {
		peer := index.Match(choice.fn.fn, choice.fn.signature)
		if peer == nil || choice.lines <= algorithmPair {
			continue
		}

		decl, _ := peer.Syntax().(*ast.FuncDecl)
		src, dst := byDecl[decl], choice.dst
		matches = append(
			matches,
			behaviorReport{
				source:       src,
				target:       dst,
				kind:         SiblingClone,
				sameDecision: true,
				message: fmt.Sprintf(
					"compare %q with %q at %s. Both compute the same result for every input in this build. Share the decision if the two rules should change together",
					dst.name,
					src.name,
					src.pkg.TypesPkg.Path()+"/"+behaviorPositionText(src),
				),
			},
		)
	}

	return matches
}

// Stronger whole-function and block proofs keep their precedence. Compare
// remaining full implementations before falling back to operation similarity.
func (existing behaviorReports) sharedBodies(
	pkgs []*Package,
	analysis *behaviorSSAAnalysis,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
	shapes map[*ast.FuncDecl]uint64,
	used cloneCoverage,
	reuse rewrite.Reuse,
) behaviorReports {
	var reports behaviorReports

	for _, pkg := range pkgs {
		var groups [][]*ast.FuncDecl

		index := make(map[uint64]int)

		for _, fn := range analysis.candidates[pkg] {
			decl, _ := fn.syntax.(*ast.FuncDecl)

			key, ok := shapes[decl]
			if !ok {
				continue
			}

			i, exists := index[key]
			if !exists {
				i = len(groups)
				index[key] = i

				groups = append(groups, nil)
			}

			groups[i] = append(groups[i], decl)
		}

		src := rewrite.Package{
			FSet:      pkg.FSet,
			Files:     pkg.CompiledFiles,
			TypesPkg:  pkg.TypesPkg,
			TypesInfo: pkg.TypesInfo,
		}
		for _, match := range sharing.Find(src, groups, funcParamLimit, reuse) {
			shared := sharedReport(match, byDecl)

			attached := existing.enrich(shared, match)
			if !attached && slices.ContainsFunc(match.Members, func(fn *ast.FuncDecl) bool {
				return used.overlaps(pkg.FSet, fn)
			}) {
				continue
			}

			for _, decl := range match.Members {
				used.reported[decl] = true
			}

			if !attached {
				reports = append(reports, shared)
			}
		}
	}

	return reports
}

// A parametric diagnostic can already own one of the repeated regions.
// Keep its severity and position. Attach the complete checked edit once.
func (existing behaviorReports) enrich(shared behaviorReport, match sharing.Match) bool {
	contains := func(c *behaviorCandidate) bool {
		return c.pkg == shared.target.pkg &&
			slices.ContainsFunc(match.Members, func(f *ast.FuncDecl) bool {
				return f == c.fn || f.Pos() == c.decl
			})
	}

	for i := range existing {
		r := &existing[i]
		if r.plan != nil || r.sameDecision || r.kind == behaviorCloneKind || !contains(r.target) ||
			!contains(r.source) {
			continue
		}

		plan := r.consolidation()
		if plan == nil {
			continue
		}

		r.plan = plan
		r.message += fmt.Sprintf(". %s shares %d bodies", match.Name, len(match.Members))
		p := shared.plan.Proposal
		p.Kind = r.kind
		p.Evidence = r.message + ". " + p.Evidence
		// A block can start on a different line than its function. The
		// diagnostic location stays first, but the edit covers every body.
		if plan.Proposal.Groups[0].Siblings[0].Position != p.Groups[0].Siblings[0].Position {
			p.Groups = append(plan.Proposal.Groups, p.Groups...)
		}

		plan.Proposal = p

		return true
	}

	return false
}

func (used cloneCoverage) overlaps(set *token.FileSet, fn *ast.FuncDecl) bool {
	if used.reported[fn] {
		return true
	}

	f := set.File(fn.Pos())
	for line := range used.lines[f] {
		if f.Line(fn.Pos()) <= line && line <= f.Line(fn.End()) {
			return true
		}
	}

	return false
}

func sharedReport(m sharing.Match, byDecl map[*ast.FuncDecl]*behaviorCandidate) behaviorReport {
	left, right := byDecl[m.Members[0]], byDecl[m.Members[1]]

	group := observe.FunctionGroup{Reference: left.span()}
	for _, fn := range m.Members[1:] {
		group.Siblings = append(group.Siblings, byDecl[fn].span())
	}

	text := fmt.Sprintf(
		"compare %q with %q at %s. Share %d bodies using %s. Type checking and expansion matched each caller",
		right.name,
		left.name,
		behaviorPositionText(left),
		len(m.Members),
		m.Name,
	)
	delta := m.Change.BeforeLines - m.Change.AfterLines
	proposal := observe.Consolidation{
		Kind:           SiblingClone,
		Groups:         []observe.FunctionGroup{group},
		Evidence:       m.Change.Proof,
		MatchedLines:   m.Repeated,
		AddedLines:     max(0, m.Repeated-delta),
		NetLines:       delta,
		Implementation: m.Change,
	}

	return behaviorReport{
		source:  left,
		target:  right,
		kind:    SiblingClone,
		message: text,
		plan:    &Plan{Proposal: proposal},
	}
}

func (reports behaviorReports) siblings(
	pkgs []*Package,
	analysis *behaviorSSAAnalysis,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
	plans *Consolidations,
	lists []*behaviorBlockList,
) behaviorReports {
	// Attach a generated implementation to the same (widest) diagnostic
	// that will survive removal of overlapping code sections.
	slices.SortStableFunc(reports, compareReports)
	used := reports.occupied()
	stats := &plans.Comparisons

	byFunction := make(map[*ast.FuncDecl]*sibling.Function)

	var search sibling.Index

	shapes := make(map[*ast.FuncDecl]uint64)

	for _, pkg := range pkgs {
		for _, fn := range analysis.named[pkg] {
			decl := fn.syntax.(*ast.FuncDecl)
			if used.proven[decl] {
				continue
			}

			file := pkg.FSet.File(decl.Pos())

			source := &sibling.Function{
				Decl: decl, Package: pkg.TypesPkg.Path(), Signature: fn.signature,
				Filename: file.Name(), Span: byDecl[decl].span(), Reserved: used.lines[file],
			}
			if source.Span.Lines < sibling.MinLines {
				continue
			}

			siblingSteps(pkg, source, analysis)

			if len(source.Steps) > sibling.MaxSteps {
				stats.Limited++
				continue
			}

			byFunction[decl] = source
			shapes[decl] = search.Add(source)
		}
	}

	for _, list := range lists {
		source := byFunction[list.decl]
		if source == nil {
			continue
		}

		for i, stmt := range list.stmts {
			limit := min(i+behaviorMaxBlockSpan, len(list.stmts)) - 1
			source.Units = append(source.Units, sibling.Unit{
				List: list.stmts[0].node.Pos(), Index: i, Cost: list.sectionCost,
				First: stmt.firstLine, Last: stmt.lastLine, Limit: list.stmts[limit].lastLine,
			})
		}
	}

	shared := reports.sharedBodies(pkgs, analysis, byDecl, shapes, used, plans.Reuse)

	return append(shared, siblingReports(search.Compare(used.reported, stats), byDecl)...)
}

// A checked edit may strengthen a reported match. Once proven, a whole
// function needs no further search. Disjoint sections stay eligible.
type cloneCoverage struct {
	reported, proven map[*ast.FuncDecl]bool
	lines            map[*token.File]map[int]bool
}

func (reports behaviorReports) occupied() cloneCoverage {
	used := cloneCoverage{
		reported: make(map[*ast.FuncDecl]bool),
		proven:   make(map[*ast.FuncDecl]bool),
		lines:    make(map[*token.File]map[int]bool),
	}

	for _, r := range reports {
		for _, c := range []*behaviorCandidate{r.source, r.target} {
			if c.fn != nil {
				used.reported[c.fn] = true
				if r.kind == behaviorCloneKind || r.sameDecision {
					used.proven[c.fn] = true
				}

				continue
			}

			f := c.pkg.FSet.File(c.pos)
			if used.lines[f] == nil {
				used.lines[f] = make(map[int]bool)
			}

			end := f.PositionFor(c.end-1, false).Line
			for line := f.PositionFor(c.pos, false).Line; line <= end; line++ {
				used.lines[f][line] = true
			}
		}
	}

	return used
}

func siblingReports(
	matches []sibling.Match,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
) behaviorReports {
	var findings behaviorReports

	for _, match := range matches {
		left := match.Groups[0].Reference
		right := *byDecl[match.Target]

		verb := "compare"
		if match.Groups[0].Section {
			verb = "compare the repeated section in"
		}

		if match.Start.IsValid() {
			file := right.pkg.FSet.File(right.pos)

			right.pos = file.LineStart(match.Start.Line) + token.Pos(match.Start.Column-1)
			if next := match.Start.Line + match.Groups[0].Siblings[0].Lines; next <= file.LineCount() {
				right.end = min(right.end, file.LineStart(next))
			}
		}

		msg := fmt.Sprintf(
			"%s %q with %q at %s. %s", verb,
			right.name,
			left.Name,
			match.ReferencePackage+"/"+filepath.Base(left.Position),
			match.Evidence,
		)
		if len(match.Groups) > 1 {
			msg += fmt.Sprintf(
				". Linked helpers include %q and %q",
				match.Groups[1].Reference.Name,
				match.Groups[1].Siblings[0].Name,
			)
		}

		proposal := observe.Consolidation{
			Kind:         SiblingClone,
			Groups:       match.Groups,
			Evidence:     match.Evidence,
			MatchedLines: match.Matched,
			AddedLines:   match.Added,
			NetLines:     match.Matched - match.Added,
		}
		findings = append(
			findings,
			behaviorReport{
				target:  &right,
				kind:    SiblingClone,
				message: msg,
				plan:    &Plan{Proposal: proposal},
			},
		)
	}

	return findings
}

func siblingSteps(pkg *Package, source *sibling.Function, analysis *behaviorSSAAnalysis) {
	file := pkg.FSet.File(source.Decl.Pos())
	slots := make(map[types.Object]int)

	var stack []ast.Node

	add := func(op sibling.Step, at token.Pos) {
		if op.Kind == "" || len(source.Steps) > sibling.MaxSteps {
			return
		}

		pos := file.PositionFor(at, false)
		op.Line, op.Column = pos.Line, pos.Column
		source.Steps = append(source.Steps, op)
	}

	ast.Inspect(source.Decl.Body, func(node ast.Node) bool {
		if node == nil {
			enclosing := stack[len(stack)-1]
			stack = stack[:len(stack)-1]

			if enclosing == source.Decl.Body {
				return true
			}

			switch enclosing.(type) {
			case *ast.BlockStmt, *ast.CompositeLit, *ast.CallExpr:
				add(
					sibling.Step{
						Kind:  fmt.Sprintf("close%T", enclosing),
						Opens: file.PositionFor(enclosing.Pos(), false).Line,
					},
					enclosing.End()-1,
				)
			}

			return true
		}

		if len(source.Steps) > sibling.MaxSteps {
			return false
		}

		if id, ok := node.(*ast.Ident); ok {
			add(siblingSymbol(pkg.TypesInfo, id, stack, slots), id.Pos())
		} else {
			add(siblingStep(pkg.TypesInfo, node, analysis), node.Pos())
		}

		stack = append(stack, node)

		return true
	})
}

func siblingStep(info *types.Info, node ast.Node, analysis *behaviorSSAAnalysis) sibling.Step {
	switch n := node.(type) {
	case *ast.ExprStmt, *ast.ParenExpr, *ast.SelectorExpr, *ast.BlockStmt:
		return sibling.Step{}
	case *ast.BasicLit:
		// Literal spelling belongs to detail. A rune and an integer can
		// have the same type after assignment or comparison.
		return sibling.Step{Kind: "literal", Key: n.Value}
	case *ast.RangeStmt, *ast.ForStmt:
		return sibling.Step{Kind: "loop"}
	case *ast.CallExpr:
		fn, ok := typeutil.Callee(info, n).(*types.Func)
		if !ok {
			return sibling.Step{Kind: behaviorNodeTag(n)}
		}

		key := FuncObjectKey(fn)

		op := sibling.Step{Kind: "call", Key: key, Label: behaviorFunctionName(fn)}
		if target := analysis.objectTargets[key]; target != nil {
			op.Call, _ = target.Syntax().(*ast.FuncDecl)
			if summary, ok := analysis.objectSummary[key]; ok {
				op.Key = summary.digest
			}
		}

		return op
	}

	return sibling.Step{Kind: behaviorNodeTag(node)}
}

func siblingSymbol(
	info *types.Info,
	id *ast.Ident,
	stack []ast.Node,
	slots map[types.Object]int,
) sibling.Step {
	obj := info.ObjectOf(id)
	if behaviorNormalizableObject(obj) {
		if slots[obj] == 0 {
			slots[obj] = len(slots) + 1
		}

		if info.Defs[id] != nil {
			return sibling.Step{Kind: "bind", Slot: slots[obj]}
		}

		return sibling.Step{Kind: "local", Slot: slots[obj]}
	}

	switch v := obj.(type) {
	case *types.PkgName:
		return sibling.Step{}
	case *types.Func:
		// The CallExpr already represents its callee. A function passed
		// as an argument is a separate value, not a call to that helper.
		if siblingCallee(id, stack) {
			return sibling.Step{}
		}

		return sibling.Step{Kind: "function", Key: FuncObjectKey(v), Label: behaviorFunctionName(v)}
	case *types.Var:
		if v.IsField() {
			return sibling.Step{
				Kind:  "field",
				Key:   siblingField(info, stack, v),
				Label: "." + v.Name(),
			}
		}

		return sibling.Step{Kind: "global", Key: behaviorGlobalKey(v), Label: v.Name()}
	case *types.TypeName:
		return sibling.Step{Kind: "named-type", Key: behaviorGlobalKey(v)}
	case *types.Const:
		return sibling.Step{Kind: "constant", Key: v.Val().ExactString()}
	}

	return sibling.Step{Kind: "id:" + id.Name}
}

func siblingCallee(id *ast.Ident, stack []ast.Node) bool {
	for _, parent := range slices.Backward(stack) {
		switch n := parent.(type) {
		case *ast.SelectorExpr, *ast.ParenExpr, *ast.IndexExpr, *ast.IndexListExpr:
			continue
		case *ast.CallExpr:
			return id == astutil.CalleeIdent(n.Fun)
		}

		break
	}

	return false
}

func siblingField(info *types.Info, stack []ast.Node, field *types.Var) string {
	switch x := stack[len(stack)-1].(type) {
	case *ast.SelectorExpr:
		if sel := info.Selections[x]; sel != nil && sel.Kind() == types.FieldVal {
			return behaviorFieldKey(behaviorSelectionOwner(sel), field.Name())
		}
	case *ast.KeyValueExpr:
		if literal, ok := stack[len(stack)-2].(*ast.CompositeLit); ok {
			return behaviorFieldKey(info.TypeOf(literal), field.Name())
		}
	}

	return behaviorGlobalKey(field)
}

func (c *behaviorCandidate) span() observe.Span {
	pos := c.pkg.FSet.PositionFor(c.pos, false)

	return observe.Span{
		Name:     c.name,
		Position: pos.String(),
		Lines:    c.pkg.FSet.PositionFor(c.end-1, false).Line - pos.Line + 1,
	}
}

func (r behaviorReport) consolidation() *Plan {
	if r.plan != nil {
		return r.plan
	}

	source, target := r.source, r.target

	block := target.kind == behaviorCandidateBlock
	if !block && (source.fn == nil || target.fn == nil) {
		return nil
	}

	src, dst := source.span(), target.span()
	plan := &Plan{Proposal: observe.Consolidation{
		Kind: r.kind,
		Groups: []observe.FunctionGroup{
			{Reference: src, Siblings: []observe.Span{dst}, Section: block},
		},
		Evidence: r.message,
	}}
	estimate := &plan.Proposal

	if block {
		estimate.MatchedLines = min(source.cost.lines, target.cost.lines)
		estimate.AddedLines = source.cost.extraction().Add(target.cost.extraction()).Total()
	} else {
		// Retain both declarations until the call graph shows that the
		// callers can name one survivor and the other can disappear.
		estimate.MatchedLines = min(source.bodyLines(), target.bodyLines())
		estimate.AddedLines = sibling.Cost{Lines: 1 + len(estimate.Groups[0].Siblings)}.Total()

		if r.kind == behaviorCloneKind || r.sameDecision {
			plan.Keep, plan.Drop = source.fn, target.fn
		}
	}

	estimate.AddedLines += r.parameters
	if source.pkg != target.pkg {
		estimate.AddedLines++
	}

	estimate.NetLines = max(0, estimate.MatchedLines-estimate.AddedLines)

	return plan
}

func (c *behaviorCandidate) bodyLines() int {
	body := c.fn.Body.List
	if len(body) == 0 {
		return 0
	}

	file := c.pkg.FSet.File(c.pos)
	first := file.PositionFor(body[0].Pos(), false).Line

	return file.PositionFor(body[len(body)-1].End()-1, false).Line - first + 1
}

func (r behaviorReport) priority() int {
	const (
		whole = iota
		parameterized
		fragments
		parameterizedFragments
		suggestions
		suggestedFragments
		patterns
	)

	switch {
	case r.plan != nil && r.plan.Proposal.Implementation == nil:
		return patterns
	case r.kind == SiblingClone && r.target.kind == behaviorCandidateBlock:
		return suggestedFragments
	case r.kind == SiblingClone:
		return suggestions
	case r.target.kind == behaviorCandidateBlock && r.kind == parametricCloneKind:
		return parameterizedFragments
	case r.target.kind == behaviorCandidateBlock:
		return fragments
	case r.kind == parametricCloneKind:
		return parameterized
	default:
		return whole
	}
}

func compareReports(a, b behaviorReport) int {
	return cmp.Or(
		cmp.Compare(a.priority(), b.priority()),
		cmp.Compare(a.parameters, b.parameters),
		cmp.Compare(b.target.weight, a.target.weight),
	)
}

// Prefer a whole function over its fragments and an existing proof over
// a recommendation. Emit one finding for each covered source region.
func (reports behaviorReports) findings(plans *Consolidations) map[*Package][]Finding {
	slices.SortStableFunc(reports, compareReports)

	covered := make(map[*Package][]behaviorSpan)
	sinks := make(map[*Package]*findingSink)

	for _, r := range reports {
		if plans == nil && r.kind == SiblingClone {
			continue
		}

		pkg := r.target.pkg
		if behaviorSpanCovered(r.target, covered[pkg]) {
			continue
		}

		if sinks[pkg] == nil {
			sinks[pkg] = newFindingSink(pkg.FSet)
		}

		if plans != nil {
			if plan := r.consolidation(); plan != nil {
				plans.Plans = append(plans.Plans, *plan)
			}
		}

		sinks[pkg].report(r.target.pos, r.kind, r.message)
		covered[pkg] = append(covered[pkg], behaviorSpan{start: r.target.pos, end: r.target.end})
	}

	findings := make(map[*Package][]Finding, len(sinks))
	for pkg, sink := range sinks {
		findings[pkg] = sink.findings
	}

	return findings
}
