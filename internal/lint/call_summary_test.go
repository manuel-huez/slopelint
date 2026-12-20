package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

type infersFactsAcrossCallsCase struct {
	name, source string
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
				t.Fatalf("missing inferred nil guard:\n%s", joined)
			}

			if !strings.Contains(joined, `condition "req.Name == \"\"" is always false here`) {
				t.Fatalf("missing inferred field guard:\n%s", joined)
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
		},
		{
			name: "InfersGuardHelperFactsAcrossCallBoundary",
			source: `package sample

type Req struct { Name string }

func mustReq(req *Req) bool {
	if req == nil { panic("bad") }
	if req.Name == "" { panic("bad") }
	return req.Name == "ready"
}
func ready(req *Req, enabled bool) bool { return mustReq(req) && enabled }
func f(req *Req) {
	ready(req,true)
	if req == nil { println("bad") }
	if req.Name == "" { println("bad") }
}
`,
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
		},
		{
			name: "PropagatesOnlyTheSelectedBooleanResult",
			source: `package sample

type Req struct { Name string }

func classify(req *Req) (bool, *Req, bool) {
	return req == nil, req, req != nil && req.Name != ""
}

func f(req *Req) {
	_, current, ok := classify(req)
	if current == nil { return }
	if req == nil { println("bad") }
	if !ok { return }
	if req.Name == "" { println("bad") }
}
`,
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

	const (
		invertedGuard = `condition "!v"`
		invertedField = `condition "!p.OK"`
	)

	tests := []struct {
		name     string
		source   string
		unwanted string
	}{
		{
			name: "signed zero and a path excluding zero",
			source: `
//slopelint:ensures n == +0
func zero(n int) { if n < 0 || n > 0 { panic(n) } }
func either(n int, b bool) {
 if b { zero(n); return }
 if n == 0 { panic(n) }
}
func Use(n int, b bool) { either(n,b); if n != 0 { println(n) } }
`,
			unwanted: `condition "n != 0"`,
		},
		{
			name: "typed nil pointer returned as an interface",
			source: `
import "errors"
func check(v bool) any {
	if v { return errors.New("x") }
	var p *int
	return p
}
func Use(v bool) { if check(v) != nil { if !v { println(1) } } }
`,
			unwanted: invertedGuard,
		},
		{
			name: "forwarded tuple with an unconditional guarantee",
			source: `
func pass(v,ok bool) (bool,error) { if !ok { panic(1) }; return v,nil }
func mixed(v,ok bool) (bool,error) { if v { return true,nil }; return pass(!v,ok) }
func Demo(v,ok bool) { x,_ := mixed(v,ok); if x { if !v { println(1) } } }
`,
			unwanted: invertedGuard,
		},
		{
			name: "guarded argument copied before a write through another argument",
			source: `
type S struct{ OK bool }
func Require(old bool, p *S, next bool) { if !old { panic(1) }; p.OK = next }
func Demo(p *S,next bool) { Require(p.OK,p,next); if !p.OK { println(1) } }
`,
			unwanted: invertedField,
		},
		{
			name: "aliased pointer receivers",
			source: `
type S struct{ OK bool }
func Change(a,b *S,next bool) { a.OK=true; b.OK=next }
func Demo(p *S,next bool) { Change(p,p,next); if !p.OK { println(1) } }
`,
			unwanted: invertedField,
		},
		{
			name: "second return expression changes the first call's input",
			source: `
type S struct{ OK bool }
func read(p *S) bool { return p.OK }
func change(p *S, v bool) int { p.OK = v; return 0 }
func pair(p *S, v bool) (bool, int) { return read(p), change(p, v) }
func Demo(p *S, v bool) { ok,_ := pair(p,v); if ok { if !p.OK { println(1) } } }
`,
			unwanted: invertedField,
		},
		{
			name: "unclassified tuple return may also be false",
			source: `
type input struct{}
func load() (int, bool) { return 1, false }
func (p *input) read() (int, bool) {
	if p == nil { return 0, false }
	return load()
}
func (p *input) retry() { if p == nil { return }; println(p) }
func Run(p *input) {
	if _, ok := p.read(); ok { return }
	p.retry()
}
`,
			unwanted: `condition "p == nil" is always true`,
		},
		{
			name: "embedded pointer can change through another name",
			source: `
type inner struct{ OK bool }
type wrapper struct{ *inner }
func Run(w wrapper, alias *inner) {
	if w.OK { alias.OK = false; check(w) }
}
func check(w wrapper) { if !w.OK { panic(1) } }
`,
			unwanted: `condition "!w.OK"`,
		},
		{
			name: "callback runs before parent call",
			source: `
func Run(ok bool, use func(bool) int) { must(ok, use(ok)) }
func must(ok bool, _ int) { if !ok { panic(1) } }
func Demo() {
	Run(false, func(v bool) int { if !v { println("called") }; return 0 })
}
`,
			unwanted: invertedGuard,
		},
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
