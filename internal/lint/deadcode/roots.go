package deadcode

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/doc"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// addConstraintMethodRoots keeps the methods that let a package type satisfy
// the constraint of a kept generic function. One package alone does not show
// the callers in other packages that instantiate the function with that type.
// Only constraints with unexported methods matter: exported methods are kept
// anyway when the package is checked alone.
func (graph *deadCodeGraph) addConstraintMethodRoots(
	pkg *types.Package,
	params *types.TypeParamList,
) {
	for param := range params.TypeParams() {
		iface, ok := param.Constraint().Underlying().(*types.Interface)
		if !ok {
			continue
		}

		var names []string

		for method := range iface.Methods() {
			if !method.Exported() {
				names = append(names, method.Name())
			}
		}

		if len(names) > 0 {
			graph.addSatisfyingMethodRoots(pkg, names)
		}
	}
}

func (graph *deadCodeGraph) addSatisfyingMethodRoots(pkg *types.Package, names []string) {
	scope := pkg.Scope()

	for _, typeName := range scope.Names() {
		obj, ok := scope.Lookup(typeName).(*types.TypeName)
		if !ok || obj.IsAlias() {
			continue
		}

		methods := types.NewMethodSet(types.NewPointer(obj.Type()))

		var keys []string

		for _, name := range names {
			selection := methods.Lookup(pkg, name)
			if selection == nil {
				keys = nil

				break
			}

			keys = append(keys, deadCodeObjectKey(selection.Obj()))
		}

		for _, key := range keys {
			graph.rootKeys[key] = struct{}{}
		}
	}
}

// The production and test graphs share declarations and their edges.
// Tests can also enter the command explicitly and reach helpers defined
// in test files. Keep those edges separate from production liveness.
type testGraph struct {
	references map[string]string
	roots      map[string]struct{}
	edges      deadCodeEdges
	uses       *useCollector
	methods    map[string]*types.Func
	inactive   map[ast.Node]bool
}

func (graph *deadCodeGraph) collectRoots(uses *useCollector) {
	if graph.calls.program != nil {
		graph.rootOwner = make(map[string]ast.Node)
		graph.tests = &testGraph{
			roots:   maps.Clone(graph.rootKeys),
			edges:   make(deadCodeEdges),
			uses:    uses,
			methods: make(map[string]*types.Func),
		}
	}

	for _, root := range graph.rootUses {
		targets := uses.staticUses(newPackageLinter(root.pkg), root.node)
		maps.Copy(graph.rootKeys, targets)

		if graph.tests != nil {
			graph.recordRoot(root, targets)
		}
	}
}

func (graph *deadCodeGraph) recordRoot(root deadCodeRootUse, targets map[string]struct{}) {
	// Remember a unique owner only. Removing a reference in main
	// must never hide an initializer's independent use.
	for key := range targets {
		if old, ok := graph.rootOwner[key]; ok && old != root.node {
			graph.rootOwner[key] = nil
		} else {
			graph.rootOwner[key] = root.node
		}
	}

	tests := graph.tests

	fn, ok := root.node.(*ast.FuncDecl)
	if ok && root.pkg.Name == mainPkgName && fn.Recv == nil && fn.Name.Name == mainPkgName &&
		!exportedToHost(fn) {
		key := deadCodeObjectKey(root.pkg.TypesInfo.Defs[fn.Name])
		if key != "" {
			if tests.edges[key] == nil {
				tests.edges[key] = make(map[string]struct{})
			}

			maps.Copy(tests.edges[key], targets)

			return
		}
	}

	// Include package initialization, generated code and external hooks.
	maps.Copy(tests.roots, targets)
}

// Keep references in helpers, even in separate support packages, attached
// to their declaration. An unused helper is not a test of its callees.
func (tests *testGraph) declaration(site fieldSite, refs map[string]struct{}) {
	fn := site.fn
	if fn == nil || fn.Name.Name == initFuncName {
		maps.Copy(tests.roots, refs)
		return
	}

	key := deadCodeObjectKey(site.pkg.TypesInfo.Defs[fn.Name])
	if key == "" {
		maps.Copy(tests.roots, refs)
		return
	}

	if fn.Recv != nil {
		tests.methods[key], _ = site.pkg.TypesInfo.Defs[fn.Name].(*types.Func)
	} else if site.testEntry() {
		tests.roots[key] = struct{}{}
	}

	tests.edges[key] = refs
}

