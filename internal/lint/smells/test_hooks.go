package smells

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

type functionVarDecl struct {
	name string
	pos  token.Pos
}

// testSupportCheck reports test code that stubs package function variables,
// panics after a fatal call, sleeps, or shares helpers without a test_support
// filename.
type testSupportCheck struct {
	ruleEnv
}

func (l testSupportCheck) checkGlobalFuncStubs() {
	functionVars := l.productionFunctionVars()
	if len(functionVars) == 0 {
		return
	}

	for obj, assignPos := range l.testAssignedFunctionVars(functionVars) {
		decl := functionVars[obj]

		l.report(
			decl.pos,
			"test_global_func_stub",
			fmt.Sprintf(
				`package-level function variable %q is reassigned in tests at %s`,
				decl.name,
				l.positionText(assignPos),
			),
		)
	}
}

func (l testSupportCheck) productionFunctionVars() map[types.Object]functionVarDecl {
	out := make(map[types.Object]functionVarDecl)

	for _, decl := range l.pkg.ProductionDecls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}

		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}

			for _, name := range valueSpec.Names {
				if ast.IsExported(name.Name) {
					continue
				}

				obj, ok := l.pkg.TypesInfo.Defs[name].(*types.Var)
				if !ok || !typeIsFunctionSignature(obj.Type()) {
					continue
				}

				out[obj] = functionVarDecl{name: name.Name, pos: name.Pos()}
			}
		}
	}

	return out
}

func (l testSupportCheck) testAssignedFunctionVars(
	functionVars map[types.Object]functionVarDecl,
) map[types.Object]token.Pos {
	out := make(map[types.Object]token.Pos)

	for _, file := range l.pkg.Files {
		if !l.fileIsTest(file) {
			continue
		}

		ast.Inspect(file, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || assign.Tok != token.ASSIGN {
				return true
			}

			for _, lhs := range assign.Lhs {
				ident, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}

				obj := l.pkg.TypesInfo.ObjectOf(ident)
				if _, ok := functionVars[obj]; !ok {
					continue
				}

				if _, seen := out[obj]; !seen {
					out[obj] = ident.Pos()
				}
			}

			return true
		})
	}

	return out
}

func (l testSupportCheck) checkFatalPanics() {
	for _, file := range l.pkg.TestFiles {
		ast.Inspect(file, func(node ast.Node) bool {
			block, ok := node.(*ast.BlockStmt)
			if !ok {
				return true
			}

			for index := 1; index < len(block.List); index++ {
				fatal := testingMethodStmt(l.pkg.TypesInfo, block.List[index-1])
				if fatal != "Fatal" && fatal != "Fatalf" {
					continue
				}

				panicCall, ok := exprStmtCall(block.List[index])
				if !ok || !isBuiltinCall(l.pkg.TypesInfo, panicCall, panicText) {
					continue
				}

				l.report(
					panicCall.Pos(),
					"test_fatal_panic",
					`panic after testing fatal call is unreachable test ceremony`,
				)
			}

			return true
		})
	}
}

func testingMethodStmt(info *types.Info, stmt ast.Stmt) string {
	call, ok := exprStmtCall(stmt)
	if !ok {
		return ""
	}

	fn, _, ok := calledFunc(info, call)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != testingImportPath {
		return ""
	}

	return fn.Name()
}

func exprStmtCall(stmt ast.Stmt) (*ast.CallExpr, bool) {
	exprStmt, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, false
	}

	call, ok := ast.Unparen(exprStmt.X).(*ast.CallExpr)

	return call, ok
}

func (l testSupportCheck) checkSleeps() {
	for _, file := range l.pkg.TestFiles {
		// Inside a synctest bubble time.Sleep advances the fake clock, also in
		// helpers the bubble calls, so files that use synctest are not judged.
		if slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
			return spec.Path.Value == `"testing/synctest"`
		}) {
			continue
		}

		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if ok && isPackageFuncCall(l.pkg.TypesInfo, call, "time", "Sleep") {
				l.report(
					call.Pos(),
					"test_sleep",
					`time.Sleep in test code`,
				)
			}

			return true
		})
	}
}

const (
	tableTestCaseLimit       = 10
	repeatedFixtureMinLength = 16
	// RepeatedTestFixture is the kind of a fixture literal written three times;
	// code review drops test group findings over the same tests.
	RepeatedTestFixture = "repeated_test_fixture"
)

type tableTestCheck struct {
	ruleEnv
}

func (l tableTestCheck) checkUnnamedLargeTables() {
	for _, file := range l.pkg.Files {
		if !l.fileIsTest(file) {
			continue
		}

		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && !isTestEntryFunc(fn) {
				// A helper's table is fixture data, not scenarios to name.
				continue
			}

			l.reportUnnamedLargeTables(decl)
		}
	}
}

func isTestEntryFunc(fn *ast.FuncDecl) bool {
	name := fn.Name.Name

	return fn.Recv == nil && (astutil.TestName(name, "Test") ||
		astutil.TestName(name, "Benchmark") || astutil.TestName(name, "Fuzz"))
}

func (l tableTestCheck) reportUnnamedLargeTables(decl ast.Decl) {
	ast.Inspect(decl, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}

		structType, ok := anonymousStructSliceType(lit.Type)
		if !ok || len(lit.Elts) <= tableTestCaseLimit ||
			structTypeHasCaseNameField(structType) {
			return true
		}

		l.report(
			lit.Pos(),
			"table_test_grouping",
			fmt.Sprintf(
				"table test has %d cases without name/desc field",
				len(lit.Elts),
			),
		)

		return true
	})
}

func anonymousStructSliceType(expr ast.Expr) (*ast.StructType, bool) {
	arrayType, ok := expr.(*ast.ArrayType)
	if !ok {
		return nil, false
	}

	structType, ok := arrayType.Elt.(*ast.StructType)

	return structType, ok
}

func structTypeHasCaseNameField(structType *ast.StructType) bool {
	for _, field := range structType.Fields.List {
		for _, name := range field.Names {
			if caseNameField(name.Name) {
				return true
			}
		}
	}

	return false
}

func caseNameField(name string) bool {
	switch strings.ToLower(name) {
	case "name", "desc", "description":
		return true
	default:
		return false
	}
}

func (l tableTestCheck) checkRepeatedFixtures() {
	const reportCount = 3

	counts := make(map[string]int)

	for _, file := range l.pkg.TestFiles {
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 3 || !isTestFixtureWriteCall(l.pkg.TypesInfo, call) {
				return true
			}

			value, ok := l.pkg.TypesInfo.Types[call.Args[2]]
			if !ok || value.Value == nil || value.Value.Kind() != constant.String {
				return true
			}

			contents := constant.StringVal(value.Value)
			if len(contents) < repeatedFixtureMinLength {
				return true
			}

			counts[contents]++
			if counts[contents] == reportCount {
				l.report(
					call.Args[2].Pos(),
					RepeatedTestFixture,
					fmt.Sprintf(
						"test fixture content is repeated %d times",
						reportCount,
					),
				)
			}

			return true
		})
	}
}

func isTestFixtureWriteCall(info *types.Info, call *ast.CallExpr) bool {
	ident, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || ident.Name != "writeFile" {
		return false
	}

	_, ok = info.ObjectOf(ident).(*types.Func)

	return ok
}
