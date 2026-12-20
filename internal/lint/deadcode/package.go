package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

const (
	initFuncName = "init"
	mainPkgName  = "main"
)

// Finding is one dead-code diagnostic with its source file set.
type Finding struct {
	Pos     token.Pos
	Guard   token.Position
	Kind    string
	Message string
	FSet    *token.FileSet
}

// Package contains the package data needed by dead-code reachability.
type Package struct {
	Callers         observe.Callers
	Arms            observe.FixedArms
	MaxStates       int
	Files           []*ast.File
	ImportPath      string
	Name            string
	FSet            *token.FileSet
	TypesPkg        *types.Package
	TypesInfo       *types.Info
	ProductionDecls []ast.Decl
	ProductionFuncs []*ast.FuncDecl
	// GeneratedDecls includes tests. Generated callers can require a
	// signature even when no hand-written callers use it.
	GeneratedDecls map[ast.Decl]struct{}
	// TestDecls holds the decls of test files. A field they set is not
	// reported as never set.
	TestDecls []ast.Decl
	// TrimmedDirs maps -trimpath directories in export-data positions to
	// package directories on disk. Nil when positions are already absolute.
	TrimmedDirs map[string]SourceDir
}

// SourceDir identifies the dependency selected by go list, including
// whether its source belongs to the selected Go standard library.
type SourceDir struct {
	Dir      string
	Standard bool
}

// Merge redirects references to Drop to the equivalent declaration Keep.
// Impact stays nil if the edit cannot be modeled in the closed program.
type Merge struct {
	Keep, Drop *ast.FuncDecl
	Impact     *observe.Removal
	Calls      []Replacement
	MoveTo     *types.TypeName
	required   []*ast.FuncDecl
}

// Independent checks that another redirect cannot rewrite a path from
// a survivor. Two individually safe substitutions can cause recursion.
func Independent(merges []Merge) bool {
	drops := make(map[*ast.FuncDecl]bool, len(merges))
	for _, m := range merges {
		if m.Drop != nil {
			drops[m.Drop] = true
		}
	}

	for _, m := range merges {
		for _, dep := range m.required {
			if drops[dep] {
				return false
			}
		}
	}

	return true
}

// Replacement names the survivor at an existing direct call site.
type Replacement struct {
	Files  *token.FileSet
	Syntax *ast.CallExpr
	Callee string
}

// Deletions evaluates guard cuts and populates each merge's impact.
// Each edit is evaluated in isolation without mutating the syntax tree.
type Deletions func([]Merge) map[token.Position]observe.Removal

// Index prepares one source graph for a single analysis run.
func Index(pkgs []*Package) *Declarations {
	graph := &deadCodeGraph{
		targetDependent: make(map[string]bool),
		candidates:      make(map[string]deadCodeDecl),
		rootKeys:        make(map[string]struct{}),
		edges:           make(deadCodeEdges),
	}

	return &Declarations{packages: pkgs, graph: graph, linked: linkedNames(pkgs)}
}

// Excluded returns objects whose selected definitions cannot support
// a portable proof. SSA has already replaced constants by literals, so
// follow their declarations here, across package boundaries. A local
// constant's initializer is in the AST of the function itself.
func (index *Declarations) Excluded(i int) map[types.Object]bool {
	graph := index.graph
	if graph.definitions == nil {
		graph.indexConstants(index.packages, make(standardDefinitions))
	}

	pkg := index.packages[i]
	excluded := make(map[types.Object]bool)

	for _, obj := range pkg.TypesInfo.Uses {
		if pkg.testFunction(obj) || isPackageLevelDeadCodeObject(obj) && graph.targetConstant(obj) {
			excluded[obj] = true
		}
	}

	for _, fn := range pkg.ProductionFuncs {
		if obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok &&
			(index.linkedFunc(obj) || exportedToHost(fn) || graph.targetDependent[deadCodeObjectKey(obj)]) {
			excluded[obj] = true
		}
	}

	return excluded
}