func (site fieldSite) testEntry() bool {
	name := site.fn.Name.Name
	file := site.pkg.FSet.PositionFor(site.fn.Pos(), false).Filename

	return strings.HasSuffix(file, "_test.go") && (astutil.TestName(name, "Test") ||
		astutil.TestName(name, "Fuzz"))
}

// Index test bodies as well as helpers. A test can itself register
// callbacks. Entry points are still open callers, regardless of who
// references them in the source.
func (tests *testGraph) index(pkg *Package, scan *signatureScan) {
	if tests == nil || len(pkg.TestDecls) == 0 {
		return
	}

	for _, decl := range pkg.TestDecls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name == initFuncName || fn.Recv != nil {
			continue
		}

		site := fieldSite{pkg: pkg, fn: fn, test: true}

		if obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok {
			key := deadCodeObjectKey(obj)
			scan.functions[key] = &signatureUse{helper: &site, params: obj.Signature().Params()}
		}
	}

	tests.addExamples(pkg)
}

// go test builds all examples, but runs only those with an output comment.
func (tests *testGraph) addExamples(pkg *Package) {
	for _, file := range pkg.Files {
		if !strings.HasSuffix(pkg.FSet.PositionFor(file.Pos(), false).Filename, "_test.go") {
			continue
		}

		for _, ex := range doc.Examples(file) {
			if ex.Output != "" || ex.EmptyOutput {
				obj := pkg.TypesPkg.Scope().Lookup("Example" + ex.Name)
				tests.roots[deadCodeObjectKey(obj)] = struct{}{}
			}
		}
	}
}

func (scan *signatureScan) dynamicMethod(fn *types.Func) bool {
	return fn.Signature().Recv() != nil &&
		(scan.methods[fn.Id()] || scan.reflected && fn.Exported())
}

// A test can dispatch through an interface or reflection without
// directly naming the method. Keep potential targets when their receiver
// is reachable, including through another method or an embedded field.
func (graph *deadCodeGraph) testEdges(scan *usageScan) deadCodeEdges {
	tests := graph.tests
	edges := maps.Clone(graph.edges)
	maps.Copy(edges, tests.edges)

	// External packages can discover optional methods on test doubles
	// even when neither the caller nor its declared interface names them.
	for key, fn := range tests.methods {
		if fn != nil && (fn.Exported() || scan.signatures.dynamicMethod(fn)) {
			tests.roots[key] = struct{}{}
		}
	}

	dynamic := make(deadCodeEdges)

	for key, decl := range graph.candidates {
		fn, ok := decl.obj.(*types.Func)
		if !ok || !scan.signatures.dynamicMethod(fn) {
			continue
		}

		if _, found := edges[decl.owner]; !found {
			tests.roots[key] = struct{}{}
		} else {
			dynamic.add(decl.owner, key)
		}
	}

	edges.includeMembers(dynamic)

	return edges
}

// Build new member sets without changing the original graph.
func (edges deadCodeEdges) includeMembers(members deadCodeEdges) {
	for owner, targets := range members {
		maps.Copy(targets, edges[owner])
		edges[owner] = targets
	}
}

// Only group references that belong to one SSA body. Go also gives
// iterator loop bodies their own function, just like explicit closures.
func (scan *signatureScan) noteCallback(
	site fieldSite,
	fn *types.Func,
	id *ast.Ident,
	stack []ast.Node,
) {
	if scan.calls.program == nil || site.fn == nil || site.unevaluated ||
		fn.Signature().Recv() != nil || fn.Signature().TypeParams().Len() != 0 {
		return
	}

	scan.calls.index(site)

	for _, n := range stack {
		if scan.calls.nested[n] {
			return
		}
	}

	scan.callbacks[site.fn] = append(scan.callbacks[site.fn], id)
}

// Remove only the excluded function literals and references. Preserve other
// uses in the same declaration and leave the production graph unchanged.
func (graph *deadCodeGraph) restrictCallbacks(
	scan *signatureScan,
	excluded map[*ssa.Function][]ast.Node,
	edges deadCodeEdges,
) {
	for owner, refs := range excluded {
		for _, ref := range refs {
			graph.tests.inactive[ref] = true
		}

		key, node := deadCodeObjectKey(owner.Object()), owner.Syntax()

		site := fieldSite{pkg: graph.candidates[key].pkg}
		if sig := scan.functions[key]; sig != nil && sig.helper != nil {
			site = *sig.helper
		}

		uses := graph.tests.uses
		l := newPackageLinter(site.pkg)
		out := make(map[string]struct{})

		ast.PreorderStack(node, nil, func(n ast.Node, stack []ast.Node) bool {
			if graph.tests.inactive[n] || site.test && l.constantCall(n) {
				return false
			}

			uses.addUse(l, out, n, stack)

			return true
		})
		maps.Copy(out, uses.fmt.fmtStringerFlowUses(l, node))
		edges[key] = out
	}
}

