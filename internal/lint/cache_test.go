package lint

import (
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
	"golang.org/x/tools/go/analysis"
)

const analysisCacheDiagnosticSource = `package sample

func f(s string) {
	if s == "" { return }
	if s == "" { println("bad") }
}
`

func writeAnalysisCacheDiagnosticFile(t *testing.T, path string) {
	t.Helper()

	writeFile(t, path, analysisCacheDiagnosticSource)
}

const sampleImportPath = "example.com/sample"

func TestAnalysisCacheRootIncludesSchema(t *testing.T) {
	t.Parallel()

	root, err := analysisCacheRoot(t.TempDir())
	if err != nil {
		t.Fatalf("analysisCacheRoot: %v", err)
	}

	if !strings.HasSuffix(root, "analysis-v14") {
		t.Fatalf("analysis cache root = %q, want schema 14 suffix", root)
	}
}

func TestRunAnalysisCacheInvalidatesAcrossBuilds(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeAnalysisCacheDiagnosticFile(t, filepath.Join(tmp, "sample.go"))
	pkg := loadOnePackageForTest(t, tmp)
	cacheDir := t.TempDir()

	run := func(buildID string, wantHits ...string) (string, map[string]*callSummaryFact) {
		t.Helper()

		pass, state := newAnalysisTestPass(pkg, nil)

		var hits []string

		issues, err := RunAnalysis(pass, Options{
			CacheEnabled: true,
			cacheDir:     cacheDir,
			cacheBuildID: buildID,
			CacheHitHook: func(name string) { hits = append(hits, name) },
		})
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(hits, wantHits) {
			t.Fatalf("build %q hit %v, want %v", buildID, hits, wantHits)
		}

		return issuesDigest(pkg.FSet, issues), state.exported
	}

	first, facts := run("")
	if first == "" || len(facts) == 0 {
		t.Fatalf("expected diagnostics and exported facts, got %q and %v", first, facts)
	}

	cached, replayed := run("", pkg.ImportPath)
	if cached != first || !reflect.DeepEqual(replayed, facts) {
		t.Fatalf("cache replay changed issues or exported facts: %q, %+v", cached, replayed)
	}

	if fresh, _ := run("next-build"); fresh != first {
		t.Fatalf("recalculation changed diagnostics: %q, want %q", fresh, first)
	}
}

func TestLintRepositoryCacheInvalidatesAcrossBuilds(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeAnalysisCacheDiagnosticFile(t, filepath.Join(tmp, "sample.go"))
	cacheDir := t.TempDir()

	run := func(buildID string, wantHits ...string) string {
		t.Helper()

		var hits []string

		issues := lintInDirWithOptions(t, tmp, Options{
			CacheEnabled: true,
			cacheDir:     cacheDir,
			cacheBuildID: buildID,
			CacheHitHook: func(name string) { hits = append(hits, name) },
		})
		if !slices.Equal(hits, wantHits) {
			t.Fatalf("build %q hit %v, want %v", buildID, hits, wantHits)
		}

		if len(issues) == 0 ||
			!strings.HasPrefix(
				FormatIssuePosition(issues[0]),
				filepath.Join(tmp, "sample.go")+":",
			) {
			t.Fatalf("missing source position for build %q: %v", buildID, issues)
		}

		return joinMessages(issues)
	}

	first := run("")
	if !strings.Contains(first, `condition "s == \"\"" is always false here`) {
		t.Fatalf("missing diagnostic: %s", first)
	}

	// A full cache hit must skip the maintenance sweep.
	marker := filepath.Join(cacheDir, cachePruneMarkerName)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	if replay := run("", repoAnalysisCacheHitName); replay != first {
		t.Fatalf("cached diagnostics changed: %s", replay)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hot cache hit ran maintenance: %v", err)
	}

	if run("next-build") != first || run("next-build", repoAnalysisCacheHitName) != first {
		t.Fatal("new build changed diagnostics")
	}
}