// Analyze computes declaration reachability and conditional input impacts.
// Run it once, after all users of Excluded have obtained their inputs.
func (index *Declarations) Analyze(
	program *ssa.Program,
	report *observe.Report,
) ([]Finding, *Program) {
	pkgs, graph := index.packages, index.graph
	graph.calls.program = program

	mode := deadCodePrivate
	if program != nil {
		mode = deadCodeRepo
	}

	decls := &funcDeclIndex{
		packages: make(map[string]*Package),
		cache:    make(map[*types.Func]*ast.FuncDecl),
		misses:   make(map[*types.Func]struct{}),
	}
	ignored := make(map[*Package]map[token.Pos]struct{})

	for _, pkg := range pkgs {
		if pkg != nil {
			decls.packages[pkg.ImportPath] = pkg
			l := newPackageLinter(pkg)
			ignored[pkg] = l.deadCodeIgnoredIdentPositions()
			index.addPackageDecls(l, mode)
		}
	}

	// Resolve implicit uses only after all receiver types are known.
	iface := ifaceUses{receivers: graph.candidateReceiverTypes()}
	uses := &useCollector{
		ignored: ignored,
		iface:   iface,
		fmt: fmtConcreteFlow{
			iface: iface,
			decls: decls,
			params: fmtParamFlow{
				decls:     decls,
				forwarded: make(map[string][]fmtStringerParamUse),
				results:   make(map[string]fmtStringerResultState),
			},
			summaries: &fmtVarSummaries{vars: make(map[string]fmtStringerTypes)},
		},
		reflect: reflectionUses{
			decls: decls,
			wrappers: reflectedWrappers{
				decls:        decls,
				decodeCache:  make(map[string]reflectedWrapperSummary),
				marshalCache: make(map[string]reflectedWrapperSummary),
			},
			typeParams: reflectedTypeParams{
				decls: decls,
				files: make(map[string]*ast.File),
				fset:  token.NewFileSet(),
			},
		},
	}

	live := graph.liveObjects(uses)

	graph.live = live
	if graph.definitions == nil {
		graph.indexConstants(pkgs, nil)
	}

	scan := graph.scanUses(pkgs, mode, live)
	scan.signatures.propagate(graph.candidates)

	findings := graph.findings(live, scan.testRefs)

	var sim *Program

	if mode == deadCodeRepo {
		gaps, cases := graph.testFindings(live, scan, report)
		findings = append(findings, gaps...)
		graph.tests.references = scan.testRefs
		sim = graph.simulation(scan)
		sim.Packages, sim.Scenarios, sim.report = pkgs, cases, report
	} else {
		findings = append(findings, graph.signatureFindings(scan.signatures)...)
	}

	return append(findings, graph.fieldFindings(scan, sim, report)...), sim
}

// Program exposes the live source and simulations from a closed-world
// analysis. Edits share the original graph and never change the source.
// Keep one immutable call index for all roots. A call in a closure
// disappears only when its own source or the enclosing declaration goes.
type Program struct {
	Packages         []*Package
	Scenarios        observe.Scenarios
	ReflectedMethods bool
	scan             *usageScan
	report           *observe.Report

	callFacts
	graph       *deadCodeGraph
	signatures  map[string]*signatureUse
	fields      map[string]bool
	production  *callFacts
	owners      map[*ssa.Function]*branchOwner
	fallbacks   map[guardSite]fallback
	outgoing    map[*ast.FuncDecl][]directCall
	references  map[*ast.FuncDecl][]referenceRange
	testCallers deadCodeEdges
}

// Functions visits the same declaration set used for guard simulation.
func (p *Program) Functions(yield func(*Package, observe.Routine) bool) {
	for _, owner := range p.owners {
		if !yield(owner.site.pkg, owner.routine) {
			return
		}
	}
}

// TypeDeclaration also reports whether any use can observe a whole value.
func (p *Program) TypeDeclaration(t *types.Named) (*Package, *ast.TypeSpec, bool) {
	key := deadCodeObjectKey(t.Obj())
	decl := p.graph.candidates[key]
	node, _ := decl.node.(*ast.TypeSpec)
	_, whole := p.scan.readAll[key]

	return decl.pkg, node, whole
}

// Bypass measures the dependent functions and tests of a record
// replacement. The source type and independently used helpers survive.
func (p *Program) Bypass(
	from, to *types.Named,
	converters []*ssa.Function,
) ([]*ssa.Function, []observe.Span) {
	c := p.newCascade()
	c.keep = deadCodeObjectKey(from.Obj())

	return c.bypass(to, converters)
}