func (graph *deadCodeGraph) testFindings(
	live map[string]struct{},
	scan *usageScan,
	report *observe.Report,
) []Finding {
	reached, cases := graph.testPaths(live, scan, report)

	missing := make(map[string]deadCodeDecl)

	for key := range live {
		if _, found := reached[key]; found {
			continue
		}

		decl := graph.candidates[key]
		if _, fn := decl.node.(*ast.FuncDecl); fn {
			missing[key] = decl
		}
	}

	var out []Finding

	for _, group := range graph.groups(missing, nil) {
		decl := group.root
		out = append(out, Finding{
			Pos:  decl.pos,
			FSet: decl.pkg.FSet,
			Kind: "untested_path",
			Message: fmt.Sprintf(
				"production %s %q has no in-process path from the analyzed Go tests",
				decl.kind,
				decl.name,
			) + group.details() + ". Add a test that requires the behavior or remove the unsupported path",
		})
	}

	for _, gap := range cases.Branches(scan.signatures.inputs, graph.tests.inactive, scan.signatures.target) {
		out = append(
			out,
			Finding{Kind: gap.Kind, Pos: gap.Pos, FSet: gap.Files, Message: gap.Message},
		)
	}

	return out
}

// The same call records support result analysis and test paths. An
// unmatched call (including go, defer and synthetic wrappers) keeps a
// signature usable but rules out treating its input list as exhaustive.
func (call resultCall) recordSite(sig *signatureUse, invocation observe.Invocation) {
	site := call.site

	value, _ := call.scan.calls.lookup(site, call.value)
	if value == nil || value.Call.StaticCallee() == nil {
		sig.incomplete = true
		return
	}

	sig.calls = append(sig.calls, observe.CallSite{
		Call: value, Files: site.pkg.FSet, Info: site.pkg.TypesInfo,
		Test: site.test, Rows: invocation.Rows, Direct: invocation.Args,
	})
}

// A test can select a callback that calls another dispatcher. Start with
// every callback possible. Each pass removes only newly proved exclusions.
// At the state limit all unresolved paths stay open.
func (graph *deadCodeGraph) testPaths(
	live map[string]struct{},
	scan *usageScan,
	report *observe.Report,
) (map[string]struct{}, observe.Scenarios) {
	edges := graph.testEdges(scan)
	routines := graph.routines(scan.signatures, live, report)

	graph.tests.inactive = make(map[ast.Node]bool)
	for pass := 0; ; pass++ {
		reached := edges.reachable(graph.tests.roots)

		for _, r := range routines {
			for i := range r.Calls {
				graph.classifyCaller(&r.Calls[i], live, reached)
			}
		}

		cases := observe.TraceCalls(routines, scan.signatures.lookup, report)
		if len(routines) == 0 || pass >= routines[0].Limit {
			return reached, cases
		}

		excluded := cases.InactiveCallbacks(graph.tests.inactive)
		if len(excluded) == 0 {
			return reached, cases
		}

		graph.restrictCallbacks(scan.signatures, excluded, edges)
	}
}

