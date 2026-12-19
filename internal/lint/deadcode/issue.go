package deadcode

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

func (graph *deadCodeGraph) findings(
	live map[string]struct{},
	refs map[string]string,
) []Finding {
	dead := make(map[string]deadCodeDecl)

	for obj, decl := range graph.candidates {
		if _, ok := live[obj]; ok {
			continue
		}

		dead[obj] = decl
	}

	groups := graph.groups(dead, refs)

	findings := make([]Finding, 0, len(groups))
	for _, group := range groups {
		findings = append(findings, group.issue())
	}

	return findings
}

func (graph *deadCodeGraph) groups(
	dead map[string]deadCodeDecl,
	refs map[string]string,
) []*deadCodeGroup {
	if len(dead) == 0 {
		return nil
	}

	edges := graph.unreachableSubgraphEdges(dead)
	finished := deadCodeFinishOrder(dead, edges)
	components, members := deadCodeComponents(finished, edges.reversed())
	groups := deadCodeSourceComponents(dead, edges, components, members, refs)

	slices.SortFunc(groups, func(a, b *deadCodeGroup) int {
		return compareDeadCodeDecl(a.root, b.root)
	})

	return groups
}

type deadCodeEdges map[string]map[string]struct{}

func (graph *deadCodeGraph) unreachableSubgraphEdges(
	dead map[string]deadCodeDecl,
) deadCodeEdges {
	edges := make(deadCodeEdges, len(dead))

	for from := range dead {
		for to := range graph.edges[from] {
			if _, ok := dead[to]; ok {
				edges.add(from, to)
			}
		}
	}

	// A dead type owns dead fields and methods even though type reachability must
	// not keep each member live. Ownership only suppresses diagnostic cascades.
	for key, decl := range dead {
		if _, ok := dead[decl.owner]; ok {
			edges.add(decl.owner, key)
		}
	}

	return edges
}

func (edges deadCodeEdges) add(from string, to string) {
	if from == "" || to == "" || from == to {
		return
	}

	if edges[from] == nil {
		edges[from] = make(map[string]struct{})
	}

	edges[from][to] = struct{}{}
}

func (edges deadCodeEdges) reversed() deadCodeEdges {
	reverse := make(deadCodeEdges, len(edges))

	for from, nextKeys := range edges {
		for to := range nextKeys {
			reverse.add(to, from)
		}
	}

	return reverse
}

func deadCodeFinishOrder(
	dead map[string]deadCodeDecl,
	edges deadCodeEdges,
) []string {
	visited := make(map[string]struct{}, len(dead))
	finished := make([]string, 0, len(dead))

	var visit func(string)

	visit = func(key string) {
		if _, ok := visited[key]; ok {
			return
		}

		visited[key] = struct{}{}
		for next := range edges[key] {
			visit(next)
		}

		finished = append(finished, key)
	}

	for key := range dead {
		visit(key)
	}

	return finished
}

func deadCodeComponents(
	finished []string,
	reverse deadCodeEdges,
) (map[string]int, [][]string) {
	components := make(map[string]int, len(finished))
	componentDecls := make([][]string, 0)

	var assign func(string, int)

	assign = func(key string, component int) {
		if _, ok := components[key]; ok {
			return
		}

		components[key] = component
		componentDecls[component] = append(componentDecls[component], key)

		for previous := range reverse[key] {
			assign(previous, component)
		}
	}

	for _, key := range slices.Backward(finished) {
		if _, ok := components[key]; ok {
			continue
		}

		component := len(componentDecls)
		componentDecls = append(componentDecls, nil)

		assign(key, component)
	}

	return components, componentDecls
}

type deadCodeGroup struct {
	root             deadCodeDecl
	functions, lines int
	test             string
}

// Components arrive in topological order, with cycles already collapsed.
// Attribute a dependency to a root only if all paths to it start at that
// root. Propagate shared ownership so no two groups count the same helper.
func deadCodeSourceComponents(
	dead map[string]deadCodeDecl,
	edges deadCodeEdges,
	components map[string]int,
	members [][]string,
	refs map[string]string,
) []*deadCodeGroup {
	owners := make([]*deadCodeGroup, len(members))
	shared := &deadCodeGroup{}

	var roots []*deadCodeGroup

	for component, keys := range members {
		group := owners[component]
		if group == nil {
			first := slices.MinFunc(keys, func(a, b string) int {
				return compareDeadCodeDecl(dead[a], dead[b])
			})
			group = &deadCodeGroup{root: dead[first]}
			roots = append(roots, group)
		}

		for _, key := range keys {
			if group != shared {
				group.include(dead[key], refs[key])
			}

			for to := range edges[key] {
				next := components[to]
				if next == component {
					continue
				}

				if owners[next] == nil {
					owners[next] = group
				} else if owners[next] != group {
					owners[next] = shared
				}
			}
		}
	}

	return roots
}