func (c *cascade) bypass(
	to *types.Named,
	converters []*ssa.Function,
) ([]*ssa.Function, []observe.Span) {
	c.testRefs[deadCodeObjectKey(to.Obj())] = struct{}{}
	for field := range to.Underlying().(*types.Struct).Fields() {
		c.testRefs[deadCodeStructFieldKeyFromNamed(to, field.Name())] = struct{}{}
	}

	for _, fn := range converters {
		key := c.sim.owners[fn].key
		c.testRefs[key] = struct{}{}
		c.lost[key] = c.sim.graph.edges[key]
	}

	var helpers []*ssa.Function
	// This is an edit to the type and its tests together. A test-only
	// constructor would still need to change, so keep its test roots.
	unused, _ := c.newlyUnused()
	for _, key := range unused {
		fn, ok := c.sim.graph.candidates[key].obj.(*types.Func)
		if !ok {
			continue
		}

		c.testRefs[key] = struct{}{}

		helpers = append(helpers, c.sim.graph.calls.program.FuncValue(fn))
	}

	var affected observe.Removal
	c.testDependencies(&affected)

	return helpers, slices.Concat(affected.Tests, affected.TestHelpers)
}

// TestReferences finds test functions and fixtures that name these
// declarations directly or through other test helpers.
func (p *Program) TestReferences(functions []*ssa.Function) []observe.Span {
	c := p.newCascade()
	c.trackTests(functions)

	var impact observe.Removal
	c.testDependencies(&impact)

	return slices.Concat(impact.Tests, impact.TestHelpers)
}

func (c *cascade) trackTests(functions []*ssa.Function) {
	for _, fn := range functions {
		c.testRefs[c.sim.owners[fn].key] = struct{}{}
	}
}

// RecordFallback adds a proven rejection arm to the normal removal analysis.
// The default of a type switch has no boolean expression to put in FixedArms.
func (sim *Program) RecordFallback(
	fn *ssa.Function,
	arm observe.Arm,
	branch ast.Node,
	evidence *observe.Delivery,
) bool {
	owner := sim.owners[fn]
	if owner == nil || evidence == nil || len(evidence.Blocked) != 0 {
		return false
	}

	if sim.fallbacks == nil {
		sim.fallbacks = make(map[guardSite]fallback)
	}

	site := guardSite{owner, arm.Pos}
	if _, seen := sim.fallbacks[site]; seen {
		return false
	}

	skip := observe.Exclusion{Start: branch.Pos(), End: branch.End()}
	sim.fallbacks[site] = fallback{branchCut{owner.site, owner.key, arm, skip}, evidence}

	return true
}

// Specialize rechecks only references removed from every projected copy.
// The remaining calls, their effects and the tests still constrain the edit.
func (p *Program) Specialize(
	root observe.Removal,
	functions []*ssa.Function,
	cuts map[*ssa.Function][]observe.Exclusion,
) observe.Removal {
	c := p.newCascade()
	c.trackTests(functions)

	dirty := make(map[*branchOwner]struct{})

	for fn, skips := range cuts {
		owner := p.owners[fn]
		for _, skip := range skips {
			c.dropEdges(branchCut{site: owner.site, key: owner.key, skip: skip})
			c.dropCalls(owner.site.fn, skip, dirty)
		}
	}

	lines := make(observe.Lines)
	c.dependents(&root, lines, dirty)
	c.recheck(dirty, nil)

	return c.finish(root, lines, p.owners[functions[0]].routine.Limit)
}

func (sim *Program) mergeAll(merges []Merge) {
	if len(merges) == 0 {
		return
	}

	byDecl := make(map[*ast.FuncDecl]*branchOwner, len(sim.owners))
	for _, owner := range sim.owners {
		byDecl[owner.site.fn] = owner
	}

	candidates := make(map[string]*ast.FuncDecl)

	for _, pair := range merges {
		if m := byDecl[pair.Drop]; m != nil {
			candidates[m.key] = pair.Drop
		}
	}

	for i, pair := range merges {
		keep, drop := byDecl[pair.Keep], byDecl[pair.Drop]
		if !compatible(keep, drop) {
			continue
		}

		merges[i] = sim.resolveMerge(keep, drop, candidates)
	}
}

