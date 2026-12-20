package lint

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// The directive above first covers the duplicate reported there. The others
// are stale or cannot be ignored, and a marker inside a string is no
// directive. The functions are unused, so dead_code findings are skipped.
const ignoredSimilaritySource = `package sample

//slopelint:ignore semantic_duplicate -- both mirror one external wire format
` + similarityTestSourceBody + `
//slopelint:ignore long_function -- kept short on purpose
func third() string {
	//slopelint:ignore comment_noise -- review findings must be fixed
	return "//slopelint:ignore dead_code -- not a directive"
}
`

func TestLintRepositoryAppliesIgnores(t *testing.T) {
	t.Setenv(codexEnv, offText)

	dir := newTestModule(t)
	path := filepath.Join(dir, similarityTestFilename)
	writeFile(t, path, ignoredSimilaritySource)

	run := func() []string {
		t.Helper()

		issues, err := LintRepository(
			t.Context(),
			[]string{allPackagesPattern},
			dir,
			Options{},
			&SimilarityOptions{
				cacheDir: t.TempDir(),
				embedder: &similarityTestEmbedder{vector: func(string) []float32 {
					return []float32{1, 0}
				}},
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		var found []string

		for _, issue := range issues {
			if issue.Kind == "dead_code" {
				continue
			}

			found = append(
				found,
				issue.Kind+" "+strings.TrimPrefix(FormatIssuePosition(issue), dir),
			)
		}

		return found
	}

	want := []string{
		"stale_ignore /sample.go:36:1",
		"invalid_ignore /sample.go:38:1",
	}
	if got := run(); !slices.Equal(got, want) {
		t.Fatalf("issues = %q, want %q", got, want)
	}

	writeFile(
		t,
		path,
		strings.Replace(
			ignoredSimilaritySource,
			"//slopelint:ignore semantic_duplicate",
			"// moved",
			1,
		),
	)

	if got := run(); !slices.Contains(got, similarityIssueKind+" /sample.go:4:1") {
		t.Fatalf("issues = %q, want the duplicate once its ignore is gone", got)
	}
}

// An ignore for a closed-world rule must not make a plain scan fail.
// Only the closed-world scan sees it go stale after a caller changes.
func TestTestInputsFollowProductionCallers(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	opts := Options{CacheEnabled: true, cacheDir: t.TempDir()}
	writeFile(t, filepath.Join(dir, "main.go"), `package main
func choose(n int) int {
	//slopelint:ignore test_only_guard -- zero exercises injection in this fixture
	if n > 0 {return n}
	return 1
}
//slopelint:ignore unused_result -- the callback signature is fixed by the host
func start() int {println("started"); return 0}
func main() {start();println(choose(2),choose(4))}
`)
	writeFile(t, filepath.Join(dir, "main_test.go"), `package main
import "example.com/sample/internal/testhelper"
func fixture() {println(choose(0));testhelper.Run()}
`)
	writeFile(t, filepath.Join(dir, "internal/testhelper/run.go"), `package testhelper
func Run(){check(1)}
func check(n int){if n>0 {println(n)}}
`)
	writeFile(t, filepath.Join(dir, "internal/testhelper/extra_test.go"), `package testhelper
func other(){check(0)}
`)

	scan := func(closed, stale bool) {
		t.Helper()

		opts.ClosedWorld = closed

		issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		if hasIssueKind(issues, "test_only_guard") || hasIssueKind(issues, "unused_result") ||
			hasIssueKind(issues, staleIgnoreKind) != stale {
			t.Fatalf("closed-world=%v, want stale=%v:\n%s", closed, stale, joinMessages(issues))
		}
	}
	scan(false, false)
	scan(true, false)
	scan(true, false)
	writeFile(t, filepath.Join(dir, "zero.go"), `package main
func init() { println(choose(0)) }
`)
	scan(true, true)
	scan(false, false)
}

func TestLintRepositoryIgnoresBehaviorClones(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, source string
		want         []string
		plans        []string
	}{{
		name: "function",
		source: `package sample

func First(value int) int {
	next := value + 1
	if next > 10 { return next * 2 }
	return next
}

//slopelint:ignore behavior_clone
func MissingReason(input int) int {
	next := input + 1
	if next > 10 { return next * 2 }
	return next
}

//line sample.go:500:1
//slopelint:ignore behavior_clone -- separate protocol boundary
func Suppressed(input int) int {
	next := input + 1
	if next > 10 { return next * 2 }
	return next
}
`,
		plans: []string{"MissingReason"},
		want:  []string{"invalid_ignore /sample.go:9:1", "behavior_clone /sample.go:10:6"},
	}, {
		name: "block",
		source: `package sample

var errBad error
type request struct { name, kind, owner, region, scope string; size int }

func First(value request) error {
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.owner == "" {
		return errBad
	}
	if value.region == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	if value.scope == "" {
		return errBad
	}
	return nil
}

func Second(value request) error {
	//slopelint:ignore behavior_clone -- validation stays at API boundary
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.owner == "" {
		return errBad
	}
	if value.region == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	if value.scope == "" {
		return errBad
	}
	return errBad
}
`,
	}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := newTestModule(t)
			writeFile(t, filepath.Join(dir, "sample.go"), test.source)

			var report observe.Report

			opts := Options{BranchReport: &report, CacheEnabled: true, cacheDir: t.TempDir()}

			issues, err := LintRepository(
				t.Context(),
				[]string{allPackagesPattern},
				dir,
				opts,
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}

			var plans []string

			for _, edit := range report.Consolidations {
				plans = append(plans, edit.Groups[0].Siblings[0].Name)
			}

			if !slices.Equal(plans, test.plans) {
				t.Fatalf("ranked proposals = %q, want %q", plans, test.plans)
			}

			removeRepoAnalysisResultsForTest(t, opts.cacheDir)

			var hits []string

			opts.BranchReport = nil
			opts.CacheHitHook = func(name string) { hits = append(hits, name) }

			warm, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, opts, nil)
			if err != nil || !slices.Contains(hits, repoBehaviorCacheHitName) ||
				joinMessages(warm) != joinMessages(issues) {
				t.Fatalf(
					"cached behavior ignores (hits %v, error %v): %s",
					hits,
					err,
					joinMessages(warm),
				)
			}

			var got []string

			for _, issue := range issues {
				if issue.Kind == "behavior_clone" || strings.HasSuffix(issue.Kind, "_ignore") {
					got = append(
						got,
						issue.Kind+" "+strings.TrimPrefix(FormatIssuePosition(issue), dir),
					)
				}
			}

			if !slices.Equal(got, test.want) {
				t.Fatalf("issues = %q, want %q", got, test.want)
			}
		})
	}
}