func (graph *deadCodeGraph) routines(
	scan *signatureScan,
	live map[string]struct{},
	report *observe.Report,
) []observe.Routine {
	var routines []observe.Routine

	// A local equivalence needs no caller assumptions. Include methods
	// reached through interfaces and bodies whose callers cannot be enumerated.
	keys := slices.Collect(maps.Keys(scan.functions))
	for key := range live {
		if _, ok := graph.candidates[key].obj.(*types.Func); ok && scan.functions[key] == nil {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	for _, key := range keys {
		r := graph.routine(key, scan.functions[key])
		// Count loaded tests even when platform-specific code prevents
		// a portable comparison. Do this once, before callback refinement.
		if report != nil && r.NamedTest() {
			report.Tests++
		}

		if r.Function == nil || r.TargetDependent {
			continue
		}

		decl, _ := r.Function.Syntax().(*ast.FuncDecl)
		r.IndexCallbacks(scan.callbacks[decl])

		routines = append(routines, r)
	}

	return routines
}

func (graph *deadCodeGraph) routine(key string, sig *signatureUse) observe.Routine {
	var r observe.Routine
	if sig != nil {
		r.Reported = sig.reported
		if _, root := graph.tests.roots[key]; !root && !sig.fixed && !sig.incomplete {
			r.Calls = sig.calls
		}
	}

	if sig != nil && sig.helper != nil {
		site := sig.helper
		fn, _ := site.pkg.TypesInfo.Defs[site.fn.Name].(*types.Func)
		r.Body = observe.Body{Function: graph.calls.program.FuncValue(fn), Info: site.pkg.TypesInfo}
		r.TargetDependent = graph.usesBuildTarget(key)
		r.TestOnly = true
		r.TestEntry = site.testEntry()
		r.Files, r.Limit = site.pkg.FSet, site.pkg.MaxStates
	} else {
		decl := graph.candidates[key]
		r.Callers = decl.pkg.Callers
		r.Arms = decl.pkg.Arms
		r.Body = graph.sourceBody(decl.obj.(*types.Func))
		r.Files, r.Limit = decl.pkg.FSet, decl.pkg.MaxStates
	}

	return r
}

// A test can reach even a production-dead caller. Conversely, an
// untested production wrapper still constrains all of its callees.
func (graph *deadCodeGraph) classifyCaller(
	site *observe.CallSite,
	live, reached map[string]struct{},
) {
	fn := site.Call.Parent()

	inactive := false
	for fn.Parent() != nil {
		inactive = inactive || graph.tests.inactive[fn.Syntax()]
		fn = fn.Parent()
	}

	key := deadCodeObjectKey(fn.Object())
	site.TargetDependent = key == "" || graph.usesBuildTarget(key)
	_, tested := reached[key]
	_, candidate := graph.edges[key]
	_, helper := graph.tests.edges[key]
	_, active := live[key]
	site.TestPath = !inactive && (tested || !candidate && !helper)
	site.Production = !site.Test && (active || !candidate)
}

// Only fmt's package variable summaries depend on the previously live
// functions. Keep the other uses fixed across reachability passes.
func (graph *deadCodeGraph) liveObjects(uses *useCollector) map[string]struct{} {
	graph.collectRoots(uses)

	fixed := make(deadCodeEdges, len(graph.candidates))
	for key, decl := range graph.candidates {
		fixed[key] = uses.staticUses(newPackageLinter(decl.pkg), decl.node)
	}

	var live map[string]struct{}

	for {
		graph.roots = maps.Clone(graph.rootKeys)
		for _, root := range graph.rootUses {
			extra := uses.fmt.fmtStringerFlowUses(newPackageLinter(root.pkg), root.node)
			maps.Copy(graph.roots, extra)

			if graph.tests != nil {
				graph.recordRoot(root, extra)
			}
		}

		for key, decl := range graph.candidates {
			graph.edges[key] = fixed[key]

			extra := uses.fmt.fmtStringerFlowUses(newPackageLinter(decl.pkg), decl.node)
			if len(extra) > 0 {
				maps.Copy(extra, fixed[key])
				graph.edges[key] = extra
			}
		}

		next := graph.edges.reachable(graph.roots)
		if maps.Equal(live, next) {
			return next
		}

		live = next
		uses.fmt.resetFmtStringerVarSummaries(live)
	}
}

func (edges deadCodeEdges) reachable(roots map[string]struct{}) map[string]struct{} {
	live := make(map[string]struct{})
	work := make([]string, 0, len(roots))

	for obj := range roots {
		if _, ok := edges[obj]; !ok {
			continue
		}

		live[obj] = struct{}{}
		work = append(work, obj)
	}

	for len(work) > 0 {
		current := work[len(work)-1]
		work = work[:len(work)-1]

		for next := range edges[current] {
			if _, ok := edges[next]; !ok {
				continue
			}

			if _, seen := live[next]; seen {
				continue
			}

			live[next] = struct{}{}
			work = append(work, next)
		}
	}

	return live
}

// Deletions recomputes reachability once guard analysis has finished.
// Each edit is evaluated in isolation without mutating the syntax tree.
type Deletions func() map[token.Position]observe.Removal

// The simulation attributes the newly unreachable declarations to each proof.
// Production-dead code, test exclusions and review estimates are not cuts.
func (graph *deadCodeGraph) simulateAll(
	pkgs []*Package,
	report *observe.Report,
) map[token.Position]observe.Removal {
	results := make(map[token.Position]observe.Removal)

	for _, pkg := range pkgs {
		if pkg == nil || len(pkg.Arms) == 0 {
			continue
		}

		for _, fn := range pkg.ProductionFuncs {
			if _, generated := pkg.GeneratedDecls[fn]; generated {
				continue
			}

			graph.simulate(fieldSite{pkg: pkg, fn: fn}, results)
		}
	}

	if report != nil {
		report.Removals = slices.Collect(maps.Values(results))
		slices.SortFunc(report.Removals, func(a, b observe.Removal) int {
			return cmp.Or(cmp.Compare(b.Lines, a.Lines), cmp.Compare(a.Position, b.Position))
		})
	}

	return results
}

func (graph *deadCodeGraph) simulate(site fieldSite, results map[token.Position]observe.Removal) {
	key := deadCodeObjectKey(site.pkg.TypesInfo.Defs[site.fn.Name])

	_, tracked := graph.edges[key]
	if _, live := graph.live[key]; key == "" || tracked && !live {
		return
	}

	var refs []referenceRange

	files := site.pkg.FSet
	site.pkg.Arms.Excluded(site.fn, files, func(arm observe.Arm, skip observe.Exclusion) {
		if refs == nil {
			refs = graph.referenceRanges(site, key)
		}

		pos := files.PositionFor(arm.Pos, false)
		lines := make(sourceLines)

		result := observe.Removal{
			Position: pos.String(), Kind: arm.Kind, Keep: arm.Keep,
			Statements: lines.add(files, "", skip.Start, skip.End),
		}
		if lost := droppedReferences(refs, skip); len(lost) > 0 {
			changed, tests := graph.newlyUnused(key, lost)
			includeDependents(&result, lines, changed, tests)
		}

		result.Lines = len(lines)
		results[pos] = result
	})
}

// One cut can only remove an edge if it contains every use, including
// uses in closures. Index the first and last token of each edge once per
// affected declaration, even when it contains many redundant guards.
type referenceRange struct {
	key         string
	first, last token.Pos
}

func (graph *deadCodeGraph) referenceRanges(site fieldSite, owner string) []referenceRange {
	byKey := make(map[string]referenceRange)
	l := newPackageLinter(site.pkg)
	uses := graph.tests.uses
	at := make(map[string]struct{})
	edges, ordinary := graph.edges[owner]

	ast.PreorderStack(site.fn, nil, func(n ast.Node, stack []ast.Node) bool {
		uses.addUse(l, at, n, stack)

		for key := range at {
			if _, original := edges[key]; !original &&
				(ordinary || graph.rootOwner[key] != site.fn) {
				continue
			}

			item := byKey[key]
			if item.first == token.NoPos {
				item = referenceRange{key: key, first: n.Pos()}
			}

			item.last = max(item.last, n.End())
			byKey[key] = item
		}

		clear(at)

		return true
	})
	// Formatting has dependencies on package-level flows that cannot be
	// attributed to one use in this declaration.
	delete(byKey, site.pkg.receiverName(site.fn))

	for key := range uses.fmt.fmtStringerFlowUses(l, site.fn) {
		delete(byKey, key)
	}

	refs := make([]referenceRange, 0, len(byKey))
	for _, item := range byKey {
		refs = append(refs, item)
	}

	slices.SortFunc(refs, func(a, b referenceRange) int { return cmp.Compare(a.first, b.first) })

	return refs
}

func droppedReferences(refs []referenceRange, skip observe.Exclusion) map[string]struct{} {
	from, _ := slices.BinarySearchFunc(refs, skip.Start, func(r referenceRange, pos token.Pos) int {
		return cmp.Compare(r.first, pos)
	})
	lost := make(map[string]struct{})

	for _, ref := range refs[from:] {
		if ref.first >= skip.End {
			break
		}

		if ref.last <= skip.End {
			lost[ref.key] = struct{}{}
		}
	}

	return lost
}

// Source references differ from runtime reachability. Fields belong
// to their type. Every surviving method needs its receiver, including
// an alias that the compiler resolves to a different named type.
func (graph *deadCodeGraph) indexDependencies() {
	graph.dependencies = maps.Clone(graph.edges)
	methods := make(deadCodeEdges)

	for key, decl := range graph.candidates {
		switch n := decl.node.(type) {
		case *ast.Field:
			// The enclosing TypeSpec already contains every field reference.
			delete(graph.dependencies, key)
		case *ast.FuncDecl:
			// A surviving type can still be passed through an interface or
			// inspected dynamically. Never infer that its method set can shrink.
			methods.add(decl.owner, key)

			if receiver := decl.pkg.receiverName(n); receiver != "" {
				graph.dependencies[key] = maps.Clone(graph.dependencies[key])
				graph.dependencies.add(key, receiver)
			}
		}
	}

	graph.dependencies.includeMembers(methods)

	graph.reverse = graph.dependencies.reversed()
	for _, root := range graph.rootUses {
		if fn, ok := root.node.(*ast.FuncDecl); ok && fn.Recv != nil {
			graph.reverse.add(
				root.pkg.receiverName(fn),
				deadCodeObjectKey(root.pkg.TypesInfo.Defs[fn.Name]),
			)
		}
	}
}

func (pkg *Package) receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return ""
	}

	for n := range ast.Preorder(fn.Recv) {
		if id, ok := n.(*ast.Ident); ok {
			if name, ok := pkg.TypesInfo.Uses[id].(*types.TypeName); ok {
				return deadCodeObjectKey(name)
			}
		}
	}

	return ""
}