func TestLintRepositoryCacheSharesLinkedWorktree(t *testing.T) {
	t.Parallel()

	primary := newTestModule(t)
	cacheDir := t.TempDir()
	writeAnalysisCacheDiagnosticFile(t, filepath.Join(primary, "sample.go"))
	initTestGitRepository(t, primary)

	opts := Options{MaxStates: 32, CacheEnabled: true, cacheDir: cacheDir}
	first := lintInDirWithOptions(t, primary, opts)
	linked := addTestGitWorktree(t, primary)

	var hits []string

	opts.CacheHitHook = func(name string) { hits = append(hits, name) }

	second := lintInDirWithOptions(t, linked, opts)
	if !slices.Equal(hits, []string{repoAnalysisCacheHitName}) {
		t.Fatalf("linked worktree cache hits = %v, want repo", hits)
	}

	if joinMessages(second) != joinMessages(first) {
		t.Fatalf("linked worktree diagnostics changed")
	}

	linkedPrefix := linked + string(filepath.Separator)
	if got := FormatIssuePosition(second[0]); !strings.HasPrefix(got, linkedPrefix) {
		t.Fatalf("linked diagnostic path = %q, want prefix %q", got, linked)
	}
}

func TestStandalonePackageCacheSurvivesSourceRename(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	original := filepath.Join(tmp, "original.go")
	renamed := filepath.Join(tmp, "renamed.go")

	writeAnalysisCacheDiagnosticFile(t, original)

	opts := Options{MaxStates: 32, CacheEnabled: true, cacheDir: cacheDir}

	first := lintInDirWithOptions(t, tmp, opts)
	if err := os.Rename(original, renamed); err != nil {
		t.Fatalf("rename source: %v", err)
	}

	var hits []string

	opts.CacheHitHook = func(importPath string) { hits = append(hits, importPath) }
	second := lintInDirWithOptions(t, tmp, opts)

	if !slices.Equal(hits, []string{sampleImportPath}) {
		t.Fatalf("renamed package cache hits = %v", hits)
	}

	if joinMessages(second) != joinMessages(first) {
		t.Fatalf("renamed source diagnostics changed")
	}

	if got := FormatIssuePosition(second[0]); !strings.HasPrefix(got, renamed+":") {
		t.Fatalf("renamed diagnostic path = %q, want %q", got, renamed)
	}
}

func TestLintRepositoryCacheTracksDependencies(t *testing.T) {
	t.Parallel()

	const usePackagePattern = "./use"

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeFile(t, filepath.Join(tmp, "dep", "dep.go"), `package dep

type Item struct { Name string }
`)
	writeFile(t, filepath.Join(tmp, "use", "use.go"), `package use

import "example.com/sample/dep"

func Name(item dep.Item) string { return item.Name }
`)

	opts := Options{MaxStates: 32, CacheEnabled: true, cacheDir: cacheDir}
	if _, err := LintRepository(
		t.Context(),
		[]string{usePackagePattern},
		tmp,
		opts,
		nil,
	); err != nil {
		t.Fatalf("first repo lint: %v", err)
	}

	var hits []string

	opts.CacheHitHook = func(name string) { hits = append(hits, name) }
	if _, err := LintRepository(
		t.Context(),
		[]string{usePackagePattern},
		tmp,
		opts,
		nil,
	); err != nil {
		t.Fatalf("cached repo lint: %v", err)
	}

	if len(hits) != 1 || hits[0] != repoAnalysisCacheHitName {
		t.Fatalf("unchanged dependency cache hits = %v, want repo", hits)
	}

	writeFile(t, filepath.Join(tmp, "dep", "dep.go"), `package dep

type Item struct {
	Name string
	Age int
}
`)

	hits = nil

	if _, err := LintRepository(
		t.Context(),
		[]string{usePackagePattern},
		tmp,
		opts,
		nil,
	); err != nil {
		t.Fatalf("dependency-changed repo lint: %v", err)
	}

	if len(hits) != 0 {
		t.Fatalf("dependency export change cache hits = %v, want none", hits)
	}
}

