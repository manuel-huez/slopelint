package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

const (
	defaultMaxStates = 32
	boolTrueText     = "true"
	boolFalseText    = "false"
	zeroIntText      = "0"
	panicText        = "panic"
)

// Package holds the parsed and type-checked inputs for path analysis.
type Package struct {
	Callers   observe.Callers
	Arms      observe.FixedArms
	TestOnly  bool
	Files     []*ast.File
	FSet      *token.FileSet
	TypesPkg  *types.Package
	TypesInfo *types.Info
	targets   map[types.Object]bool
	prepared  *pureValues
}

// Export is one package function's inferred and explicit summary.
type Export struct {
	Obj     *types.Func
	Key     string
	Summary CallSummary
}

// Options configures a single-package flow run.
type Options struct {
	// In the repository runner, check bodies after all packages are available.
	DeferChecks bool
	MaxStates   int
	External    func(*types.Func) (CallSummary, bool)
	Report      func(pos token.Pos, kind, msg string)
	OnFunc      func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt)
}

type flowResult struct {
	next             []state
	breaks           []state
	continues        []state
	fallthroughs     []state
	labeledBreaks    map[string][]state
	labeledContinues map[string][]state
	returns          []returnState
}

type returnKind uint8

const (
	returnUnspecified returnKind = iota
	returnBoolTrue
	returnBoolFalse
	returnNil
	returnNonNil
)

type returnState struct {
	state state
	kinds map[int]returnKind
}

func cloneReturnKinds(in map[int]returnKind) map[int]returnKind {
	if len(in) == 0 {
		return nil
	}

	out := make(map[int]returnKind, len(in))
	maps.Copy(out, in)

	return out
}

// Run infers package call summaries and walks all functions in pkg.
func Run(pkg *Package, opts Options) []Export {
	if opts.MaxStates <= 0 {
		opts.MaxStates = defaultMaxStates
	}

	external := opts.External
	if external == nil {
		external = func(*types.Func) (CallSummary, bool) { return CallSummary{}, false }
	}

	report := opts.Report
	if report == nil {
		report = discardFinding
	}

	values := pkg.prepare(opts.OnFunc)
	q := values.q
	explicit := collectContracts(pkg, report)
	funcs := summarizableFuncs(pkg)
	calls := &callFacts{
		q:        q,
		budget:   stateBudget(opts.MaxStates),
		explicit: explicit,
		inferred: make(map[string]CallSummary, len(funcs)),
		external: external,
	}

	parallel := smellcheck.ParallelParams(pkg.TypesInfo, pkg.Files, func(fn *types.Func) []int {
		summary, _ := external(fn)

		return summary.ParallelParams
	})

	for index := range funcs {
		fn := &funcs[index]
		fn.parallel = parallel[fn.obj]
		// A fact about a reassigned parameter or modified copy need not
		// hold for the original argument when the call returns.
		fn.bindings = slices.DeleteFunc(fn.bindings, func(b summaryBinding) bool {
			return values.written[b.obj]
		})
	}

	// Summary walks repeat the main walk, so their diagnostics are dropped.
	inferCallSummaries(funcs, calls, newPathWalker(q, calls, discardFinding))

	if opts.DeferChecks {
		pkg.prepared = values
	} else {
		sources := make(Sources)
		sources.Add(pkg)
		values.sources = sources
		q.pure = values

		checkBodies(pkg, calls, nil, report)
	}

	exports := make([]Export, 0, len(funcs))
	for _, fn := range funcs {
		exports = append(exports, Export{
			Obj:     fn.obj,
			Key:     fn.key,
			Summary: calls.exported(fn),
		})
	}

	return exports
}

func (pkg *Package) prepare(
	onFunc func(*ast.FuncType, *ast.FieldList, *ast.BlockStmt),
) *pureValues {
	q := &exprQuery{
		fset:          pkg.FSet,
		testOnly:      pkg.TestOnly,
		info:          pkg.TypesInfo,
		targets:       pkg.targetValues(),
		typesPkg:      pkg.TypesPkg,
		renderCache:   make(map[ast.Node]string),
		effects:       make(map[ast.Expr]*writeScan),
		localFuncLits: collectLocalFuncLits(pkg.Files, pkg.TypesInfo),
	}
	values := newPureValues(q, pkg.Files)
	forEachBody(pkg.Files, func(typ *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
		values.bodies = append(values.bodies, body)
		if onFunc != nil {
			onFunc(typ, recv, body)
		}
	})

	return values
}

