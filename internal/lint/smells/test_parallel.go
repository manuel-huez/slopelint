package smells

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

const serialMarkerPrefix = "//slopelint:serial"

// SerialMarker returns the reason of a //slopelint:serial comment, which
// states why a test does not call t.Parallel().
func SerialMarker(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, serialMarkerPrefix)
	if !ok {
		return "", false
	}

	if first, _ := utf8.DecodeRuneInString(rest); rest != "" && !unicode.IsSpace(first) {
		return "", false
	}

	return strings.TrimSpace(rest), true
}

// testParallelCheck reports runnable tests that do not call t.Parallel(),
// and serial markers that lack a reason or are no longer needed.
type testParallelCheck struct {
	ruleEnv
}

func (l testParallelCheck) check() {
	walk := newParallelWalk(l.pkg.TypesInfo, l.pkg.Files, l.pkg.ImportedParallelParams)

	for _, file := range l.pkg.TestFiles {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok &&
				runnableTestPackage(l.pkg.TypesInfo, fn) != nil {
				l.checkTest(fn, walk)
			}
		}
	}
}

func (l testParallelCheck) checkTest(fn *ast.FuncDecl, walk parallelWalk) {
	var (
		marker *ast.Comment
		reason string
	)

	if fn.Doc != nil {
		for _, comment := range fn.Doc.List {
			if text, ok := SerialMarker(comment.Text); ok {
				marker, reason = comment, text

				break
			}
		}
	}

	var param types.Object
	if names := fn.Type.Params.List[0].Names; len(names) == 1 {
		param = l.pkg.TypesInfo.Defs[names[0]]
	}

	name := fn.Name.Name

	calls := walk.calls(fn.Body, param, make(map[*ast.FuncDecl]bool))

	switch {
	case calls > 1:
		l.report(fn.Name.Pos(), "test_not_parallel", fmt.Sprintf(
			`test %q calls t.Parallel() more than once, directly or through a helper, and Go panics on the second call; keep only one`,
			name,
		))
	case calls == 1:
		l.checkSubtests(fn, param, walk)

		if marker != nil {
			l.report(marker.Pos(), "test_not_parallel", fmt.Sprintf(
				`test %q calls t.Parallel(), so its //slopelint:serial marker is stale; remove the marker`,
				name,
			))
		}
	// Go panics when t.Parallel() is combined with t.Setenv or t.Chdir, also
	// when a subtest calls them, so such tests are serial by necessity.
	case l.changesProcessState(fn.Body, walk.funcs, make(map[types.Object]struct{})):
		if marker != nil {
			l.report(marker.Pos(), "test_not_parallel", fmt.Sprintf(
				`test %q uses t.Setenv or t.Chdir, which already forbid t.Parallel(); remove its //slopelint:serial marker`,
				name,
			))
		}
	case marker == nil:
		l.report(fn.Name.Pos(), "test_not_parallel", fmt.Sprintf(
			`test %q does not call t.Parallel(); remove the shared state that forces serial runs and add it, or state the reason with //slopelint:serial <reason>`,
			name,
		))
	case reason == "":
		l.report(marker.Pos(), "test_not_parallel", fmt.Sprintf(
			`test %q has //slopelint:serial without a reason; name the shared state that forces serial runs after the marker`,
			name,
		))
	}
}

// parallelWalk finds t.Parallel() calls on a *testing.T: direct, in
// same-package helpers given it at any depth, or in imported helpers through
// their call summaries.
type parallelWalk struct {
	info     *types.Info
	funcs    map[types.Object]*ast.FuncDecl
	imported func(*types.Func) []int
}

func newParallelWalk(
	info *types.Info,
	files []*ast.File,
	imported func(*types.Func) []int,
) parallelWalk {
	walk := parallelWalk{
		info:     info,
		funcs:    make(map[types.Object]*ast.FuncDecl),
		imported: imported,
	}

	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				walk.funcs[info.Defs[fn.Name]] = fn
			}
		}
	}

	return walk
}

// calls counts the top-level statements of body that call t.Parallel() on
// param. A subtest's Parallel does not make its parent parallel, so function
// literals are not searched. visiting stops recursion through helper cycles.
func (walk parallelWalk) calls(
	body *ast.BlockStmt,
	param types.Object,
	visiting map[*ast.FuncDecl]bool,
) int {
	if param == nil {
		return 0
	}

	count := 0

	for _, stmt := range body.List {
		call, ok := exprStmtCall(stmt)
		if !ok {
			continue
		}

		if selector, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok &&
			isPackageFuncCall(walk.info, call, testingImportPath, "Parallel") &&
			identObject(walk.info, selector.X) == param {
			count++

			continue
		}

		if walk.helperCalls(call, param, visiting) {
			count++
		}
	}

	return count
}

func (walk parallelWalk) helperCalls(
	call *ast.CallExpr,
	param types.Object,
	visiting map[*ast.FuncDecl]bool,
) bool {
	fn, _, ok := calledFunc(walk.info, call)
	if !ok {
		return false
	}

	params := fn.Signature().Params()

	for index, arg := range call.Args {
		if identObject(walk.info, arg) != param || index >= params.Len() {
			continue
		}

		helper := walk.funcs[fn]
		if helper == nil {
			return walk.imported != nil && slices.Contains(walk.imported(fn), index)
		}

		if visiting[helper] {
			return false
		}

		visiting[helper] = true
		defer delete(visiting, helper)

		return walk.calls(helper.Body, params.At(index), visiting) > 0
	}

	return false
}