func TestStandalonePackageCacheRecomputesOnlyAffectedPackages(t *testing.T) {
	t.Parallel()

	const otherPkg = "example.com/sample/other"

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	depPath := filepath.Join(tmp, "dep", "dep.go")

	// Cross-package behavior findings come from the repo-wide pass, so the
	// final revert proves that pass replays instead of rerunning.
	clone := `

func Labels(values []string, prefix string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if !strings.HasPrefix(value, prefix) {
			value = prefix + value
		}
		out = append(out, strings.ToLower(value))
	}
	return out
}
`
	original := `package dep

type Value struct { Name string }

func Present(value *Value) bool { return value != nil }
`
	writeFile(t, depPath, original)
	// Exceed the small refresh limit so the cold scan must distinguish
	// dep from the test variant that exports TestName.
	writeFile(t, filepath.Join(tmp, "dep", "export_test.go"), `package dep

import (
	_ "bytes"
	_ "fmt"
	_ "io"
	_ "sort"
	_ "unicode"
)

const TestName = "name"
`)
	writeFile(t, filepath.Join(tmp, "dep", "dep_test.go"), `package dep_test

import (
	"testing"
	"time"

	"example.com/sample/dep"
)

func TestPresent(t *testing.T) {
	time.Sleep(time.Millisecond)
	if !dep.Present(&dep.Value{Name: dep.TestName}) {
		t.Fatal("value is missing")
	}
}
`)
	writeFile(t, filepath.Join(tmp, "use", "use.go"), `package use

import (
	"strings"

	"example.com/sample/dep"
)

func Name(value *dep.Value) string {
	if !dep.Present(value) { return "" }
	if value == nil { return "" }
	return value.Name
}
`+clone)
	writeFile(t, filepath.Join(tmp, "other", "other.go"), `package other

import "strings"

func Value() int { return 1 }
`+clone)

	opts := Options{MaxStates: 32, CacheEnabled: true, cacheDir: cacheDir}

	first := lintInDirWithOptions(t, tmp, opts)

	if !strings.Contains(joinMessages(first), `function "Labels" has same supported behavior`) {
		t.Fatalf("first repo lint lacks cross-package behavior clone:\n%s", joinMessages(first))
	}

	sleeps := issueRelativePaths(t, tmp, first, "test_sleep")
	if !slices.Equal(sleeps, []string{"dep/dep_test.go"}) {
		t.Fatalf("external test package sleep findings = %v", sleeps)
	}

	writeFile(t, depPath, `// Package dep owns shared value guards.
package dep

type Value struct { Name string }

func Present(value *Value) bool { return value != nil }
`)

	var (
		hits    []string
		hitsMux sync.Mutex
	)

	// Packages in one dependency level replay in parallel.
	opts.CacheHitHook = func(importPath string) {
		hitsMux.Lock()
		defer hitsMux.Unlock()

		hits = append(hits, importPath)
	}

	second := lintInDirWithOptions(t, tmp, opts)

	sort.Strings(hits)

	wantHits := []string{"example.com/sample/dep_test", otherPkg, "example.com/sample/use"}
	if !slices.Equal(hits, wantHits) {
		t.Fatalf("comment edit cache hits = %v, want %v", hits, wantHits)
	}

	if joinMessages(first) != joinMessages(second) {
		t.Fatalf(
			"comment edit changed diagnostics:\nfirst:\n%s\n\nsecond:\n%s",
			joinMessages(first),
			joinMessages(second),
		)
	}

	writeFile(t, depPath, `package dep

type Value struct { Name string }

func Present(value *Value) bool { return value != nil && value.Name != "" }
`)

	hits = nil

	lintInDirWithOptions(t, tmp, opts)

	// The production caller uses the summary. A test of Present must not.
	sort.Strings(hits)

	wantHits = []string{"example.com/sample/dep_test", otherPkg}
	if !slices.Equal(hits, wantHits) {
		t.Fatalf("summary edit cache hits = %v, want %v", hits, wantHits)
	}

	// Without repo-level results, a revert must reuse package and behavior
	// entries.
	writeFile(t, depPath, original)
	removeRepoAnalysisResultsForTest(t, opts.cacheDir)

	hits = nil

	reverted := lintInDirWithOptions(t, tmp, opts)

	sort.Strings(hits)

	// Only the production caller needs the reverted summary.
	wantHits = append([]string{repoBehaviorCacheHitName, "example.com/sample/dep"}, wantHits...)
	if !slices.Equal(hits, wantHits) {
		t.Fatalf("revert cache hits = %v, want %v", hits, wantHits)
	}

	if joinMessages(first) != joinMessages(reverted) {
		t.Fatalf(
			"revert changed diagnostics:\nfirst:\n%s\n\nreverted:\n%s",
			joinMessages(first),
			joinMessages(reverted),
		)
	}
}

