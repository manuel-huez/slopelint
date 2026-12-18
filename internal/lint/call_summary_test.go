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
			name: "short circuit skips the call",
			source: `
func require(p *int) bool { if p == nil { panic("nil") }; return true }
func use(p *int, ready bool) {
	ok := ready || require(p)
	if p == nil { println(ok) }
}
`,
			unwanted: `condition "p == nil"`,
		},
		{
			name: "assignment changes only a local copy",
			source: `
type input struct { n int }
func reset(x input) bool { x.n = 0; return x.n == 0 }
func use(v input) {
	if !reset(v) { return }
	if v.n == 0 { println("possible") }
}
`,
			unwanted: `condition "v.n == 0"`,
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

func TestCallerFieldsSurviveCopiesButNotMutation(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type config struct { Hook func(); Key string }

func (c *config) clear() bool {
	defer func() { c.Hook = nil }()
	return false
}

func Run(c config, n int) {
	mixed(c)
	if c.Hook == nil || c.Key != "go" { return }
	for i := 0; i < n; i++ { println(i) }
	for range n { checked(c, n) }
	checked(c, 0)
	mixed(c)
	bound(c)
	conditional(c)
	captured(c)
	ranged(c)
	inSwitch(c)
	inCompound(c)
	escape(c)
}

func checked(x config, n int) {
	if x.Hook == nil || n < 0 { return }
	if x.Key != "go" { return }
	x.clear()
}

func mixed(m config) { if m.Hook == nil { println("missing") } }

func bound(r config) {
	clear := r.clear
	clear()
	if r.Hook == nil { println("cleared") }
}

func conditional(s config) {
	if s.clear() { return }
	if s.Hook == nil { println("cleared") }
}

func captured(v config) {
	change := func() bool { v.Hook = nil; return false }
	alias := change
	if alias() { return }
	if v.Hook == nil { println("cleared") }
}

func ranged(t config) {
	change := func() { for _, t = range []config{{}} {} }
	alias := change
	alias()
	if t.Hook == nil { println("cleared") }
}

func inSwitch(y config) {
	switch { case y.clear(): return }
	if y.Hook == nil { println("cleared") }
}

func inCompound(z config) {
	if z.Hook != nil && !z.clear() {
		if z.Hook == nil { println("cleared") }
	}
}

func Box(p *int) {
	if p == nil {
		boxed(p)
		var value any = p
		if value == nil { println("not reachable") }
	}
}
func boxed(x any) { if x == nil { println("empty") } }

func Call(p *int) {
	if p == nil { return }
	get := func() config { p = nil; return config{} }
	get().check(p)
}
func (c config) check(p *int) { if p == nil { println("cleared") } }

func escape(e config) { if e.Hook == nil { println("missing") } }
var Callback = escape
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`left side of || is always false: "x.Hook == nil"; every caller of checked`,
		`left side of && is always true: "z.Hook != nil"; every caller of inCompound`,
		`condition "x.Key != \"go\"" is always false here; every caller of checked`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}

	if strings.Count(joined, "every caller of") != 3 ||
		strings.Contains(joined, `condition "z.Hook == nil"`) ||
		strings.Contains(joined, `condition "value == nil" is always true`) {
		t.Fatalf("unexpected caller facts:\n%s", joined)
	}
}

func TestGuardRemovalKeepsCalleeChecks(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type request struct{ Active bool }

func Use(p request, n int) bool {
	if !p.Active { return false }
	return run(p, n)
}

func run(p request, n int) bool {
	if !p.Active { return false }
	return n > 1
}

func UseFlag(active bool, n int) bool {
	if !active { return false }
	return check(active, n)
}

func check(active bool, n int) bool {
	if !active { return false }
	return n > 1
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(joined, `"return run(p, n)" already gives the same result`) ||
		!strings.Contains(joined, `"return check(active, n)" already gives the same result`) ||
		hasIssueKind(issues, "redundant_condition") {
		t.Fatalf("the caller can drop its guard only if the callee keeps it:\n%s", joined)
	}
}

func TestOmittedVariadicArguments(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type option func()
func apply(opts ...option) {
	for _, opt := range opts { opt() }
}
func send(n int, values ...int) {
	if len(values) > 0 { println(n) }
}
func used(a ...option) { for _, opt := range a { opt() } }
func spread(b ...option) { for _, opt := range b { opt() } }
func tuple(n int, c ...int) { for _, v := range c { println(v+n) } }
func indirect(d ...option) { for _, opt := range d { opt() } }
func tested(e ...option) { for _, opt := range e { opt() } }
func changed(f ...option) {
	f = append(f, func(){})
	for _, opt := range f { opt() }
}
func pair() (int, int) { return 1, 2 }
var Callback = indirect
func Run(n int, opt option, opts []option) {
	apply()
	send(n)
	used(); used(opt)
	spread(); spread(opts...)
	tuple(n); tuple(pair())
	indirect()
	tested()
	changed()
}
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample
func fromTest() { tested(func(){}) }
`)

	issues := lintInDir(t, tmp)

	joined := joinMessages(issues)
	if !hasIssueKind(issues, "unreachable_range") ||
		!strings.Contains(joined, `range over "opts" never runs; every caller of apply`) ||
		!strings.Contains(
			joined,
			`condition "len(values) > 0" is always false here; every caller of send`,
		) ||
		strings.Count(joined, "every caller of") != 2 {
		t.Fatalf("unexpected variadic facts:\n%s", joined)
	}
}