func (group *deadCodeGroup) include(decl deadCodeDecl, test string) {
	if test != "" {
		reference := decl.name + " in " + test
		if group.test == "" || reference < group.test {
			group.test = reference
		}
	}

	if fn, ok := decl.node.(*ast.FuncDecl); ok {
		files := decl.pkg.FSet
		start := files.PositionFor(fn.Pos(), false).Line
		end := files.PositionFor(fn.End()-1, false).Line
		group.functions++
		group.lines += end - start + 1
	}
}

func (group *deadCodeGroup) issue() Finding {
	decl := group.root
	message := fmt.Sprintf(
		`private %s %q is never used by production code`,
		decl.kind,
		decl.name,
	)

	if decl.exported {
		message = fmt.Sprintf(
			`exported %s %q is unreachable from repo entrypoints`,
			decl.kind,
			decl.name,
		)
	}

	return Finding{
		Pos:     decl.pos,
		Kind:    "dead_code",
		Message: message + group.details(),
		FSet:    decl.pkg.FSet,
	}
}

func (group *deadCodeGroup) details() string {
	var message string

	if group.functions > 1 {
		message += fmt.Sprintf(
			". This group contains %d functions or methods spanning %d lines",
			group.functions,
			group.lines,
		)
	}

	if group.test != "" {
		message += ". Test code references " + group.test
	}

	return message
}

func compareDeadCodeDecl(left, right deadCodeDecl) int {
	a := left.pkg.FSet.Position(left.pos)
	b := right.pkg.FSet.Position(right.pos)

	return cmp.Or(cmp.Compare(a.Filename, b.Filename), cmp.Compare(a.Line, b.Line),
		cmp.Compare(a.Column, b.Column), cmp.Compare(left.name, right.name))
}

// fieldFindings reports live fields that no code sets, that production code
// never reads, or that production code uses in one function only. Outside
// closed-world mode, other packages can read the types the exported API
// reaches as a whole.
func (graph *deadCodeGraph) fieldFindings(
	scan *usageScan,
	live map[string]struct{},
	mode deadCodeMode,
) []Finding {
	var references map[string]int

	findings := make([]Finding, 0)

	for key, decl := range graph.candidates {
		if _, ok := live[key]; !ok || decl.kind != "field" {
			continue
		}

		sites := scan.sites[key]

		finding, ok := scan.fieldFinding(decl, sites, mode)
		if !ok {
			continue
		}

		if finding.Kind == testInputKind || finding.Kind == "unassigned_input" {
			if references == nil {
				references = graph.liveReferences(live)
			}

			finding.Message += zeroImpact(sites) + graph.inputImpact(sites, references, scan)
		}

		findings = append(findings, finding)
	}

	return findings
}

func (scan *usageScan) fieldFinding(
	decl deadCodeDecl,
	sites []fieldSite,
	mode deadCodeMode,
) (Finding, bool) {
	use, tests := fieldUses(sites)
	_, readAll := scan.readAll[decl.owner]
	_, writeAll := scan.writeAll[decl.owner]
	_, overwritten := scan.overwritten[decl.owner]

	switch {
	case use&(fieldRead|fieldSet) == fieldRead:
		return scan.inputFinding(decl, mode, tests)
	case use&fieldRead == 0 && use&fieldAssign != 0 && !readAll:
		return decl.fieldIssue("dead_code", "is set but never read by production code"), true
	case readAll || writeAll || overwritten:
		return Finding{}, false
	}

	fn := localFieldFunc(sites)
	if fn == nil {
		return Finding{}, false
	}

	return decl.fieldIssue(
		"local_field",
		fmt.Sprintf("is used only in %s, which sets it before reading it", fn.Name.Name),
	), true
}

const testInputKind = "test_only_input"

func (scan *usageScan) recordField(key string, site fieldSite) {
	scan.sites[key] = append(scan.sites[key], site)
	if site.test {
		// A field needs its owner as well as the identifier.
		scan.recordTestUse(key, site)
	}
}