// Start with the downstream region, then propagate surviving references
// back through it. An entire recursive component can disappear together.
// An independent caller of any member keeps its dependencies alive.
func (graph *deadCodeGraph) newlyUnused(
	owner string,
	lost map[string]struct{},
) ([]deadCodeDecl, map[string]struct{}) {
	if graph.reverse == nil {
		graph.indexDependencies()
	}

	region := graph.downstream(owner, lost)
	if len(region) == 0 {
		return nil, nil
	}

	production, tests := graph.survivors(region, lost, owner)

	var changed []deadCodeDecl

	for key := range region {
		if _, live := production[key]; !live {
			changed = append(changed, graph.candidates[key])
		}
	}

	slices.SortFunc(changed, compareDeadCodeDecl)

	return changed, tests
}

func includeDependents(
	out *observe.Removal,
	lines sourceLines,
	changed []deadCodeDecl,
	tests map[string]struct{},
) {
	for _, decl := range changed {
		key := deadCodeObjectKey(decl.obj)
		if _, test := tests[key]; test {
			out.TestOnly = append(
				out.TestOnly,
				sourceLines(nil).add(decl.pkg.FSet, decl.name, decl.node.Pos(), decl.node.End()),
			)
		} else {
			out.Unused = append(
				out.Unused,
				lines.add(decl.pkg.FSet, decl.name, decl.node.Pos(), decl.node.End()),
			)
		}
	}
}

