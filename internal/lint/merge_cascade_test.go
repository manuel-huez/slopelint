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
	_, simulate := repoDeadCodeIssues(linters, program, report)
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
 println(native.Keep(), lib.Drop(), lib.Local(), lib.Indirect())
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
 return hidden + localDrop() + wrapper()
}
func Indirect() int { f:=callback; return f() }
func callback() int { return 1 }
`)

	const private = "hidden"

	edits := mergeImpacts(t, dir, defaultMaxStates,
		[2]string{mergeKeep, mergeDrop}, [2]string{"sole", "wrapper"},
		[2]string{mergeKeep, "localDrop"}, [2]string{private, "localDrop"},
		[2]string{private, mergeDrop}, [2]string{private, "callback"})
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