// A test reference is useful evidence when reviewing a deletion. It
// does not make the declaration reachable from production.
func (scan *usageScan) recordTestUse(key string, site fieldSite) {
	if key != "" && scan.testRefs[key] == "" {
		scan.testRefs[key] = testSource(site.pkg, site.fn)
	}
}

func testSource(pkg *Package, fn *ast.FuncDecl) string {
	if fn != nil {
		return fn.Name.Name
	}

	return "a package-level test fixture in " + pkg.ImportPath
}

func (scan *usageScan) recordConstruction(key string, site fieldSite) {
	if scan.constructed[key] != "" {
		return
	}

	scan.constructed[key] = site.callerName()
}

// A direct test assignment is evidence to review, never a deletion proof.
// When whole-value writes are possible, compare against explicit production
// literals only. Skip tagged fields and types built solely by decoders.
func (scan *usageScan) inputFinding(
	decl deadCodeDecl,
	mode deadCodeMode,
	tests fieldUse,
) (Finding, bool) {
	// A test can require the default, with or without indirect writes.
	if tests != 0 && tests&fieldSet == 0 {
		return Finding{}, false
	}

	_, indirect := scan.writeAll[decl.owner]
	if tests == 0 && !indirect {
		return decl.fieldIssue("dead_code", "is never set, so it is always the zero value"), true
	}

	if mode != deadCodeRepo {
		return Finding{}, false
	}

	message := "has no apparent nonzero production assignment"

	if indirect {
		field, _ := decl.node.(*ast.Field)

		constructor := scan.constructed[decl.owner]
		if constructor == "" || field == nil || field.Tag != nil {
			return Finding{}, false
		}

		if tests == 0 {
			return decl.fieldIssue("unassigned_input", fmt.Sprintf(
				"has no direct nonzero production assignment or direct test use. Production constructs the type in %s. Indirect writes are possible",
				constructor,
			)), true
		}

		message = "has no direct nonzero production assignment. Indirect writes are possible"
	}

	if tests&fieldInput == 0 {
		return Finding{}, false
	}

	return decl.fieldIssue(testInputKind, message), true
}