func (graph *deadCodeGraph) survivors(
	region deadCodeEdges,
	lost map[string]struct{},
	owner string,
) (map[string]struct{}, map[string]struct{}) {
	kept := make(map[string]struct{})
	tested := make(map[string]struct{})

	for key := range region {
		if graph.tests.references[key] != "" {
			tested[key] = struct{}{}
		}

		for parent := range graph.reverse[key] {
			if _, cut := lost[key]; parent == owner && cut {
				continue
			}

			if _, inside := region[parent]; !inside {
				kept[key] = struct{}{}
				break
			}
		}
	}

	return region.reachable(kept), region.reachable(tested)
}

func (graph *deadCodeGraph) downstream(owner string, lost map[string]struct{}) deadCodeEdges {
	region := make(deadCodeEdges)
	_, ordinary := graph.edges[owner]

	pending := slices.Collect(maps.Keys(lost))
	for len(pending) > 0 {
		key := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		if _, ok := region[key]; ok || key == owner {
			continue
		}

		if _, live := graph.live[key]; !live {
			continue
		}

		_, cut := lost[key]
		if _, root := graph.roots[key]; root && (ordinary || !cut) {
			continue
		}
		// Keep package initialization, constant groups and individual fields.
		switch graph.candidates[key].node.(type) {
		case *ast.FuncDecl, *ast.TypeSpec:
		default:
			continue
		}

		region[key] = graph.dependencies[key]

		for child := range region[key] {
			pending = append(pending, child)
		}
	}

	return region
}

// A statement and two declarations can share a physical source line.
type sourceLines map[token.Position]struct{}

func (lines sourceLines) add(files *token.FileSet, name string, start, end token.Pos) observe.Span {
	first := files.PositionFor(start, false)

	last := files.PositionFor(end-1, false)
	if lines != nil {
		for line := first.Line; line <= last.Line; line++ {
			lines[token.Position{Filename: first.Filename, Line: line}] = struct{}{}
		}
	}

	return observe.Span{Name: name, Position: first.String(), Lines: last.Line - first.Line + 1}
}
