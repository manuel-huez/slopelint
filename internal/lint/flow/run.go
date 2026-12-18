package flow

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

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
	Files     []*ast.File
	FSet      *token.FileSet
	TypesPkg  *types.Package
	TypesInfo *types.Info
}

// Export is one package function's inferred and explicit summary.
type Export struct {
	Obj     *types.Func
	Key     string
	Summary CallSummary
}

// Options configures a single-package flow run.
type Options struct {
	MaxStates int
	External  func(*types.Func) (CallSummary, bool)
	Report    func(pos token.Pos, kind, msg string)
	OnFunc    func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt)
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

	q := &exprQuery{
		fset:          pkg.FSet,
		info:          pkg.TypesInfo,
		typesPkg:      pkg.TypesPkg,
		renderCache:   make(map[ast.Node]string),
		effects:       make(map[ast.Expr]*writeScan),
		localFuncLits: collectLocalFuncLits(pkg.Files, pkg.TypesInfo),
	}
	q.indirectWrites = collectIndirectWrites(pkg.Files, q)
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
	values := newPureValues(q, pkg.Files)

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

	// Relational proofs need the local bodies, not the serialized contracts.
	q.pure = values

	walker := newPathWalker(q, calls, discardFinding)
	walker.inv.callers = collectCallerTargets(pkg, q)
	local := analyzePackageFiles(pkg.Files, walker, opts.OnFunc)
	walkCallerSeeds(walker.inv.callers.seeds(), local, q, calls, report)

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

// PackageFuncObjects maps function keys to type objects for summarizable package functions.
func PackageFuncObjects(pkg *Package) map[string]*types.Func {
	out := make(map[string]*types.Func)

	for _, fn := range summarizableFuncs(pkg) {
		out[fn.key] = fn.obj
	}

	return out
}

type bodyFinding struct {
	body      *ast.BlockStmt
	pos       token.Pos
	kind, msg string
}

func analyzePackageFiles(
	files []*ast.File,
	walker *pathWalker,
	onFunc func(*ast.FuncType, *ast.FieldList, *ast.BlockStmt),
) []bodyFinding {
	var local []bodyFinding

	analyzeFunction := func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
		if hasUnsupportedJumps(body) {
			return
		}

		if onFunc != nil {
			onFunc(fnType, recv, body)
		}

		walker.report = func(pos token.Pos, kind, msg string) {
			local = append(local, bodyFinding{body, pos, kind, msg})
		}
		walker.execBlock(body.List, []state{newState()})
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

	return local
}

// Publish one set of edits per function. A caller fact may change which
// copy of a repeated test the walk keeps. Combining both walks could
// recommend deleting both copies. Keep local evidence for unchanged edits.
func walkCallerSeeds(
	seeds []callerSeed, local []bodyFinding, q *exprQuery, calls *callFacts, report reportFunc,
) {
	revisited := make(map[*ast.BlockStmt]bool, len(seeds))
	for _, seed := range seeds {
		revisited[seed.decl.Body] = true
	}

	known := make(map[bodyFinding]bool)

	for _, f := range local {
		if revisited[f.body] {
			known[f] = true
		} else {
			report(f.pos, f.kind, f.msg)
		}
	}

	for _, seed := range seeds {
		if hasUnsupportedJumps(seed.decl.Body) {
			continue
		}

		walker := newPathWalker(q, calls, func(pos token.Pos, kind, msg string) {
			if !known[bodyFinding{seed.decl.Body, pos, kind, msg}] &&
				!strings.Contains(msg, everyCallerText) {
				msg += "; " + seed.because
			}

			report(pos, kind, msg)
		})
		walker.execBlock(seed.decl.Body.List, []state{seed.state})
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