// Keep and every routine it reaches must survive the redirect. In
// particular, replacing a callee by its wrapper would create recursion.
func (sim *Program) resolveMerge(
	keep, drop *branchOwner,
	candidates map[string]*ast.FuncDecl,
) Merge {
	var target *types.TypeName

	calls := replacements(drop, keep.visibleName)
	if calls == nil && keep.site.pkg != drop.site.pkg {
		target, calls = jointOwner(keep, drop)
	}

	if calls == nil {
		return Merge{}
	}

	edges := sim.graph.edges

	var required []*ast.FuncDecl

	for key := range edges.reachable(map[string]struct{}{keep.key: {}}) {
		if _, ok := edges[key][drop.key]; ok || uncertainCalls(sim.graph.candidates[key]) {
			return Merge{}
		}

		if fn := candidates[key]; fn != nil {
			required = append(required, fn)
		}
	}

	for key := range edges.reachable(map[string]struct{}{drop.key: {}}) {
		if uncertainCalls(sim.graph.candidates[key]) {
			return Merge{}
		}
	}

	return Merge{
		Keep:     keep.site.fn,
		Drop:     drop.site.fn,
		MoveTo:   target,
		Calls:    calls,
		Impact:   sim.merge(keep, drop),
		required: required,
	}
}

// A function variable can acquire its target in init. A method in a
// _test.go file can hide a promoted production method. Neither edge can
// be ruled out by the augmented graph, even if an edit still compiles.
func uncertainCalls(decl deadCodeDecl) bool {
	fn, ok := decl.node.(*ast.FuncDecl)
	if !ok || fn.Body == nil {
		return false
	}

	info := decl.pkg.TypesInfo

	for node := range ast.Preorder(fn.Body) {
		switch n := node.(type) {
		case *ast.SelectorExpr:
			if sel := info.Selections[n]; sel != nil && unstableSelection(decl.pkg, sel) {
				return true
			}
		case *ast.CallExpr:
			if info.Types[n.Fun].IsType() {
				continue
			}

			switch info.Uses[astutil.CalleeIdent(n.Fun)].(type) {
			case *types.Func, *types.Builtin:
			default:
				return true
			}
		}
	}

	return false
}

func unstableSelection(p *Package, sel *types.Selection) bool {
	if sel.Kind() == types.FieldVal {
		return false
	}

	if types.IsInterface(sel.Recv()) {
		return true
	}

	return p.testFunction(sel.Obj())
}

func (p *Package) testFunction(obj types.Object) bool {
	fn, ok := obj.(*types.Func)

	return ok && fn.Pkg() == p.TypesPkg &&
		strings.HasSuffix(p.FSet.PositionFor(obj.Pos(), false).Filename, "_test.go")
}

func jointOwner(keep, drop *branchOwner) (*types.TypeName, []Replacement) {
	name := keep.site.fn.Name

	target := dataOwner(keep.routine.Function.Signature)
	if !name.IsExported() || target == nil || target.Pkg().Scope().Lookup(name.Name) != nil {
		return nil, nil
	}

	path := target.Pkg().Path()
	if path == keep.site.pkg.ImportPath || path == drop.site.pkg.ImportPath {
		return nil, nil
	}

	atSite := func(site observe.CallSite) string { return visibleName(site, path, name, "") }

	a, b := replacements(keep, atSite), replacements(drop, atSite)
	if a == nil || b == nil {
		return nil, nil
	}

	return target, append(a, b...)
}

func dataOwner(sig *types.Signature) *types.TypeName {
	if sig.Params().Len() != 1 || sig.Results().Len() != 1 ||
		!types.Identical(sig.Params().At(0).Type(), sig.Results().At(0).Type()) {
		return nil
	}

	t := types.Unalias(sig.Params().At(0).Type())
	if list, ok := t.(*types.Slice); ok {
		t = types.Unalias(list.Elem())
	}

	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return nil
	}

	return named.Obj()
}