func testWriters(sites []fieldSite) string {
	const examples = 3

	var names []string

	for _, site := range sites {
		if site.test && site.use&fieldInput != 0 {
			names = append(names, testSource(site.pkg, site.fn))
		}
	}

	slices.Sort(names)

	names = slices.Compact(names)
	if len(names) <= examples {
		return strings.Join(names, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(names[:examples], ", "), len(names)-examples)
}

func (graph *deadCodeGraph) inputImpact(
	sites []fieldSite,
	refs map[string]int,
	scan *usageScan,
) string {
	largest, guard := graph.guardedGroup(sites, refs, scan.testRefs)
	message := ""

	if writers := testWriters(sites); writers != "" {
		if evidence := graph.inputEvidence(
			largest.root,
			guard,
			sites,
			scan.signatures,
		); evidence != "" {
			return evidence
		}

		message = ". Test assignments in " + writers
	}

	if largest.functions <= 1 {
		return message
	}

	return message + fmt.Sprintf(
		". If %s always takes its first return, review it and the helpers only it reaches",
		largest.root.name,
	) + largest.details()
}

func (graph *deadCodeGraph) sourceBody(obj *types.Func) observe.Body {
	key := deadCodeObjectKey(obj)
	decl := graph.candidates[key]

	fn, ok := decl.obj.(*types.Func)
	if !ok {
		return observe.Body{}
	}

	return observe.Body{
		Function:        graph.calls.program.FuncValue(fn),
		Info:            decl.pkg.TypesInfo,
		TargetDependent: graph.usesBuildTarget(key),
	}
}

// SSA folds runtime target constants into ordinary literals. Keep those
// values out of proofs even when reached through a named constant.
func (graph *deadCodeGraph) usesBuildTarget(key string) bool {
	if strings.Contains(key, "|const|") && graph.candidates[key].obj == nil {
		return true
	}

	if dependent, seen := graph.targetDependent[key]; seen {
		return dependent
	}

	graph.targetDependent[key] = false
	for ref := range graph.edges[key] {
		if strings.HasPrefix(ref, "unsafe|") ||
			(strings.Contains(ref, "|const|") && graph.usesBuildTarget(ref)) {
			graph.targetDependent[key] = true
			return true
		}
	}

	return false
}

func (graph *deadCodeGraph) inputEvidence(
	root deadCodeDecl,
	guard fieldSite,
	sites []fieldSite,
	signatures *signatureScan,
) string {
	obj, ok := root.obj.(*types.Func)
	if !ok {
		return ""
	}

	// A changed recursive result can affect a later score via an opaque
	// helper, even if the outer calls appear identical.
	key := deadCodeObjectKey(obj)

	sig := signatures.functions[key]
	if sig == nil || sig.fixed {
		return ""
	}

	if _, recursive := graph.edges.reachable(graph.edges[key])[key]; recursive {
		return ""
	}

	lookup := observe.Lookup(graph.sourceBody)
	probe := observe.Probe{
		Target:  lookup.Stable(obj),
		Resolve: lookup.Stable,
		Limit:   root.pkg.MaxStates,
	}

	// Keep the original field scenarios first under the shared limit.
	var tests []fieldSite

	for _, site := range sites {
		if site.test && site.use&fieldInput != 0 {
			tests = append(tests, site)
		}
	}

	graph.checkInputTests(&probe, append(tests, sig.tests...))

	return probe.Evidence(
		selectorBase(guard),
		guard.pkg.TypesInfo.Selections[guard.sel],
		root.pkg.FSet,
	)
}

func (graph *deadCodeGraph) checkInputTests(probe *observe.Probe, tests []fieldSite) {
	seen := make(map[*ast.FuncDecl]bool)
	for _, site := range tests {
		if site.fn == nil || seen[site.fn] {
			continue
		}

		seen[site.fn] = true
		if len(seen) > probe.Limit {
			break
		}

		test, ok := site.pkg.TypesInfo.Defs[site.fn.Name].(*types.Func)
		if !ok {
			continue
		}

		probe.CheckTest(graph.calls.program.FuncValue(test), site.pkg.FSet)
	}
}

func (site fieldSite) returnsForZero() bool {
	if site.fn.Body == nil || len(site.fn.Body.List) <= 1 {
		return false
	}

	guard, ok := site.fn.Body.List[0].(*ast.IfStmt)
	if !ok || guard.Init != nil || guard.Else != nil || len(guard.Body.List) != 1 {
		return false
	}

	ret, ok := guard.Body.List[0].(*ast.ReturnStmt)
	if !ok {
		return false
	}

	for _, result := range ret.Results {
		v := site.pkg.TypesInfo.Types[result]
		if v.Value == nil && !v.IsNil() {
			return false
		}
	}

	return site.zeroTest(ast.Unparen(guard.Cond))
}

func (site fieldSite) zeroTest(expr ast.Expr) bool {
	// In len(load().items) == 0, load still runs on the early return.
	if _, direct := ast.Unparen(site.sel.X).(*ast.Ident); !direct {
		return false
	}

	if negation, ok := expr.(*ast.UnaryExpr); ok {
		return negation.Op == token.NOT && ast.Unparen(negation.X) == site.sel
	}

	test, ok := expr.(*ast.BinaryExpr)

	return ok && test.Op == token.EQL &&
		zeroReads{site.sel: site.pkg.TypesInfo}.comparesZero(test.X, test.Y)
}

// Evaluate each production body once with just the reads of the named
// field set to zero. This assumption is conditional even for a field with
// no direct writes. A decoder or an alias may supply a different value.
type zeroReads map[*ast.SelectorExpr]*types.Info

func zeroImpact(sites []fieldSite) string {
	reads := make(zeroReads)

	for _, site := range sites {
		if !site.test && site.sel != nil && site.use&fieldRead != 0 {
			reads[site.sel] = site.pkg.TypesInfo
		}
	}

	var largest observe.Exclusion

	seen := make(map[*ast.FuncDecl]bool)
	for _, site := range sites {
		if site.fn == nil || seen[site.fn] || reads[site.sel] == nil {
			continue
		}

		seen[site.fn] = true

		skipped := observe.ExcludedBy(site.fn, site.pkg.FSet, reads.predicate)
		if skipped.Lines > largest.Lines {
			largest = skipped
		}
	}

	return largest.Message(" if the field is always zero in production")
}

func (reads zeroReads) predicate(expr ast.Expr) (bool, bool) {
	if field, ok := expr.(*ast.SelectorExpr); ok {
		return false, reads[field] != nil
	}

	test, ok := expr.(*ast.BinaryExpr)
	if !ok {
		return false, false
	}
	// After splitting && and || the only binary predicates are
	// comparisons. Both operands must be zero in either order.
	known := reads.comparesZero(test.X, test.Y) || reads.comparesZero(test.Y, test.X)

	return test.Op == token.EQL || test.Op == token.GEQ || test.Op == token.LEQ, known
}

func (reads zeroReads) comparesZero(value, other ast.Expr) bool {
	expr := ast.Unparen(value)

	field, _ := expr.(*ast.SelectorExpr)
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
		field, _ = ast.Unparen(call.Args[0]).(*ast.SelectorExpr)
		if info := reads[field]; info == nil || !zeroLength(info, call, field) {
			return false
		}
	}

	info := reads[field]

	return info != nil && zeroValue(info, other, info.TypeOf(value))
}