// ParallelParams maps each function in files to the indexes of the
// parameters it calls t.Parallel() on, so tests in other packages see
// helpers that do it.
func ParallelParams(
	info *types.Info,
	files []*ast.File,
	imported func(*types.Func) []int,
) map[*types.Func][]int {
	walk := newParallelWalk(info, files, imported)

	return walk.params()
}

func (walk parallelWalk) params() map[*types.Func][]int {
	out := make(map[*types.Func][]int)

	for obj, fn := range walk.funcs {
		fnObj, ok := obj.(*types.Func)
		if !ok {
			continue
		}

		params := fnObj.Signature().Params()
		for index := range params.Len() {
			if walk.calls(fn.Body, params.At(index), map[*ast.FuncDecl]bool{fn: true}) > 0 {
				out[fnObj] = append(out[fnObj], index)
			}
		}
	}

	return out
}

// changesProcessState matches t.Setenv or t.Chdir anywhere in body, or in
// same-package functions it reaches. seen stops recursion through call cycles.
func (l testParallelCheck) changesProcessState(
	body *ast.BlockStmt,
	funcs map[types.Object]*ast.FuncDecl,
	seen map[types.Object]struct{},
) bool {
	found := false

	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if found || !ok {
			return !found
		}

		if isPackageFuncCall(l.pkg.TypesInfo, call, testingImportPath, "Setenv") ||
			isPackageFuncCall(l.pkg.TypesInfo, call, testingImportPath, "Chdir") {
			found = true

			return false
		}

		fn, _, ok := calledFunc(l.pkg.TypesInfo, call)
		if _, visited := seen[fn]; ok && !visited && funcs[fn] != nil {
			seen[fn] = struct{}{}
			found = l.changesProcessState(funcs[fn].Body, funcs, seen)
		}

		return !found
	})

	return found
}

// checkSubtests reports table subtests of a parallel test that do not call
// t.Parallel(). Only t.Run calls in a range loop count: subtests outside a
// loop are often ordered steps. A subtest that writes a variable declared
// outside it shares state with the other cases, so it is not reported.
func (l testParallelCheck) checkSubtests(
	fn *ast.FuncDecl,
	param types.Object,
	walk parallelWalk,
) {
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		loop, ok := node.(*ast.RangeStmt)
		if !ok {
			return true
		}

		for _, stmt := range loop.Body.List {
			call, lit, sub := l.subtest(stmt, param)
			if lit == nil ||
				walk.calls(lit.Body, sub, make(map[*ast.FuncDecl]bool)) > 0 ||
				l.changesProcessState(lit.Body, walk.funcs, make(map[types.Object]struct{})) ||
				writesOuterVariable(l.pkg.TypesInfo, lit) {
				continue
			}

			l.report(call.Pos(), "test_not_parallel", fmt.Sprintf(
				`subtests of %q do not call t.Parallel(); add it as the first statement of the t.Run function`,
				fn.Name.Name,
			))
		}

		return true
	})
}

func (l testParallelCheck) subtest(
	stmt ast.Stmt,
	param types.Object,
) (*ast.CallExpr, *ast.FuncLit, types.Object) {
	info := l.pkg.TypesInfo

	call, ok := exprStmtCall(stmt)
	if !ok || len(call.Args) != 2 || !isPackageFuncCall(info, call, testingImportPath, "Run") {
		return nil, nil, nil
	}

	selector, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	lit, isLit := call.Args[1].(*ast.FuncLit)

	if !ok || !isLit || identObject(info, selector.X) != param ||
		len(lit.Type.Params.List) != 1 || len(lit.Type.Params.List[0].Names) != 1 {
		return nil, nil, nil
	}

	return call, lit, info.Defs[lit.Type.Params.List[0].Names[0]]
}

func writesOuterVariable(info *types.Info, lit *ast.FuncLit) bool {
	outer := func(expr ast.Expr) bool {
		obj := info.Uses[assignedRootIdent(expr)]

		return obj != nil && (obj.Pos() < lit.Pos() || obj.Pos() >= lit.End())
	}

	found := false

	ast.Inspect(lit.Body, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.AssignStmt:
			found = found || slices.ContainsFunc(stmt.Lhs, outer)
		case *ast.IncDecStmt:
			found = found || outer(stmt.X)
		}

		return !found
	})

	return found
}

// runnableTestPackage returns the testing package when go test runs fn as a
// test, or nil.
func runnableTestPackage(info *types.Info, fn *ast.FuncDecl) *types.Package {
	if fn.Body == nil || fn.Recv != nil || !astutil.TestName(fn.Name.Name, "Test") {
		return nil
	}

	obj, ok := info.Defs[fn.Name].(*types.Func)
	if !ok {
		return nil
	}

	sig, ok := obj.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 1 || sig.Results().Len() != 0 {
		return nil
	}

	ptr, ok := sig.Params().At(0).Type().(*types.Pointer)
	if !ok {
		return nil
	}

	// Only universe types lack a package, and none of them is named T.
	named, ok := ptr.Elem().(*types.Named)
	if !ok || named.Obj().Name() != "T" || named.Obj().Pkg().Path() != testingImportPath {
		return nil
	}

	return named.Obj().Pkg()
}

func assignedRootIdent(expr ast.Expr) *ast.Ident {
	for expr != nil {
		switch target := ast.Unparen(expr).(type) {
		case *ast.Ident:
			return target
		case *ast.SelectorExpr:
			expr = target.X
		case *ast.IndexExpr:
			expr = target.X
		case *ast.IndexListExpr:
			expr = target.X
		case *ast.StarExpr:
			expr = target.X
		default:
			return nil
		}
	}

	return nil
}