// Only redirect complete, direct call sets. The ordinary graph already
// excludes generated, generic, target-dependent and production-dead bodies
// from this index. A function value can escape to an unknown caller.
func (sim *Program) merge(keep, drop *branchOwner) *observe.Removal {
	c := sim.newCascade()
	c.keep = keep.key
	c.original = make(observe.Arguments)
	c.redirect = func(obj *types.Func) observe.Body {
		body := sim.graph.sourceBody(obj)
		if body.Function == drop.routine.Function {
			return keep.routine.Body
		}

		return body
	}

	// All incoming calls, including tests, now reach Keep. Only Drop's
	// outgoing edges disappear. Its own body counts once even in a cycle.
	c.unused[drop.key] = true
	c.lost[drop.key] = sim.graph.edges[drop.key]
	fn := drop.site.fn
	lines := make(observe.Lines)
	span := lines.Add(drop.site.pkg.FSet, fn.Name.Name, fn.Pos(), fn.End())
	root := observe.Removal{Position: span.Position, Kind: "merge", Statements: span}
	dirty := make(map[*branchOwner]struct{})
	c.dropCalls(fn, observe.Exclusion{}, dirty)
	c.dependents(&root, lines, dirty)
	c.recheck(dirty, nil)
	result := c.finish(root, lines, drop.site.pkg.MaxStates)

	return &result
}

func compatible(keep, drop *branchOwner) bool {
	if keep == nil || drop == nil || keep == drop {
		return false
	}

	a, b := keep.routine, drop.routine

	return !a.CompileOnlyUse && !b.CompileOnlyUse && len(a.Calls) > 0 && len(b.Calls) > 0 &&
		a.Function.Signature.Recv() == nil && b.Function.Signature.Recv() == nil &&
		sameContract(a.Function.Signature, b.Function.Signature)
}

// Separate importers can load distinct objects for a single declaration.
// Only admit simple named value types here. CheckSet then checks all
// edited calls again under one importer before confirming the redirect.
func sameContract(a, b *types.Signature) bool {
	if types.Identical(a, b) {
		return true
	}

	if a.Variadic() != b.Variadic() {
		return false
	}

	return sameSlots(a.Params(), b.Params()) && sameSlots(a.Results(), b.Results())
}
func sameSlots(a, b *types.Tuple) bool {
	if a.Len() != b.Len() {
		return false
	}

	for i := range a.Len() {
		x, y := types.Unalias(a.At(i).Type()), types.Unalias(b.At(i).Type())
		l, ls := x.(*types.Slice)

		r, rs := y.(*types.Slice)
		if ls && rs {
			x, y = types.Unalias(l.Elem()), types.Unalias(r.Elem())
		}

		if types.Identical(x, y) {
			continue
		}

		if !sameNamed(x, y) {
			return false
		}
	}

	return true
}
func sameNamed(a, b types.Type) bool {
	x, ok := a.(*types.Named)
	y, other := b.(*types.Named)

	return ok && other && x.TypeArgs().Len() == 0 && y.TypeArgs().Len() == 0 &&
		x.Obj().
			Pkg() !=
			nil && y.Obj().Pkg() != nil && x.Obj().Name() == y.Obj().Name() && x.Obj().Pkg().Path() == y.Obj().Pkg().Path()
}

func replacements(owner *branchOwner, callee func(observe.CallSite) string) []Replacement {
	var calls []Replacement

	for _, site := range owner.routine.Calls {
		name := callee(site)
		if name == "" || site.Syntax == nil || site.TargetDependent {
			return nil
		}

		calls = append(calls, Replacement{site.Files, site.Syntax, name})
	}

	return calls
}

// A caller must be able to name the survivor without moving declarations
// or introducing an import. Check for local shadowing at the actual call.
func (keep *branchOwner) visibleName(site observe.CallSite) string {
	return visibleName(site, keep.site.pkg.ImportPath, keep.site.fn.Name, keep.key)
}

func visibleName(site observe.CallSite, path string, name *ast.Ident, key string) string {
	caller := observe.Enclosing(site.Call.Parent()).Package()
	if caller == nil {
		return ""
	}

	pos := site.Call.Pos()
	pkg := caller.Pkg.Scope()

	scope := pkg.Innermost(pos)
	if scope == nil {
		return ""
	}

	if _, obj := scope.LookupParent(name.Name, pos); key != "" && deadCodeObjectKey(obj) == key {
		return name.Name
	}

	if !name.IsExported() {
		return ""
	}

	file := scope
	for file.Parent() != pkg {
		file = file.Parent()
	}

	for _, alias := range file.Names() {
		imported, ok := file.Lookup(alias).(*types.PkgName)
		if ok && imported.Imported().Path() == path {
			_, obj := scope.LookupParent(alias, pos)
			if obj == imported {
				return alias + "." + name.Name
			}
		}
	}

	return ""
}

