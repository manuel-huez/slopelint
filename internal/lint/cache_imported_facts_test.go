package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRunAnalysisInvalidatesCacheWhenImportedFactsChange(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeFile(t, filepath.Join(tmp, "guard", "guard.go"), `package guard

type Req struct { Name string }

func Valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func Accepted(r, other *Req, enabled bool) bool {
	if r == nil { return false }
	if other == nil || !enabled { panic("missing") }
	return true
}

func Prepare(req *Req, version int) (*Req, bool) {
	if req == nil { return nil, false }
	next := *req
	return &next, true
}
`)
	writeFile(t, filepath.Join(tmp, "use", "use.go"), `package use

import "example.com/sample/guard"

func check(r, other *guard.Req, enabled func()bool) {
	if r == nil {
		ok := guard.Accepted(r, other, enabled())
		if ok { println("bad") }
		return
	}
	allowed := guard.Accepted(r, other, enabled())
	if !allowed { return }
	if other == nil { println("bad") }
}

func f(req *guard.Req) {
	ok := guard.Valid(req)
	if !ok { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}

func run(req *guard.Req, version func() int) {
	if req == nil { return }
	next, ready := guard.Prepare(req, version())
	if !ready { panic("not ready") }
	if next == nil { panic("missing request") }
}

func reset(req *guard.Req) {
	if req == nil { return }
	changed, _ := guard.Prepare(req, func() int { req = nil; return 1 }())
	if changed == nil { println("reset") }
}

func box(req *guard.Req) {
	if req != nil { return }
	var boxed any
	boxed, _ = guard.Prepare(req, 0)
	if boxed != nil { println("typed nil") }
}
`)

	// The importer is unchanged. Each edit to a result guarantee must
	// invalidate its cached diagnostics.
	analyze := func() string {
		t.Helper()
		pkgs := loadPackagesForTest(t, tmp)
		guardPkg := mustPackage(t, pkgs, "example.com/sample/guard")
		usePkg := mustPackage(t, pkgs, "example.com/sample/use")

		guardPass, guardState := newAnalysisTestPass(guardPkg, nil)
		if _, err := RunAnalysis(guardPass, Options{
			MaxStates:    32,
			CacheEnabled: true,
			cacheDir:     cacheDir,
		}); err != nil {
			t.Fatalf("guard: %v", err)
		}

		usePass, _ := newAnalysisTestPass(usePkg, guardState.exported)

		issues, err := RunAnalysis(usePass, Options{
			MaxStates:    32,
			CacheEnabled: true,
			cacheDir:     cacheDir,
			CacheHitHook: func(importPath string) {
				if importPath == usePkg.ImportPath {
					t.Fatalf("expected imported-fact change to invalidate use cache")
				}
			},
		})
		if err != nil {
			t.Fatalf("use: %v", err)
		}

		return issuesDigest(usePkg.FSet, issues)
	}

	firstDigest := analyze()
	if strings.Contains(firstDigest, `condition "boxed != nil" is always false`) ||
		strings.Contains(firstDigest, `condition "changed == nil"`) {
		t.Fatalf("boxing or an argument write can change the result:\n%s", firstDigest)
	}

	writeFile(t, filepath.Join(tmp, "guard", "guard.go"), `package guard

type Req struct { Name string }

func Valid(req *Req) bool {
	if req == nil { return false }
	return true
}

func Accepted(r, other *Req, enabled bool) bool {
	return enabled && (other == nil || other.Name != "")
}

func Prepare(req *Req, version int) (*Req, bool) {
	if req == nil || version < 0 { return nil, false }
	next := *req
	return &next, true
}
`)

	secondDigest := analyze()

	for _, condition := range []string{`ok`, `!allowed`, `other == nil`, `!ready`, `next == nil`, `req.Name == \"\"`} {
		prefix := `condition "` + condition + `"`
		if !strings.Contains(firstDigest, prefix+" is always false") ||
			strings.Contains(secondDigest, prefix) {
			t.Fatalf(
				"expected %s to become undecided after the change:\n%s\nthen:\n%s",
				prefix,
				firstDigest,
				secondDigest,
			)
		}
	}

	if !strings.Contains(secondDigest, `condition "req == nil" is always false here`) {
		t.Fatalf("expected nil diagnostic to remain after imported fact change:\n%s", secondDigest)
	}
}
