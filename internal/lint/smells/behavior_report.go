package smells

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"github.com/manuel-huez/slopelint/internal/lint/sharing"
	"golang.org/x/tools/go/ssa"
)

// SiblingClone is advisory. Similar operations alone cannot prove equivalence.
const SiblingClone = "sibling_clone"

// Consolidations is collected by the standalone driver. The Go analysis
// driver cannot distinguish a warning from a blocking diagnostic.
type Consolidations struct {
	FixedUTC bool
	sharing.Search
	ReuseOutputs func(a, b *ssa.Function) (bool, func())
	Comparisons  observe.Comparisons
	Plans        []Plan
}

// Only equivalent whole functions have a redirect to simulate.
type Plan struct {
	Keep, Drop *ast.FuncDecl
	Diagnostic string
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

	reports = reports.visible(plans != nil)
	if plans != nil {
		reports = append(
			reports,
			reports.sharedBodies(analysis, byDecl, plans, lists)...)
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

// Only regions with a checked implementation can introduce new sharing
// diagnostics. Stronger proofs keep their severity and location.
func (existing behaviorReports) sharedBodies(
	analysis *behaviorSSAAnalysis,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
	plans *Consolidations,
	lists []*behaviorBlockList,
) behaviorReports {
	plans.Forward = directDelegate
	plans.ParamLimit = funcParamLimit
	plans.FitsHelper = helperFits
	eligible := map[*ast.FuncDecl]bool{}

	for _, functions := range analysis.candidates {
		for _, fn := range functions {
			if d, ok := fn.syntax.(*ast.FuncDecl); ok {
				eligible[d] = true
			}
		}
	}

	for _, r := range existing {
		if (r.kind == behaviorCloneKind || r.sameDecision) &&
			r.target.kind == behaviorCandidateFunction {
			delete(eligible, r.target.fn)
			delete(eligible, r.source.fn)
		}
	}

	blocks := make([]sharing.Block, 0, len(lists))
	for _, l := range lists {
		if eligible[l.decl] {
			blocks = append(blocks, l.operations())
		}
	}

	var reports behaviorReports

	for _, m := range plans.Find(blocks, &plans.Comparisons) {
		shared := sharedReport(m, byDecl)
		if !existing.enrich(shared, m, byDecl) {
			reports = append(reports, shared)
		}
	}

	return reports
}

// A stronger diagnostic can already own one of the repeated regions.
// Keep its severity and position. Attach the complete checked edit once.
func (existing behaviorReports) enrich(
	shared behaviorReport,
	match sharing.Match,
	byDecl map[*ast.FuncDecl]*behaviorCandidate,
) bool {
	for i := range existing {
		r := &existing[i]
		if r.plan != nil || r.sameDecision {
			continue
		}

		if !r.target.inMatch(match, byDecl) || !r.source.inMatch(match, byDecl) {
			continue
		}

		plan := r.consolidation()
		if plan == nil {
			continue
		}

		r.plan = plan
		r.message += fmt.Sprintf(
			". %s %s across %d sites",
			match.Action,
			match.Name,
			len(match.Members),
		)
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

func (c *behaviorCandidate) inMatch(
	m sharing.Match,
	owners map[*ast.FuncDecl]*behaviorCandidate,
) bool {
	return slices.ContainsFunc(m.Members, func(site sharing.Site) bool {
		if c.kind == behaviorCandidateFunction {
			return site.Decl == c.fn && !site.Start.IsValid()
		}

		return c.pkg == owners[site.Decl].pkg && site.Decl.Pos() == c.decl &&
			(!site.Start.IsValid() || site.Start <= c.pos && site.End >= c.end)
	})
}

func sharedReport(m sharing.Match, byDecl map[*ast.FuncDecl]*behaviorCandidate) behaviorReport {
	member := func(site sharing.Site) *behaviorCandidate {
		c := *byDecl[site.Decl]
		if site.Start.IsValid() {
			c.pos, c.end = site.Start, site.End
			c.kind = behaviorCandidateBlock
		}

		return &c
	}
	left, right := member(m.Members[0]), member(m.Members[1])

	group := observe.FunctionGroup{
		Reference: left.span(),
		Section:   right.kind == behaviorCandidateBlock,
	}
	for _, site := range m.Members[1:] {
		group.Siblings = append(group.Siblings, member(site).span())
	}

	text := fmt.Sprintf(
		"%s %s across %d sites, including %q and %q at %s",
		m.Action,
		m.Name,
		len(m.Members),
		right.name,
		left.name,
		behaviorPositionText(left),
	)
	delta := m.Change.BeforeLines - m.Change.AfterLines
	matched := max(m.Repeated, delta)
	proposal := observe.Consolidation{
		Kind:           SiblingClone,
		Groups:         []observe.FunctionGroup{group},
		Evidence:       m.Change.Proof,
		MatchedLines:   matched,
		AddedLines:     matched - delta,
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

		const helperLines = 2 // signature and closing brace

		estimate.AddedLines = source.cost.extraction() + target.cost.extraction() + helperLines
		if source.cost.result || target.cost.result {
			estimate.AddedLines++
		}
	} else {
		// Retain both declarations until the call graph shows that the
		// callers can name one survivor and the other can disappear.
		estimate.MatchedLines = min(source.bodyLines(), target.bodyLines())
		estimate.AddedLines = 4 // two calls, signature and closing brace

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
	)

	switch {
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

// Resolve overlapping diagnostics before attaching checked edits.
// Otherwise a hidden fragment can consume the only proposal for a family.
func (reports behaviorReports) visible(includeWarnings bool) behaviorReports {
	slices.SortStableFunc(reports, compareReports)

	covered := make(map[*Package][]behaviorSpan)

	return slices.DeleteFunc(reports, func(r behaviorReport) bool {
		pkg := r.target.pkg
		if !includeWarnings && r.kind == SiblingClone ||
			behaviorSpanCovered(r.target, covered[pkg]) {
			return true
		}

		covered[pkg] = append(covered[pkg], behaviorSpan{start: r.target.pos, end: r.target.end})

		return false
	})
}

func (reports behaviorReports) findings(plans *Consolidations) map[*Package][]Finding {
	sinks := make(map[*Package]*findingSink)

	for _, r := range reports {
		pkg := r.target.pkg
		if sinks[pkg] == nil {
			sinks[pkg] = newFindingSink(pkg.FSet)
		}

		if plans != nil {
			if plan := r.consolidation(); plan != nil {
				plan.Diagnostic = r.message
				plans.Plans = append(plans.Plans, *plan)
			}
		}

		sinks[pkg].report(r.target.pos, r.kind, r.message)
	}

	findings := make(map[*Package][]Finding, len(sinks))
	for pkg, sink := range sinks {
		findings[pkg] = sink.findings
	}

	return findings
}