func zeroLength(info *types.Info, call *ast.CallExpr, field *ast.SelectorExpr) bool {
	if astutil.BuiltinName(info, call) != "len" {
		return false
	}

	switch info.TypeOf(field).Underlying().(type) {
	case *types.Map, *types.Slice, *types.Chan, *types.Basic:
		return true
	default:
		return false
	}
}

func (decl deadCodeDecl) fieldIssue(kind string, message string) Finding {
	return Finding{
		Pos:     decl.pos,
		Kind:    kind,
		Message: fmt.Sprintf("field %q %s", decl.name, message),
		FSet:    decl.pkg.FSet,
	}
}

// Keep test use separate from production. A read that only builds the
// field's next value, as in x.f = append(x.f, v), observes no result.
func fieldUses(sites []fieldSite) (production, tests fieldUse) {
	for _, site := range sites {
		if site.self {
			continue
		}

		if site.test {
			tests |= site.use
		} else {
			production |= site.use
		}
	}

	return production, tests
}

// localFieldFunc returns the function that holds every site when its first
// site sets the field from a value that does not read it, and the later sites
// follow in the same block on the same variable, outside closures. The value
// then never outlives one call, so a local variable can hold it. A recursive
// call could see another call's value, so none may follow.
func localFieldFunc(sites []fieldSite) *ast.FuncDecl {
	// A test can observe the field after the production function returns.
	if len(sites) == 0 ||
		slices.ContainsFunc(sites, func(site fieldSite) bool { return site.test }) {
		return nil
	}

	slices.SortFunc(sites, func(left, right fieldSite) int {
		return int(left.pos() - right.pos())
	})

	first := sites[0]
	if first.fn == nil || first.stmt == nil || first.scope == nil {
		return nil
	}

	base := selectorBase(first)
	if base == nil || laterChangesBase(first, base) {
		return nil
	}

	for _, site := range sites[1:] {
		if !first.leadsTo(site, base) {
			return nil
		}
	}

	return first.fn
}

// leadsTo reports whether site reads or writes the field of base later in
// the block of first, the statement that sets it.
func (first fieldSite) leadsTo(site fieldSite, base *types.Var) bool {
	return site.fn == first.fn && site.sel != nil && selectorBase(site) == base &&
		site.pos() > first.stmt.End() && site.pos() < first.scope.End() && !site.inClosure
}

func (site fieldSite) pos() token.Pos {
	if site.sel == nil {
		return token.NoPos
	}

	return site.sel.Pos()
}

func selectorBase(site fieldSite) *types.Var {
	ident, ok := ast.Unparen(site.sel.X).(*ast.Ident)
	if !ok {
		return nil
	}

	base, _ := site.pkg.TypesInfo.Uses[ident].(*types.Var)

	return base
}

// laterChangesBase reports whether, after the first site's statement, its
// block assigns or takes the address of base or calls the function itself.
func laterChangesBase(first fieldSite, base *types.Var) bool {
	info := first.pkg.TypesInfo
	self := info.Defs[first.fn.Name]
	changed := false

	ast.Inspect(first.scope, func(n ast.Node) bool {
		if changed || n == nil || n.End() <= first.stmt.End() {
			return false
		}

		switch n := n.(type) {
		case *ast.Ident:
			changed = self != nil && info.Uses[n] == self
		case *ast.AssignStmt:
			changed = slices.ContainsFunc(n.Lhs, func(lhs ast.Expr) bool {
				return identUses(info, lhs, base)
			})
		case *ast.UnaryExpr:
			changed = n.Op == token.AND && identUses(info, n.X, base)
		}

		return !changed
	})

	return changed
}

