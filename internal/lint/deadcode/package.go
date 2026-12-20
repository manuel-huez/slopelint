package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"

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
// It returns a second pass for independent guard cuts and function merges.
func Repo(pkgs []*Package, program *ssa.Program, report *observe.Report) ([]Finding, Deletions) {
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

	var (
		sim      *simulation
		simulate Deletions
	)

	if mode == deadCodeRepo {
		findings = append(findings, graph.testFindings(live, scan, report)...)
		graph.tests.references = scan.testRefs
		sim = graph.simulation(scan)
		simulate = func(merges []Merge) map[token.Position]observe.Removal {
			return sim.simulateAll(pkgs, report, merges)
		}
	} else {
		findings = append(findings, graph.signatureFindings(scan.signatures)...)
	}

	return append(findings, graph.fieldFindings(scan, sim, report)...), simulate
}

func (graph *deadCodeGraph) simulation(scan *usageScan) *simulation {
	sim := &simulation{
		graph:      graph,
		signatures: scan.signatures.functions,
		fields:     make(map[string]bool),
		owners:     make(map[*ssa.Function]*branchOwner),
		outgoing:   make(map[*ast.FuncDecl][]directCall),
		references: make(map[*ast.FuncDecl][]referenceRange),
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
			observe.Routine{Body: body, Arms: root.pkg.Arms},
		)
	}

	// All-caller SSA facts can be stronger than a single join of direct
	// arguments. Already proven constants are not effects of a deletion.
	maps.Copy(sim.original, scan.signatures.inputs)
	sim.baseline = scan.signatures.constants

	return sim
}

func (sim *simulation) index(key string, pkg *Package, r observe.Routine) {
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