// A change to a callback argument can leave both the package API and
// scalar summaries unchanged. The importer may replay but the proof cannot.
func TestCallbackBoundsFollowHelperBodyOnReplay(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	source := filepath.Join(tmp, "ranges", "span.go")

	const original = `package ranges

import "time"

type Date time.Time
func (d Date) Before(other Date) bool { return time.Time(d).Before(time.Time(other)) }
type Span struct { End Date }
func (s Span) Clip(other Span) Span {
	end := s.End
	if other.End.Before(end) { end = other.End }
	return Span{End: end}
}
func Each(spans []Span, request Span, visit func(Span, Span) bool) bool {
	for _, span := range spans {
		if !visit(span, span.Clip(request)) { return false }
	}
	return true
}
`
	writeFile(t, source, original)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample
import "example.com/sample/ranges"

func Visit(spans []ranges.Span, request ranges.Span, active bool) bool {
	return ranges.Each(spans, request, func(whole, part ranges.Span) bool {
		result := choose(whole, part, active)
		return result.End.Before(request.End)
	})
}
func choose(base, limited ranges.Span, current bool) ranges.Span {
	out := base
	if current && limited.End.Before(base.End) { out.End = limited.End }
	return out
}
`)

	var hits []string

	opts := Options{
		ClosedWorld:  true,
		CacheEnabled: true,
		cacheDir:     t.TempDir(),
		CacheHitHook: func(name string) { hits = append(hits, name) },
	}
	first := joinMessages(lintInDirWithOptions(t, tmp, opts))

	const proof = `"out.End = limited.End" leaves the local copy unchanged: "limited.End.Before(base.End)"`
	if !strings.Contains(first, proof) || !strings.Contains(first, "original value on ties") {
		t.Fatalf("missed strict clip or removed current check:\n%s", first)
	}

	// Keeping the other value on a tie can change its location or clock.
	writeFile(
		t,
		source,
		strings.Replace(original, "other.End.Before(end)", "!end.Before(other.End)", 1),
	)

	hits = nil

	changed := joinMessages(lintInDirWithOptions(t, tmp, opts))
	if !slices.Equal(hits, []string{sampleImportPath}) || strings.Contains(changed, proof) {
		t.Fatalf("body edit hits %v, findings:\n%s", hits, changed)
	}

	if fresh := joinMessages(lintInDir(t, tmp)); fresh != changed {
		t.Fatalf("cached and fresh findings differ:\n%s\n%s", changed, fresh)
	}

	writeFile(t, source, original)
	removeRepoAnalysisResultsForTest(t, opts.cacheDir)

	hits = nil

	reverted := joinMessages(lintInDirWithOptions(t, tmp, opts))
	if reverted != first || !slices.Contains(hits, repoBehaviorCacheHitName) {
		t.Fatalf("revert hits %v, findings:\n%s", hits, reverted)
	}
}

func initTestGitRepository(t *testing.T, dir string) string {
	t.Helper()

	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "slopelint@example.com"},
		{"config", "user.name", "slopelint test"},
	} {
		cmd := exec.Command("git", args...)

		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}

	commitTestGitRepository(t, dir, ".", "seed")

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir

	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("git HEAD: %v", err)
	}

	return strings.TrimSpace(string(output))
}

func addTestGitWorktree(t *testing.T, primary string) string {
	t.Helper()

	linked := filepath.Join(t.TempDir(), "linked")
	add := exec.Command("git", "worktree", "add", "--detach", linked, "HEAD")

	add.Dir = primary
	if output, err := add.CombinedOutput(); err != nil {
		t.Fatalf("add linked worktree: %v: %s", err, output)
	}

	t.Cleanup(func() {
		remove := exec.Command("git", "worktree", "remove", "--force", linked)

		remove.Dir = primary
		if output, err := remove.CombinedOutput(); err != nil {
			t.Errorf("remove linked worktree: %v: %s", err, output)
		}
	})

	return linked
}

func commitTestGitRepository(t *testing.T, dir, path, message string) {
	t.Helper()

	for _, args := range [][]string{{"add", path}, {"commit", "-m", message}} {
		cmd := exec.Command("git", args...)

		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
}

type analysisTestState struct {
	exported map[string]*callSummaryFact
}

func newAnalysisTestPass(
	pkg *LoadedPackage,
	imported map[string]*callSummaryFact,
) (*analysis.Pass, *analysisTestState) {
	state := &analysisTestState{
		exported: make(map[string]*callSummaryFact),
	}

	pass := &analysis.Pass{
		Fset:      pkg.FSet,
		Files:     pkg.Files,
		Pkg:       pkg.TypesPkg,
		TypesInfo: pkg.TypesInfo,
		Report:    func(analysis.Diagnostic) {},
		ReadFile:  os.ReadFile,
		ImportObjectFact: func(obj types.Object, fact analysis.Fact) bool {
			fn, ok := obj.(*types.Func)
			if !ok || fn == nil {
				return false
			}

			cached := imported[smellcheck.FuncObjectKey(fn)]

			dst, ok := fact.(*callSummaryFact)
			if !ok || cached == nil {
				return false
			}

			*dst = *cloneCallSummaryFact(cached)

			return true
		},
		ExportObjectFact: func(obj types.Object, fact analysis.Fact) {
			fn, ok := obj.(*types.Func)
			if !ok || fn == nil {
				return
			}

			summary, ok := fact.(*callSummaryFact)
			if !ok || summary == nil {
				return
			}

			state.exported[smellcheck.FuncObjectKey(fn)] = cloneCallSummaryFact(summary)
		},
		AllObjectFacts: func() []analysis.ObjectFact {
			if len(imported) == 0 {
				return nil
			}

			referenced := referencedImportedFuncs(pkg, imported)

			out := make([]analysis.ObjectFact, 0, len(referenced))
			for key, fn := range referenced {
				out = append(out, analysis.ObjectFact{
					Object: fn,
					Fact:   cloneCallSummaryFact(imported[key]),
				})
			}

			return out
		},
	}

	return pass, state
}

func referencedImportedFuncs(
	pkg *LoadedPackage,
	imported map[string]*callSummaryFact,
) map[string]*types.Func {
	out := make(map[string]*types.Func)

	for _, file := range pkg.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			recordImportedFunc(out, imported, referencedFuncForCall(pkg, call))

			return true
		})
	}

	return out
}

func referencedFuncForCall(pkg *LoadedPackage, call *ast.CallExpr) *types.Func {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return funcObject(pkg.TypesInfo.ObjectOf(fun))
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[fun]; sel != nil {
			return funcObject(sel.Obj())
		}

		return funcObject(pkg.TypesInfo.Uses[fun.Sel])
	default:
		return nil
	}
}

func recordImportedFunc(
	out map[string]*types.Func,
	imported map[string]*callSummaryFact,
	fn *types.Func,
) {
	if fn == nil {
		return
	}

	key := smellcheck.FuncObjectKey(fn)
	if imported[key] == nil {
		return
	}

	out[key] = fn
}

func funcObject(obj types.Object) *types.Func {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return nil
	}

	return fn
}

func mustPackage(t *testing.T, pkgs []*LoadedPackage, importPath string) *LoadedPackage {
	t.Helper()

	for _, pkg := range pkgs {
		if pkg.ImportPath == importPath {
			return pkg
		}
	}

	t.Fatalf("missing package %s", importPath)

	return nil
}

func issuesDigest(fset *token.FileSet, issues []Issue) string {
	sortIssues(issues)

	lines := make([]string, 0, len(issues))
	for _, issue := range issues {
		pos := fset.Position(issue.Pos)
		lines = append(lines, pos.Filename+":"+issue.Message)
	}

	return strings.Join(lines, "\n")
}

func removeRepoAnalysisResultsForTest(t *testing.T, cacheDir string) {
	t.Helper()

	analysisRoot, err := analysisCacheRoot(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(analysisRoot, "repo")); err != nil {
		t.Fatal(err)
	}
}
