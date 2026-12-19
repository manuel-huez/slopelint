package flow

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

func TestStateDedupePreservesFirstSeenOrder(t *testing.T) {
	t.Parallel()

	const (
		firstKey  = "first"
		secondKey = "second"
	)

	first := newState()
	first.facts[firstKey] = fact{not: map[Scalar]evidence{nilScalar: {text: firstKey}}}
	second := newState()
	second.facts[secondKey] = fact{not: map[Scalar]evidence{nilScalar: {text: secondKey}}}
	repeated := newState()
	repeated.facts[firstKey] = fact{not: map[Scalar]evidence{nilScalar: {text: "later"}}}

	const budget stateBudget = 2

	states := budget.normalize([]state{first, second, repeated})
	if len(states) != 2 || states[0].facts[firstKey].not[nilScalar].text != firstKey ||
		!states[1].same(second) {
		t.Fatalf("first evidence or order lost: %v", states)
	}
}

func TestRangeLoopTracksLocalHelperClosureWrites(t *testing.T) {
	t.Parallel()

	const src = `package sample

func f(values []int) {
	var (
		firstErr error
		run      func(func())
	)

	fail := func(err error) {
		if err == nil { return }
		run(func() {
			firstErr = err
		})
	}

	for _, value := range values {
		if value > 0 {
			fail(nil)
		}
	}

	_ = firstErr
}
`

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse sample: %v", err)
	}

	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}

	cfg := types.Config{Importer: importer.Default()}
	if _, err := cfg.Check("sample", fset, []*ast.File{file}, info); err != nil {
		t.Fatalf("typecheck sample: %v", err)
	}

	rangeStmt := firstRangeStmt([]*ast.File{file})
	if rangeStmt == nil {
		t.Fatal("expected range loop")
	}

	firstErrObj := namedObject([]*ast.File{file}, info, "firstErr")
	if firstErrObj == nil {
		t.Fatal("expected firstErr object")
	}

	q := &exprQuery{
		info:          info,
		localFuncLits: collectLocalFuncLits([]*ast.File{file}, info),
	}

	invalidations := loopInvalidations(q, rangeStmt.Body.List, nil)
	if !invalidations.out[symbolForObject(firstErrObj).key] {
		t.Fatalf(
			"expected local helper closure write to invalidate firstErr, got %#v",
			invalidations,
		)
	}
}

func TestStateJoinKeepsDistinctAliasesAndBindings(t *testing.T) {
	t.Parallel()

	empty := newState()
	withBinding := newState()
	withBinding.bindings["pkg:ok:3"] = resultBinding{roots: []string{"pkg:req:4"}}
	both := linkAlias(withBinding, "pkg:a:1", "pkg:b:2")
	inputs := []state{both, withBinding, empty}

	const budget stateBudget = 3
	if states := budget.normalize(inputs); len(states) != len(inputs) {
		t.Fatalf("distinct states merged: %v", states)
	}

	merged := (budget - 1).normalize(inputs)
	if len(merged) != 1 || !merged[0].same(empty) {
		t.Fatalf("budget retained a one-path fact: %v", merged)
	}

	after := merged[0].clone()

	after.bindings["pkg:ok:3"] = withBinding.bindings["pkg:ok:3"]
	if !after.same(withBinding) || !merged[0].same(empty) {
		t.Fatal("assignment after a join affected the previous state")
	}
}

func firstRangeStmt(files []*ast.File) *ast.RangeStmt {
	var out *ast.RangeStmt

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if out != nil {
				return false
			}

			stmt, ok := n.(*ast.RangeStmt)
			if !ok {
				return true
			}

			out = stmt

			return false
		})
	}

	return out
}

func namedObject(files []*ast.File, info *types.Info, name string) *types.Var {
	for _, file := range files {
		var out *types.Var

		ast.Inspect(file, func(n ast.Node) bool {
			if out != nil {
				return false
			}

			ident, ok := n.(*ast.Ident)
			if !ok || ident.Name != name {
				return true
			}

			obj, ok := info.ObjectOf(ident).(*types.Var)
			if !ok || obj == nil {
				return true
			}

			out = obj

			return false
		})

		if out != nil {
			return out
		}
	}

	return nil
}