func (graph *deadCodeGraph) simulation(scan *usageScan) *Program {
	sim := &Program{
		ReflectedMethods: scan.signatures.reflected,
		scan:             scan,
		graph:            graph,
		signatures:       scan.signatures.functions,
		fields:           make(map[string]bool),
		owners:           make(map[*ssa.Function]*branchOwner),
		outgoing:         make(map[*ast.FuncDecl][]directCall),
		references:       make(map[*ast.FuncDecl][]referenceRange),
	}
	sim.original = make(observe.Arguments)

	for key := range scan.sites {
		decl := graph.candidates[key]
		if field, ok := decl.node.(*ast.Field); ok && scan.independentField(decl.owner, field) {
			sim.fields[key] = true
		}
	}

	for key := range graph.live {
		decl := graph.candidates[key]
		if _, ok := decl.obj.(*types.Func); ok {
			sim.index(key, decl.pkg, graph.routine(key, sim.signatures[key]))
		}
	}

	// Commands and initializers can check a callee's return value even
	// though there is no complete list of calls entering these functions.
	for _, root := range graph.rootUses {
		fn, ok := root.node.(*ast.FuncDecl)
		if !ok || (fn.Name.Name != mainPkgName && fn.Name.Name != initFuncName) {
			continue
		}

		obj, ok := root.pkg.TypesInfo.Defs[fn.Name].(*types.Func)
		if !ok {
			continue
		}

		key := deadCodeObjectKey(obj)
		body := observe.Body{
			Function:        graph.calls.program.FuncValue(obj),
			Files:           root.pkg.FSet,
			Info:            root.pkg.TypesInfo,
			TargetDependent: graph.usesBuildTarget(key),
		}
		sim.index(
			key,
			root.pkg,
			observe.Routine{Body: body, Arms: root.pkg.Arms, Limit: root.pkg.MaxStates},
		)
	}

	// All-caller SSA facts can be stronger than a single join of direct
	// arguments. Already proven constants are not effects of a deletion.
	maps.Copy(sim.original, scan.signatures.inputs)
	sim.baseline = scan.signatures.constants

	return sim
}

func (sim *Program) index(key string, pkg *Package, r observe.Routine) {
	if r.Function == nil || r.Function.TypeParams().Len() != 0 ||
		r.Function.Signature.RecvTypeParams().Len() != 0 {
		return
	}

	fn, ok := r.Function.Syntax().(*ast.FuncDecl)
	if _, generated := pkg.GeneratedDecls[fn]; !ok || generated {
		return
	}

	// Keep local field reads even when an unrelated array bound or
	// constant makes the caller set unsuitable for a portable proof.
	if r.TargetDependent {
		r.Calls = nil
	}

	target := &branchOwner{key: key, site: fieldSite{pkg: pkg, fn: fn}, routine: r}
	sim.owners[r.Function] = target
	maps.Copy(sim.original, r.CallInputs(nil, nil))

	for _, site := range r.Calls {
		if site.Test {
			continue
		}

		owner := observe.Enclosing(site.Call.Parent())

		if fn, ok := owner.Syntax().(*ast.FuncDecl); ok {
			sim.outgoing[fn] = append(sim.outgoing[fn], directCall{site.Call, target})
		}
	}
}

// sourceFilename maps a -trimpath position filename to its file on disk.
func (pkg *Package) sourceFilename(filename string) string {
	if filename == "" || filepath.IsAbs(filename) {
		return filename
	}

	if dir, ok := pkg.TrimmedDirs[filepath.Dir(filename)]; ok {
		return filepath.Join(dir.Dir, filepath.Base(filename))
	}

	return filename
}

type packageLinter struct {
	pkg *Package
}

func newPackageLinter(pkg *Package) *packageLinter {
	return &packageLinter{pkg: pkg}
}

func (l *packageLinter) forEachProductionDecl(fn func(ast.Decl)) {
	for _, decl := range l.pkg.ProductionDecls {
		fn(decl)
	}
}

func (l *packageLinter) forEachProductionFunc(fn func(*ast.FuncDecl)) {
	for _, decl := range l.pkg.ProductionFuncs {
		fn(decl)
	}
}
