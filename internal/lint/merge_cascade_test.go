package lint

import (
	"go/ast"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	deadcodecheck "github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

const (
	mergeKeep = "Keep"
	mergeDrop = "Drop"
)

// Supply the candidate explicitly so the impact can be checked independently
// of the size and similarity thresholds for recommending a consolidation.
func mergeImpacts(t *testing.T, dir string, limit int, pairs ...[2]string) []deadcodecheck.Merge {
	t.Helper()

	var (
		linters []*linter
		sources []*smellcheck.Package
	)

	decls := make(map[string]*ast.FuncDecl)

	for _, pkg := range loadPackagesForTest(t, dir) {
		l := newLinter(pkg, Options{repoDeadCode: true, MaxStates: limit})
		linters = append(linters, l)
		sources = append(sources, l.smellsPackage())

		for _, fn := range l.index.productionFuncs {
			decls[fn.Name.Name] = fn
		}
	}

	_, program := smellcheck.RunBehaviorRepo(sources, nil)
	report := new(observe.Report)
	_, simulate := repoDeadCodeIssues(repoDeclarations(linters), program, report)
	merges := make([]deadcodecheck.Merge, len(pairs))

	for i, pair := range pairs {
		keep, drop := decls[pair[0]], decls[pair[1]]
		if keep == nil || drop == nil {
			t.Fatalf("missing declaration for %v", pair)
		}

		merges[i] = deadcodecheck.Merge{Keep: keep, Drop: drop}
	}

	guards := simulate(merges)
	if len(guards) != len(report.Removals) {
		t.Fatalf("merge impacts leaked into guard edits: %+v", report.Removals)
	}

	return merges
}

func TestClosedWorldMergeCascade(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, "println(lib.Keep(), lib.Drop()); lib.Monitor()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Keep() int { println("use"); return 4 }
func Drop() int { return old() }
type record struct { value int }
func old() int {
 tested()
 check(false)
 return record{value:shared()}.value
}
func tested() { println("use") }
func shared() int { return 4 }
func check(enabled bool) bool { return mode(enabled) }
func mode(enabled bool) bool {
 if !enabled { return fallback() }
 return true
}
func fallback() bool { return false }
func relay(v bool) bool { return check(v) }
func Monitor() {
 shared()
 if !relay(true) { alarm() }
}
func alarm() { panic("failed") }
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func helper() { tested() }
func TestLegacy(t *testing.T) { helper() }
func TestRedirect(t *testing.T) { Drop() }
`)

	pair := [2]string{mergeKeep, mergeDrop}
	edits := mergeImpacts(t, dir, defaultMaxStates, pair, [2]string{mergeDrop, mergeKeep})

	root := edits[0].Impact
	if root == nil || root.Statements.Name != mergeDrop ||
		!slices.Equal(spanNames(root.Unused), []string{"record", "old"}) ||
		!slices.Equal(spanNames(root.TestOnly), []string{"tested"}) ||
		!slices.Equal(spanNames(root.Tests), []string{"TestLegacy"}) ||
		!slices.Equal(spanNames(root.TestHelpers), []string{"helper"}) {
		t.Fatalf("unexpected dependent declarations: %+v", root)
	}

	checkMergeConsequences(t, root)

	if reverse := edits[1].Impact; reverse == nil || reverse.Lines != 1 {
		t.Fatalf("independent reverse edit: %+v", reverse)
	}

	if partial := mergeImpacts(t, dir, 1, pair)[0].Impact; partial == nil || !partial.Truncated ||
		len(partial.Cascade) > 0 {
		t.Fatalf("bounded edit: %+v", partial)
	}
}

func checkMergeConsequences(t *testing.T, root *observe.Removal) {
	t.Helper()

	var changes []string
	for _, change := range root.Signatures {
		changes = append(
			changes,
			strings.TrimSpace(change.Function+" "+change.Kind+" "+change.Value),
		)
	}

	// Monitor's call is already known to succeed before the merge.
	// Its independent guard and alarm must stay out of this estimate.
	if !slices.Equal(changes, []string{
		"check fixed_parameter true", "check fixed_result true",
		"mode fixed_parameter true", "mode fixed_result true", "shared unused_result",
	}) || len(root.Cascade) != 1 || root.Truncated || root.Lines != 9 ||
		!slices.Equal(spanNames(root.Cascade[0].Unused), []string{"fallback"}) {
		t.Fatalf("lost calls should constrain surviving signatures and guards: %+v", root)
	}
}

func TestClosedWorldMergeRedirectsInputs(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Keep(true); println(lib.Drop(false))")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Keep(flag bool) bool { return forward(flag) }
func forward(flag bool) bool { return check(flag, true) }
func Drop(flag bool) bool { return check(flag, false) }
func check(flag, viaHelper bool) bool {
 if !viaHelper { return flag }
 return echo(flag)
}
func echo(flag bool) bool {
 if !flag { return fallback() }
 return true
}
func fallback() bool { return false }
`)

	root := mergeImpacts(t, dir, defaultMaxStates, [2]string{mergeKeep, mergeDrop})[0].Impact
	// Both values now pass through forward and echo. Only the route is
	// constant, even though echo always returned true before the redirect.
	if root == nil || root.Lines != 2 || len(root.Signatures) != 1 || len(root.Cascade) != 1 ||
		root.Signatures[0].Name != "viaHelper" || root.Signatures[0].Value != "true" {
		t.Fatalf("redirected false input still reaches check and its result is used: %+v", root)
	}
}

