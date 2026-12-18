package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
)

type deadCodeMode uint8

const (
	deadCodePrivate deadCodeMode = iota
	deadCodeRepo
)

type deadCodeDecl struct {
	obj      types.Object
	node     ast.Node
	owner    string
	name     string
	kind     string
	pos      token.Pos
	exported bool
	pkg      *Package
}

type deadCodeGraph struct {
	candidates map[string]deadCodeDecl
	rootUses   []deadCodeRootUse
	rootKeys   map[string]struct{}
	roots      map[string]struct{}
	edges      map[string]map[string]struct{}
}

type deadCodeRootUse struct {
	pkg  *Package
	node ast.Node
}

// funcDeclIndex finds source declarations of functions in the analyzed
// packages. Lookups are cached for the whole run.
type funcDeclIndex struct {
	packages map[string]*Package
	cache    map[*types.Func]*ast.FuncDecl
	misses   map[*types.Func]struct{}
}

func (index *funcDeclIndex) forEachPackage(fn func(*Package)) {
	for _, pkg := range index.packages {
		fn(pkg)
	}
}

// Private reports production-dead private declarations within one package.
func Private(pkg *Package) []Finding {
	return findDeadCode([]*Package{pkg}, deadCodePrivate)
}

// Repo reports declarations unreachable from repository entrypoints.
func Repo(pkgs []*Package) []Finding {
	return findDeadCode(pkgs, deadCodeRepo)
}

func findDeadCode(pkgs []*Package, mode deadCodeMode) []Finding {
	graph := &deadCodeGraph{
		candidates: make(map[string]deadCodeDecl),
		rootUses:   make([]deadCodeRootUse, 0),
		rootKeys:   make(map[string]struct{}),
		edges:      make(map[string]map[string]struct{}),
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
			ignored[pkg] = newPackageLinter(pkg).deadCodeIgnoredIdentPositions()
		}
	}

	iface := ifaceUses{candidates: graph.candidates}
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
			summaries: &fmtVarSummaries{
				values:  make(map[string][]types.Type),
				slices:  make(map[string][]types.Type),
				unknown: make(map[string]struct{}),
			},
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

	index := declIndex{graph: graph, uses: uses}

	for _, pkg := range pkgs {
		if pkg != nil {
			index.addPackageDecls(newPackageLinter(pkg), mode)
		}
	}

	live := graph.liveObjects(uses)
	scan := scanFields(pkgs, mode)

	return append(graph.findings(live, scan.testRefs), graph.fieldFindings(scan, live, mode)...)
}

func (graph *deadCodeGraph) addCandidate(key string, decl deadCodeDecl) {
	graph.candidates[key] = decl
}

// Only fmt's package variable summaries depend on the previously live
// functions. Keep the other uses fixed across reachability passes.
func (graph *deadCodeGraph) liveObjects(uses *useCollector) map[string]struct{} {
	for _, root := range graph.rootUses {
		maps.Copy(graph.rootKeys, uses.staticUses(newPackageLinter(root.pkg), root.node))
	}

	fixed := make(deadCodeEdges, len(graph.candidates))
	for key, decl := range graph.candidates {
		fixed[key] = uses.staticUses(newPackageLinter(decl.pkg), decl.node)
	}

	var live map[string]struct{}

	for {
		graph.roots = maps.Clone(graph.rootKeys)
		for _, root := range graph.rootUses {
			maps.Copy(
				graph.roots,
				uses.fmt.fmtStringerFlowUses(newPackageLinter(root.pkg), root.node),
			)
		}

		for key, decl := range graph.candidates {
			graph.edges[key] = fixed[key]

			extra := uses.fmt.fmtStringerFlowUses(newPackageLinter(decl.pkg), decl.node)
			if len(extra) > 0 {
				maps.Copy(extra, fixed[key])
				graph.edges[key] = extra
			}
		}

		next := graph.reachableObjects()
		if maps.Equal(live, next) {
			return next
		}

		live = next
		uses.fmt.resetFmtStringerVarSummaries(live)
	}
}

func (graph *deadCodeGraph) reachableObjects() map[string]struct{} {
	live := make(map[string]struct{})
	work := make([]string, 0, len(graph.roots))

	for obj := range graph.roots {
		if _, ok := graph.candidates[obj]; !ok {
			continue
		}

		live[obj] = struct{}{}
		work = append(work, obj)
	}

	for len(work) > 0 {
		current := work[len(work)-1]
		work = work[:len(work)-1]

		for next := range graph.edges[current] {
			if _, ok := graph.candidates[next]; !ok {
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

// Count live referrers once. A root reference keeps a helper live even
// if all of its other callers disappear. Self-recursion adds no caller.
func (graph *deadCodeGraph) liveReferences(live map[string]struct{}) map[string]int {
	refs := make(map[string]int, len(live))
	for key := range live {
		if _, root := graph.roots[key]; root {
			refs[key]++
		}

		for target := range graph.edges[key] {
			if _, found := live[target]; found && target != key {
				refs[target]++
			}
		}
	}

	return refs
}

// Count a helper only after all of its production referrers are in the
// group. This deliberately leaves out mutually recursive dependencies.
func (graph *deadCodeGraph) functionGroup(
	key string,
	refs map[string]int,
	tests map[string]string,
) deadCodeGroup {
	group := deadCodeGroup{root: graph.candidates[key]}
	dropped := make(map[string]int)
	work := []string{key}

	for len(work) > 0 {
		from := work[len(work)-1]
		work = work[:len(work)-1]

		group.include(graph.candidates[from], tests[from])

		for target := range graph.edges[from] {
			if target == key || target == from || refs[target] == 0 {
				continue
			}

			if _, fn := graph.candidates[target].node.(*ast.FuncDecl); !fn {
				continue
			}

			dropped[target]++
			if dropped[target] == refs[target] {
				work = append(work, target)
			}
		}
	}

	return group
}
