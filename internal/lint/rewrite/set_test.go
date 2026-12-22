package rewrite

import (
	"go/ast"
	"go/types"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// Exercise the type checker even on small fixtures with no net reduction.
func checkEdits(
	pkgs []Package,
	edits map[*types.Package][]Edit,
	imp types.Importer,
) ([]*Package, *observe.Implementation, error) {
	p := Proposal{Packages: pkgs, Edits: edits}

	syntax, change, err := p.measure()
	if err != nil {
		return nil, nil, err
	}

	packages, err := checkSet(pkgs, syntax, imp)

	return packages, change, err
}

func TestJointRemovalPreservesDependencyInitialization(t *testing.T) {
	t.Parallel()
	dep := loadPackage(
		t,
		"dep",
		nil,
		[]sourceFile{{"dep.go", "package dep\nfunc init(){ println(1) }"}},
	)

	const source = "package user\nimport _ \"dep\"\n"

	p := loadPackage(
		t,
		"user",
		imports{"dep": dep.TypesPkg},
		[]sourceFile{{"a.go", source}, {"b.go", source}, {"c_test.go", source}},
	)

	var edits []Edit

	for _, f := range p.Files[:2] {
		importDecl := f.Decls[0]

		edit := Edit{Start: importDecl.Pos(), End: importDecl.End()}
		if _, err := p.check([]Edit{edit}); err != nil {
			t.Fatal(err)
		}

		edits = append(edits, edit)
	}

	if _, err := p.check(edits); err == nil {
		t.Fatal("the test import cannot preserve production initialization")
	}
}

func TestCheckSetMovesDeclarationAcrossDiamond(t *testing.T) {
	t.Parallel()

	const basePath = "base"

	// Each package loads export data separately from the checked source.
	files := []sourceFile{
		{"base.go", "package base\ntype Value int\n"},
		{"base_test.go", "package base\nfunc ForTest(v Value) Value { return v }\n"},
	}
	base := loadPackage(t, basePath, nil, files)
	deps := imports{basePath: loadPackage(t, basePath, nil, files).TypesPkg}
	owner := loadPackage(t, "owner", deps, []sourceFile{{"owner.go", `package owner
import "base"
func Absolute(v base.Value) base.Value {
	if v < 0 {
		return -v
	}
	return v
}
func Use(v base.Value) base.Value { return Absolute(v) }
`}})
	pass := []sourceFile{{"side.go", `package side
import "base"
func Pass(v base.Value) base.Value { return v }
`}}
	side := loadPackage(t, "side", deps, pass)
	deps["owner"], deps["side"] = owner.TypesPkg, side.TypesPkg
	consumer := loadPackage(t, "consumer", deps, []sourceFile{{"consumer.go", `package consumer
import ("base"; "owner"; "side")
func Forward(v base.Value) base.Value { return side.Pass(owner.Use(v)) }
`}})
	deps["consumer"] = consumer.TypesPkg
	external := loadPackage(
		t,
		"base_test",
		deps,
		[]sourceFile{{"external_test.go", `package base_test
import ("base"; "consumer")
func Check(v base.Value) base.Value { return base.ForTest(consumer.Forward(v)) }
`}},
	)
	caller := loadPackage(t, "owner_test", deps, []sourceFile{{"caller_test.go", `package owner_test
import ("base"; "owner")
func Check(v base.Value) base.Value { return owner.Absolute(owner.Use(v)) }
`}})
	pkgs := []Package{caller, consumer, side, external, owner, base}
	old := owner.Files[0].Decls[1]
	body := owner.Files[0].Decls[2].(*ast.FuncDecl).Body
	end := base.Files[0].End()

	// Changing only owner still affects base_test through consumer. The
	// ordinary exports of base and side omit the augmented base.Value.
	exports := imports{basePath: loadPackage(t, basePath, nil, files[:1]).TypesPkg}
	exports["side"] = loadPackage(t, "side", exports, pass).TypesPkg

	ownerOnly := map[*types.Package][]Edit{
		owner.TypesPkg: {{body.Pos(), body.End(), "{ return v }"}},
	}
	if _, _, err := checkEdits(pkgs, ownerOnly, exports); err != nil {
		t.Fatal(err)
	}

	edits := map[*types.Package][]Edit{
		base.TypesPkg: {{end, end, `
func Absolute(v Value) Value {
	if v < 0 {
		return -v
	}
	return v
}`}},
		owner.TypesPkg: {
			{old.Pos(), old.End(), ""},
			{body.Pos(), body.End(), "{ return base.Absolute(v) }"},
		},
	}

	if _, _, err := checkEdits(pkgs, edits, nil); err == nil {
		t.Fatal("accepted a stale caller in an external test package")
	}

	test := caller.Files[0].Decls[1].(*ast.FuncDecl).Body
	edits[caller.TypesPkg] = []Edit{
		{test.Pos(), test.End(), "{ return base.Absolute(owner.Use(v)) }"},
	}

	results, change, err := checkEdits(pkgs, edits, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkMovedDeclaration(t, results)

	totals := [4]int{change.BeforeLines, change.AfterLines, change.Before, change.After}
	if totals != [4]int{11, 11, 1, 1} {
		t.Fatalf("moving a function should save no production lines or decisions: %v", totals)
	}

	edits[owner.TypesPkg][1].Text = "{ return base.ForTest(v) }"
	if _, _, err := checkEdits(pkgs, edits, nil); err == nil {
		t.Fatal("production code gained access to an in-package test declaration")
	}
}

func checkMovedDeclaration(t *testing.T, results []*Package) {
	t.Helper()

	if len(results) != 3 {
		t.Fatalf("got %d results for three edited targets", len(results))
	}

	paths := [3]string{
		results[0].TypesPkg.Path(),
		results[1].TypesPkg.Path(),
		results[2].TypesPkg.Path(),
	}
	if paths != [3]string{"base", "owner", "owner_test"} {
		t.Fatalf("wrong edited targets or order: %v", paths)
	}

	if results[0].TypesPkg.Scope().Lookup("Absolute") == nil ||
		results[1].TypesPkg.Scope().Lookup("Absolute") != nil {
		t.Fatal("edited package scopes do not reflect the move")
	}
}

func TestCheckSetUsesSharedExportData(t *testing.T) {
	t.Parallel()

	// Each compilation starts with a distinct object for the same external type.
	clock := []sourceFile{{"clock.go", "package clock\ntype Time struct{ Hour int }\n"}}
	first := imports{"clock": loadPackage(t, "clock", nil, clock).TypesPkg}
	second := imports{"clock": loadPackage(t, "clock", nil, clock).TypesPkg}
	calendar := []sourceFile{{"calendar.go", `package calendar
import "clock"
type Value = clock.Time
`}}
	first["calendar"] = loadPackage(t, "calendar", first, calendar).TypesPkg
	second["calendar"] = loadPackage(t, "calendar", second, calendar).TypesPkg
	shift := []sourceFile{{"shift.go", `package shift
import "clock"
func Start(v clock.Time) clock.Time { return v }
`}}
	provider := loadPackage(t, "shift", first, shift)
	second["shift"] = loadPackage(t, "shift", second, shift).TypesPkg
	conversion := []sourceFile{{"convert.go", `package convert
import ("calendar"; "clock")
func Date(v calendar.Value) clock.Time { return v }
`}}
	convert := loadPackage(t, "convert", second, conversion)
	first["convert"] = loadPackage(t, "convert", first, conversion).TypesPkg
	second["convert"] = convert.TypesPkg
	caller := loadPackage(t, "use", second, []sourceFile{{"use.go", `package use
import ("clock"; "convert"; "shift")
func Today(v clock.Time) clock.Time { return convert.Date(shift.Start(v)) }
`}})
	pkgs := []Package{caller, convert, provider}
	fn := provider.Files[0].Decls[1].(*ast.FuncDecl)
	edits := map[*types.Package][]Edit{
		provider.TypesPkg: {{fn.Body.Pos(), fn.Body.End(), "{ v.Hour++; return v }"}},
	}

	if _, _, err := checkEdits(pkgs, edits, first); err != nil {
		t.Fatal(err)
	}

	edits[provider.TypesPkg] = []Edit{{fn.Type.Results.Pos(), fn.End(), "int { return v.Hour }"}}
	if _, _, err := checkEdits(pkgs, edits, first); err == nil {
		t.Fatal("accepted a changed return type incompatible with an unchanged caller")
	}
}