func TestClosedWorldMergeRequiresVisibleDirectCalls(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "cmd", "main.go"), `package main
import (
 lib "example.com/sample/lib"
 native "example.com/sample/core"
)
func main() {
 println(native.Keep(), lib.Drop(), lib.Local(), lib.Indirect(),lib.Run(),lib.Promoted())
}
`)
	writeFile(t, filepath.Join(dir, "core", "core.go"), `package core
func Keep() int { return 1 }
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Drop() int { return 1 }
func localDrop() int { return 1 }
func hidden() int { return 1 }
func sole() int { return 1 }
func wrapper() int { return sole() }
func Local() int {
 hidden := hidden()
 return hidden + localDrop() + wrapper() + indirect()
}
func indirect() int { return wrapper() }
func Indirect() int { f:=callback; return f() }
func callback() int { return 1 }
var dynamic func() int
func init(){dynamic=via}
func via() int {return localDrop()}
func Run() int {return dynamic()}
type Inner struct{}
func (Inner) invoke() int {return localDrop()}
type Outer struct{Inner}
func Promoted()int{return Outer{}.invoke()}
`)
	writeFile(
		t,
		filepath.Join(dir, "lib", "lib_test.go"),
		"package lib\nfunc(Outer) invoke()int{return 1}",
	)

	const (
		private = "hidden"
		sole    = "sole"
		local   = "localDrop"
	)

	edits := mergeImpacts(t, dir, defaultMaxStates,
		[2]string{mergeKeep, mergeDrop}, [2]string{sole, "wrapper"},
		[2]string{mergeKeep, local}, [2]string{private, local},
		[2]string{private, mergeDrop}, [2]string{private, "callback"},
		[2]string{"wrapper", sole}, [2]string{"indirect", sole},
		[2]string{"Run", local}, [2]string{"Promoted", local}, [2]string{mergeKeep, "Promoted"})
	if edits[0].Impact == nil {
		t.Fatal("the caller already imports the target package with a local name")
	}

	if impact := edits[1].Impact; impact == nil || impact.Lines != 1 {
		t.Fatalf("the survivor stays live after its only caller is removed: %+v", impact)
	}

	for _, edit := range edits[2:] {
		if edit.Impact != nil {
			t.Errorf("unavailable target or indirect use of %s: %+v", edit.Drop.Name, edit.Impact)
		}
	}
}

func TestPrivateMergeUsesExistingDependency(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "println(lib.Pair(17))")
	writeFile(t, filepath.Join(dir, "price", "cost.go"), `package price
func cost(n int) int {
 if n<0{return 0}
 return (n*9+5)/10
}
func Total(n int)int{return cost(n)+1}
`)
	writeFile(
		t,
		filepath.Join(dir, "lib", "other.go"),
		"package lib\nimport p `example.com/sample/price`\nfunc Pair(n int) int{return p.Total(n)+use(n)}\n",
	)
	path := filepath.Join(dir, "lib", "use.go")

	const src = `package lib
import ("fmt")
func amount(x int)int{
 if x<0{return 0}
 return (x*9+5)/10
}
func use(n int)int{
 fmt.Println(n)
 previous:=amount(n+1)
 return amount(n)+previous
}
`
	writeFile(t, path, src)

	find := func() observe.Consolidation {
		t.Helper()
		out := algorithmFindings(t, dir)

		c, ok := out["amount/cost"]
		if !ok {
			t.Fatalf("missing match: %+v", out)
		}

		return c
	}

	c := find()
	if c.Implementation == nil {
		t.Fatalf("missing edit: %+v", c)
	}

	code := proposedCode(c.Implementation)
	if strings.Count(code, `"example.com/sample/price"`) != 1 ||
		strings.Count(code, "price.Cost") != 2 ||
		c.Implementation.Delta.Functions != -1 ||
		len(c.Implementation.Delta.Introduced) != 1 {
		t.Fatalf("unexpected edit: %+v", c.Implementation)
	}
	// A local value with the same method signature can make a wrong
	// qualification compile. The original bindings must rule it out.
	writeFile(
		t,
		path,
		strings.Replace(
			src,
			"return amount(n)",
			`price:=struct{Cost func(int)int}{func(int)int{return 0}}
 println(price.Cost(n))
 return amount(n)`,
			1,
		),
	)

	if v := find(); v.Implementation != nil {
		t.Fatalf("shadowed target: %+v", v.Implementation)
	}
}

