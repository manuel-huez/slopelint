package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

type infersFactsAcrossCallsCase struct {
	name, source, failure, failure2 string
}

func runInfersFactsAcrossCalls(t *testing.T, cases []infersFactsAcrossCallsCase) {
	t.Helper()

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), test.source)

			issues := lintInDir(t, tmp)
			joined := joinMessages(issues)

			if !strings.Contains(joined, `condition "req == nil" is always false here`) {
				t.Fatalf(test.failure, joined)
			}

			if !strings.Contains(joined, `condition "req.Name == \"\"" is always false here`) {
				t.Fatalf(test.failure2, joined)
			}
		})
	}
}

func TestInfersFactsAcrossCallBoundary(t *testing.T) {
	t.Parallel()

	runInfersFactsAcrossCalls(t, []infersFactsAcrossCallsCase{
		{
			name: "ContractCommentsEstablishFactsAfterCall",
			source: `package sample

type Req struct { Name string }

//slopelint:ensures req != nil
//slopelint:ensures req.Name != ""
func requireReq(req *Req) {}

func f(req *Req) {
	requireReq(req)
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}

`,
			failure:  "expected contract-backed nil check, got:\n%s",
			failure2: "expected contract-backed field check, got:\n%s",
		},
		{
			name: "InfersGuardHelperFactsAcrossCallBoundary",
			source: `package sample

type Req struct { Name string }

func mustReq(req *Req) {
	if req == nil { panic("bad") }
	if req.Name == "" { panic("bad") }
}

func f(req *Req) {
	mustReq(req)
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected inferred helper nil check, got:\n%s",
			failure2: "expected inferred helper field check, got:\n%s",
		},
		{
			name: "InfersPredicateFactsAcrossCallBoundary",
			source: `package sample

type Req struct { Name string }

func valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func f(req *Req) {
	if !valid(req) { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected predicate-backed nil check, got:\n%s",
			failure2: "expected predicate-backed field check, got:\n%s",
		},
	})
}

func TestPropagatesPredicateFactsAcrossCalls(t *testing.T) {
	t.Parallel()

	runInfersFactsAcrossCalls(t, []infersFactsAcrossCallsCase{
		{
			name: "InfersPredicateFactsAcrossMultipleCalls",
			source: `package sample

type Req struct { Name string }

func valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func valid2(req *Req) bool {
	return valid(req)
}

func f(req *Req) {
	if !valid2(req) { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected multi-hop nil check, got:\n%s",
			failure2: "expected multi-hop field check, got:\n%s",
		},
		{
			name: "PropagatesPredicateFactsViaBoolVariable",
			source: `package sample

type Req struct { Name string }

func valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func f(req *Req) {
	ok := valid(req)
	if !ok { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected bool-var nil check, got:\n%s",
			failure2: "expected bool-var field check, got:\n%s",
		},
		{
			name: "PropagatesPredicateFactsViaCopiedBoolVariable",
			source: `package sample

type Req struct { Name string }

func valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func f(req *Req) {
	ok := valid(req)
	yes := ok
	if !yes { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected copied bool-var nil check, got:\n%s",
			failure2: "expected copied bool-var field check, got:\n%s",
		},
	})
}

func TestPropagatesNilFactsViaErrorVariable(t *testing.T) {
	t.Parallel()

	runInfersFactsAcrossCalls(t, []infersFactsAcrossCallsCase{
		{
			name: "PropagatesNilFactsViaErrorVariable",
			source: `package sample

import "errors"

type Req struct { Name string }

func validate(req *Req) error {
	if req == nil { return errors.New("bad") }
	if req.Name == "" { return errors.New("bad") }
	return nil
}

func f(req *Req) {
	err := validate(req)
	if err != nil { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
			failure:  "expected error-var nil check, got:\n%s",
			failure2: "expected error-var field check, got:\n%s",
		},
	})
}

func TestReportsMalformedContractComments(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

// check validates value.
//slopelint:ensures missing != nil
func check(value *int) {}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `invalid slopelint:ensures contract`) {
		t.Fatalf("expected malformed contract diagnostic, got:\n%s", joined)
	}
}

func TestInfersFactsAcrossPackages(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "guard", "guard.go"), `package guard

import "errors"

type Req struct { Name string }

func Valid(req *Req) bool {
	if req == nil { return false }
	if req.Name == "" { return false }
	return true
}

func Check(req *Req) error {
	if req == nil { return errors.New("bad") }
	if req.Name == "" { return errors.New("bad") }
	return nil
}
`)
	writeFile(t, filepath.Join(tmp, "use", "use.go"), `package use

import "example.com/sample/guard"

func f(req *guard.Req) {
	ok := guard.Valid(req)
	if !ok { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}

func g(req *guard.Req) {
	err := guard.Check(req)
	if err != nil { return }
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(joined, `condition "req == nil" is always false here`) {
		t.Fatalf("expected cross-package nil check, got:\n%s", joined)
	}

	if !strings.Contains(joined, `condition "req.Name == \"\"" is always false here`) {
		t.Fatalf("expected cross-package field check, got:\n%s", joined)
	}
}

func TestSkipsFactsCallsDoNotGuarantee(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		source   string
		unwanted string
	}{
		{
			name: "defer mutates parameter",
			source: `
type req struct{ name string }

func valid(value *req) (ok bool) {
	if value == nil || value.name == "" { return false }
	defer func() { value.name = "" }()
	return true
}

func use(value *req) {
	if !valid(value) { return }
	if value.name == "" { println("reachable") }
}
`,
			unwanted: `condition "value.name == \"\"" is always false`,
		},
		{
			name: "expanded variadic parameter",
			source: `
func nonempty(values ...[]int) bool { return values != nil }

func use(value []int) {
	if !nonempty(value) { return }
	if value == nil { println("reachable") }
}
`,
			unwanted: `condition "value == nil" is always false`,
		},
		{
			name: "declaration call contradiction",
			source: `
func require(value *int) int {
	if value == nil {
		panic("nil")
	}
	return *value
}

func run(value *int) {
	if value != nil {
		return
	}

	result := require(value)
	_ = result
	if value == nil {
		println("unreachable")
	}
}
`,
			unwanted: `condition "value == nil" is always true here; reachable paths`,
		},
		{
			name: "stored closure writes captured slice",
			source: `
type options struct{ hook func(string) }

func run(opts options) {}

func use(opts options) int {
	var hits []string
	opts.hook = func(name string) { hits = append(hits, name) }
	run(opts)
	if len(hits) != 0 { return 1 }
	return 0
}
`,
			unwanted: `condition "len(hits) != 0" is always false`,
		},
		{
			name: "caller passes value through a function value",
			source: `
func check(value *int) bool { return value == nil }

func use(value int) bool {
	f := check
	return check(&value) && f(nil)
}
`,
			unwanted: `every caller of check`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), "package sample\n"+test.source)

			joined := joinMessages(lintInDir(t, tmp))
			if strings.Contains(joined, test.unwanted) {
				t.Fatalf("unexpected finding %q, got:\n%s", test.unwanted, joined)
			}
		})
	}
}

// TestReportsGuardsEveryCallerDecides checks that a private function starts
// from the facts all its production callers guarantee for its parameters.
func TestReportsGuardsEveryCallerDecides(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type item struct{ n int }

func total(it *item, names []string, mode string) int {
	if it == nil { return 0 }
	if len(names) == 0 || names == nil { return 1 }
	switch mode {
	case "fast":
		return it.n
	case "slow":
		return 2 * it.n
	}
	return 3
}

func Use(n int) int {
	it := &item{n: n}
	names := []string{"a"}
	return total(it, names, "fast") + total(&item{}, []string{"b", "c"}, "fast")
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`condition "it == nil" is always false here; every caller of total guarantees "it != nil"`,
		`left side of || is always false: "len(names) == 0"; every caller of total guarantees "len(names) != 0"`,
		`switch case "\"slow\"" is unreachable here; previous cases already cover all reachable values; every caller of total guarantees "it != nil", "len(names) != 0", "mode == \"fast\""`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q, got:\n%s", want, joined)
		}
	}
}
