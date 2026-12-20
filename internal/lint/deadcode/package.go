package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"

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
}

// Deletions evaluates guard cuts and populates each merge's impact.
// Each edit is evaluated in isolation without mutating the syntax tree.
type Deletions func([]Merge) map[token.Position]observe.Removal

// Private reports production-dead private declarations within one package.
func Private(pkg *Package) []Finding {
	findings, _ := Repo([]*Package{pkg}, nil, nil)
	return findings
}

// Repo analyzes declaration reachability and conditional input impacts.
// The returned program shares its graph with design and deletion analysis.
func Repo(pkgs []*Package, program *ssa.Program, report *observe.Report) ([]Finding, *Program) {
	mode := deadCodePrivate
	if program != nil {
		mode = deadCodeRepo
	}

	graph := &deadCodeGraph{
		calls:           callIndex{program: program},
		targetDependent: make(map[string]bool),
		candidates:      make(map[string]deadCodeDecl),
		rootUses:        make([]deadCodeRootUse, 0),
		rootKeys:        make(map[string]struct{}),
		edges:           make(deadCodeEdges),
	}
	decls := &funcDeclIndex{
		packages: make(map[string]*Package),
		cache:    make(map[*types.Func]*ast.FuncDecl),
		misses:   make(map[*types.Func]struct{}),
	}
	index := declIndex{graph: graph, linked: linkedNames(pkgs)}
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
	graph.indexConstants(pkgs)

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