// Sources indexes checked function bodies by package and receiver. Imported
// objects come from export data, so they do not have the same object identity
// as the source declarations. The index is read-only during checks.
type Sources map[string]functionBody

type functionBody struct {
	decl    *ast.FuncDecl
	fn      *types.Func
	info    *types.Info
	targets map[types.Object]bool
}

func (src Sources) Add(pkg *Package) {
	for _, file := range pkg.Files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}

			src[smellcheck.FuncObjectKey(obj)] = functionBody{
				decl:    fn,
				fn:      obj,
				info:    pkg.TypesInfo,
				targets: pkg.targetValues(),
			}
		}
	}
}

// Check uses current source bodies and the same summaries whether a package
// was analyzed in this run or replayed from its package cache.
func (src Sources) Check(
	pkg *Package,
	summaries map[string]CallSummary,
	imported Callbacks,
	maxStates int,
	report func(token.Pos, string, string),
) Callbacks {
	values := pkg.prepared

	pkg.prepared = nil
	if values == nil {
		values = pkg.prepare(nil)
	}

	q := values.q
	q.pure = values
	values.sources = src

	return checkBodies(
		pkg,
		&callFacts{q: q, budget: stateBudget(maxStates), inferred: summaries},
		imported,
		report,
	)
}

func checkBodies(pkg *Package, calls *callFacts, imported Callbacks, report reportFunc) Callbacks {
	q := calls.q
	walker := newPathWalker(q, calls, report)
	walker.arms = pkg.Arms
	callers := collectCallerTargets(pkg, calls)
	walker.inv.callers = callers
	walker.cond.callers = callers

	return callers.walk(q.pure.bodies, imported, func(body *ast.BlockStmt, target *callerTarget) {
		seed, ok := callers.seed(target)
		if target != nil && target.examples != nil {
			callers.compareTestCalls(target, walker)
		}

		if !ok {
			walker.execBlock(body.List, []state{newState()})
			return
		}

		walker.checkSeededBody(body, seed)
	})
}

// PackageFuncObjects maps function keys to type objects for summarizable package functions.
func PackageFuncObjects(pkg *Package) map[string]*types.Func {
	out := make(map[string]*types.Func)

	for _, fn := range summarizableFuncs(pkg) {
		out[fn.key] = fn.obj
	}

	return out
}

type bodyFinding struct {
	pos       token.Pos
	kind, msg string
}

type bodyFindings []bodyFinding

func (findings *bodyFindings) add(pos token.Pos, kind, msg string) {
	*findings = append(*findings, bodyFinding{pos, kind, msg})
}

func forEachBody(
	files []*ast.File,
	visit func(*ast.FuncType, *ast.FieldList, *ast.BlockStmt),
) {
	analyzeFunction := func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
		if !hasUnsupportedJumps(body) {
			visit(fnType, recv, body)
		}
	}

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch fn := n.(type) {
			case *ast.FuncDecl:
				if fn.Body != nil {
					analyzeFunction(fn.Type, fn.Recv, fn.Body)
				}

				return false
			case *ast.FuncLit:
				analyzeFunction(fn.Type, nil, fn.Body)
				return false
			default:
				return true
			}
		})
	}
}

// Publish only edits proved by the seeded walk. A second walk, needed
// only for bodies with findings, distinguishes purely local explanations.
// It cannot contribute call facts or conflicting recommendations.
func (w *pathWalker) checkSeededBody(body *ast.BlockStmt, seed callerSeed) {
	var findings bodyFindings

	report := w.report
	w.report = findings.add
	w.execBlock(body.List, []state{seed.state})
	w.report = report

	if len(findings) == 0 {
		return
	}

	local := make(map[bodyFinding]bool)
	check := newPathWalker(w.q, w.calls, func(pos token.Pos, kind, msg string) {
		local[bodyFinding{pos, kind, msg}] = true
	})
	check.execBlock(body.List, []state{newState()})

	for _, f := range findings {
		if !local[f] && !strings.Contains(f.msg, everyCallerText) {
			f.msg += "; " + seed.because
		}

		report(f.pos, f.kind, f.msg)
	}
}

func hasUnsupportedJumps(body *ast.BlockStmt) bool {
	unsupported := false

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BranchStmt:
			if n.Tok == token.GOTO {
				unsupported = true
				return false
			}
		}

		return !unsupported
	})

	return unsupported
}