func identUses(info *types.Info, expr ast.Expr, obj types.Object) bool {
	ident, ok := ast.Unparen(expr).(*ast.Ident)

	return ok && info.Uses[ident] == obj
}

func (graph *deadCodeGraph) signatureFindings(scan *signatureScan) []Finding {
	var findings []Finding

	constants := observe.NewConstants(graph.sourceBody, scan.inputs)

	for key, sig := range scan.functions {
		if sig.fixed || sig.helper != nil {
			continue
		}

		decl := graph.candidates[key]

		var body observe.Body

		if scan.calls.program != nil {
			fn := decl.obj.(*types.Func)

			body = graph.sourceBody(fn)
			if !body.TargetDependent && sig.caller != "" {
				decl.pkg.Callers.Add(fn, sig.clients, scan.inputs)
			}
		}

		findings = append(findings, scan.inputFindings(decl, sig, constants, body)...)

		for index, use := range sig.slots {
			kind, detail := use.diagnostic()
			if use.observed && sig.caller != "" {
				if value := constants.Fixed(body, index); value != "" {
					sig.reported = append(sig.reported, index)
					kind = "constant_result"
					detail = fmt.Sprintf(
						" is always %s on normal return. Preserve the work and simplify callers including %s",
						value,
						sig.caller,
					) + constants.ResultConsequence(body.Function, index, sig.calls)
				}
			}

			if kind == "" {
				continue
			}

			message := fmt.Sprintf("result %d of %q", index+1, decl.name) + detail
			findings = append(
				findings,
				Finding{Kind: kind, Pos: decl.pos, FSet: decl.pkg.FSet, Message: message},
			)
		}
	}

	return findings
}

func (scan *signatureScan) inputFindings(
	decl deadCodeDecl,
	sig *signatureUse,
	constants *observe.Constants,
	body observe.Body,
) []Finding {
	var findings []Finding

	for param := range sig.params.Variables() {
		value, known := scan.inputs.Fixed(param)
		mode := scan.booleanMode(param)

		finding := Finding{Kind: "api_overkill", Pos: param.Pos(), FSet: decl.pkg.FSet}
		switch {
		case known && scan.calls.program != nil:
			finding.Message = fmt.Sprintf(
				`parameter %q of %q always receives %s across production and test calls. Simplify the signature and its callers including %s`,
				param.Name(),
				decl.name,
				value.Text(),
				sig.caller,
			) + constants.InputConsequence(body, param, decl.pkg.FSet)
		case known && value.ZeroOption() && decl.owner == "" && decl.node.(*ast.FuncDecl).Doc == nil:
			finding.Message = fmt.Sprintf(
				`private function %q parameter %q is always called with zero value %q`,
				decl.name, param.Name(), value.Text(),
			)
		case !decl.exported && mode != "":
			finding.Kind = "bool_mode_param"
			finding.Message = fmt.Sprintf(
				`private function %q has bool mode parameter %q called with boolean literals`,
				decl.name,
				mode,
			)
		default:
			continue
		}

		findings = append(findings, finding)
	}

	return findings
}

func (scan *signatureScan) booleanMode(param *types.Var) string {
	if scan.modes[param] == 0 {
		return ""
	}

	name := param.Name()
	if name == "" {
		return fmt.Sprintf("#%d", scan.modes[param])
	}

	words := outline.Words(name)
	if len(words) == 0 {
		return name
	}

	switch words[0] {
	case "always", "include", "want":
		return ""
	}

	if words[len(words)-1] == "only" {
		return ""
	}

	return name
}

func (use resultUse) diagnostic() (string, string) {
	if use.observed || use.discard == "" {
		return "", ""
	}

	kind := "unused_result"
	message := " is never read by production or test callers"

	switch {
	case use.test.name != "" && !use.test.unknown && use.test.check == "":
		kind = "unasserted_result"
		message = " is discarded in production. Test uses, including " + use.test.name + ", end in discarded values or diagnostic arguments"
	case use.test.name != "":
		kind = "test_only_result"

		message = " is used by " + use.test.name + " but no production caller reads it"
		if use.test.check != "" {
			message += ". " + use.test.check
		}
	}

	return kind, message + ". Discarded in " + use.discard
}