func TestClosedWorldMergeRejectsJointRecursion(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "println(lib.Add(1),lib.First(1),lib.Other(1),lib.Last(1))")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Add(n int) int { return Last(n)+1 }
func First(n int) int { return n+1 }
func Other(n int) int { return First(n)-1 }
func Last(n int) int { return n }`)

	edits := mergeImpacts(
		t,
		dir,
		defaultMaxStates,
		[2]string{"Add", "First"},
		[2]string{"Other", "Last"},
	)
	if edits[0].Impact == nil || edits[1].Impact == nil || deadcodecheck.Independent(edits) {
		t.Fatal("only the combined redirects should fail")
	}
}

func TestMovedFilterUsesCommonTypeOwner(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import (
 "example.com/sample/a"
 "example.com/sample/b"
 "example.com/sample/model"
)
func main(){
 xs:=[]model.Number{0,3,-1}
 println(len(a.Run(xs)),len(b.Filter(xs)),b.Code)
}
`)
	modelPath := filepath.Join(dir, "model", "model.go")

	const model = `package model
import "slices"
type Number int
var _ = slices.Sort[[]int]
`
	writeFile(t, modelPath, model)
	writeFile(
		t,
		filepath.Join(dir, "model", "number.go"),
		"package model\nfunc(n Number) Value() int { return int(n) }\n",
	)
	writeFile(t, filepath.Join(dir, "a", "a.go"), `package a
import "example.com/sample/model"
import "slices"
var _ = slices.Sort[[]int]
func Run(in []model.Number) []model.Number { return local(in) }
func local(in []model.Number) []model.Number {
 out:=make([]model.Number,0,len(in))
 for _,v:=range in {
  if v>0 { out=append(out,v) }
 }
 slices.Sort(out)
 return out
}
`)
	writeFile(t, filepath.Join(dir, "b", "b.go"), `package b
import "example.com/sample/model"
import "slices"
var _ = slices.Sort[[]int]
const Code model.Number = 4
func positive(n model.Number) bool {return n>0}
func Filter(in []model.Number) []model.Number {
 out:=make([]model.Number,0,len(in))
 for i:=range in {
  if !positive(in[i]) { continue }
  out=append(out,in[i])
 }
 slices.Sort(out)
 return out
}
`)
	writeFile(t, filepath.Join(dir, "b", "external_test.go"), `package b_test
import (
 "testing"
 "example.com/sample/b"
 "example.com/sample/model"
)
func TestFilter(t *testing.T){
 if len(b.Filter([]model.Number{b.Code}))!=1{t.Error("count")}
}
`)

	pair := "local/Filter"

	result := algorithmFindings(t, dir)[pair]
	if result.Implementation == nil || result.NetLines <= 0 {
		t.Fatalf("no edit in the shared owner: %+v", result)
	}

	var moved, external string

	for _, e := range result.Implementation.Edits {
		switch {
		case strings.Contains(e.Start, "number.go:"):
			moved += e.Text
		case strings.Contains(e.Start, "external_test.go:"):
			external += e.Text
		}
	}

	if !strings.Contains(moved, "func Filter(in []Number)") ||
		!strings.Contains(moved, "func positive(") ||
		!strings.Contains(moved, `import "slices"`) ||
		external != "model.Filter" {
		t.Fatalf("missing declaration or test: %+v", result.Implementation.Edits)
	}

	writeFile(t, modelPath, model+"func positive(n Number)bool{return n<0}\n")

	if collision := algorithmFindings(t, dir)[pair]; collision.Implementation != nil ||
		collision.Impact != nil {
		t.Fatalf("cannot move across a conflicting predicate: %+v", collision)
	}
}
