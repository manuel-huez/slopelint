package lint

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDetectsRedundantChecksAfterFiltering(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

var alternate bool
func choice()bool{return alternate}
func allowed(s string)bool{
 if choice(){if s=="a,3:b"{return false}}else{if s=="a"||s=="b"{return false}}
 return true
}
func f(s string, p *int) {
	if allowed(s){if s=="a,3:b"{println("valid")}}
	if s == "" { return }
	if s == "" { println("bad") }
	if p == nil { return }
	if p == nil { println("bad") }
}
`)

	issues := lintInDir(t, tmp)

	joined := joinMessages(issues)
	if strings.Contains(joined, `condition "s == \"a,3:b\""`) {
		t.Fatalf("one excluded string collided with two different exclusions:\n%s", joined)
	}

	if !strings.Contains(joined, `condition "s == \"\"" is always false here`) {
		t.Fatalf("expected redundant string check, got:\n%s", joined)
	}

	if !strings.Contains(joined, `condition "p == nil" is always false here`) {
		t.Fatalf("expected redundant nil check, got:\n%s", joined)
	}
}

func TestRuntimeTargetConstantsDoNotBecomeRedundantConditions(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import ("runtime"; "unsafe"; "strconv"; "math"; "math/bits")

const (
    max = math.MaxInt
    width = ^uint(0)>>63
    native = runtime.GOOS == "linux"
    same
)
func system(b bool){if b{println("native")}}
func size(w uintptr){if w==8{println("wide")}}

func f() {
	if runtime.GOOS != "windows" { println("ok") }
	if runtime.GOARCH == "amd64" { println("ok") }
	const platform = same
	system(platform)
 if width==1 {println("64-bit")}
 if strconv.IntSize == 64 {println("wide int")}
 if bits.UintSize == 32 {println("narrow uint")}
 if max == 1<<31-1 {println("small maximum")}
 if ^uintptr(0)>>63==0 {println("32-bit")}
	size(unsafe.Sizeof(int(0)))
}
`)

	if issues := lintInDir(t, tmp); hasIssueKind(issues, "redundant_condition") {
		t.Fatalf("folded a target-dependent condition:\n%s", joinMessages(issues))
	}
}

func TestPointerCallsKeepRootNilnessButInvalidateFields(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type Req struct { Name string }
func mutate(r *Req) { r.Name = "" }

func f(r *Req) {
	if r == nil { return }
	if r.Name == "" { return }
	mutate(r)
	if r == nil { println("bad") }
	if r.Name == "" { println("ok") }
}
`)

	issues := lintInDir(t, tmp)

	joined := joinMessages(issues)
	if !strings.Contains(joined, `condition "r == nil" is always false here`) {
		t.Fatalf("expected root nilness to be preserved, got:\n%s", joined)
	}

	if strings.Contains(joined, `condition "r.Name == \"\"" is always false here`) {
		t.Fatalf("field fact should have been invalidated across mutate call, got:\n%s", joined)
	}
}

func TestClosureWritesInvalidateFacts(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, source, want, failure string
	}{
		{
			name: "SyncOnceClosureWriteInvalidatesLocalFact",
			source: `package sample

import "sync"

func f() {
	sendStop := false
	var once sync.Once
	once.Do(func() {
		sendStop = true
	})
	if sendStop { println("ok") }
}
`,
			want:    `condition "sendStop" is always false here`,
			failure: "sync.Once closure write should invalidate local bool fact, got:\n%s",
		},
		{
			name: "GoFuncClosureWriteInvalidatesOuterFact",
			source: `package sample

import "sync"

func f() {
	ready := false
	done := make(chan struct{})
	var once sync.Once
	go func() {
		once.Do(func() {
			ready = true
		})
		close(done)
	}()
	<-done
	if ready { println("ok") }
}
`,
			want:    `condition "ready" is always false here`,
			failure: "goroutine closure write should invalidate outer bool fact, got:\n%s",
		},
		{
			name: "LocalFuncCallbackArgInvalidatesOuterFact",
			source: `package sample

func f(writeRows func(func([]int) error) error) error {
	wroteRows := false
	write := func(rows []int) error {
		if len(rows) == 0 { return nil }
		wroteRows = true

		return nil
	}

	if err := writeRows(write); err != nil {
		return err
	}

	if !wroteRows { println("empty") }

	return nil
}
`,
			want:    `condition "!wroteRows" is always true here`,
			failure: "callback arg closure write should invalidate outer bool fact, got:\n%s",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), test.source)

			issues := lintInDir(t, tmp)
			joined := joinMessages(issues)

			if strings.Contains(joined, test.want) {
				t.Fatalf(test.failure, joined)
			}
		})
	}
}

func TestTracksAliasesBackToOriginalSelector(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type Req struct { Name string }

func f(req Req) {
	name := req.Name
	if name == "" { return }
	if req.Name == "" { println("bad") }
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(joined, `condition "req.Name == \"\"" is always false here`) {
		t.Fatalf("expected alias-backed redundant selector check, got:\n%s", joined)
	}
}

func TestAliasWriteInvalidatesBackPropagation(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type Req struct { Name string }

func f(req Req) {
	name := req.Name
	if name == "" { return }
	req.Name = ""
	if req.Name == "" { println("ok") }
}

func replacement(req *Req, enabled bool) *Req {
	if req == nil || req.Name == "" || !enabled { return nil }
	return &Req{}
}
func Replace(req *Req) {
	next := replacement(req, true)
	req = next
	if req == nil { return }
	if req.Name == "" { println("new") }
}

func clearName(v any) { v.(*Req).Name = "" }
func ThroughInterface(req *Req) {
	var alias any = req
	if req.Name == "" { return }
	clearName(alias)
	if req.Name == "" { println("cleared") }
}

func WithCallback(req *Req, change func()) {
	if req.Name == "" { return }
	change()
	if req.Name == "" { println("changed") }
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, `condition "req.Name == \"\"" is always false here`) {
		t.Fatalf("write to alias should invalidate original selector fact, got:\n%s", joined)
	}
}

func TestTracksLenBasedRedundantChecks(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func f(items []int) {
	if len(items) == 0 { return }
	if len(items) == 0 { println("bad") }
	if len(items) > 0 { println("known") }
}

func Refill(xs []int) {
	p := &xs
	xs = nil
	*p = []int{1}
	copied := xs
	for range copied { println("runs") }
}

func refill(p *[]int) { *p = []int{1} }

func RefillViaCall(xs []int) {
	p := &xs
	xs = nil
	refill(p)
	copied := xs
	for range copied { println("runs") }
}

func missing(xs []int) bool { return xs == nil }

func RefillAfterTest(xs []int) {
	p := &xs
	empty := missing(xs)
	before := xs
	*p = []int{1}
	if empty {
		copied := xs
		for range copied { println("runs") }
	}
	if before == nil {
		copied := xs
		for range copied { println("runs") }
	}
}

func lookup() ([]int, bool) { return []int{1}, true }
func fill(p *[]int) int { *p = []int{1}; return 1 }
func Results(m map[string][]int, xs []int) {
	var found, ok = lookup()
	var selected, present = m["entry"]
	for range found { println(ok) }
	for range selected { println(present) }

	xs = nil
	_, after := fill(&xs), xs
	for range after { println("can run") }
	xs = nil
	var (
		_ = fill(&xs)
		copied = xs
	)
	for range copied { println("runs") }
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if hasIssueKind(issues, "unreachable_range") {
		t.Fatalf("copied a stale length across an indirect write:\n%s", joined)
	}

	if !strings.Contains(joined, `condition "len(items) == 0" is always false here`) {
		t.Fatalf("expected redundant empty len check, got:\n%s", joined)
	}

	if !strings.Contains(joined, `condition "len(items) > 0" is always true here`) {
		t.Fatalf("expected redundant positive len check, got:\n%s", joined)
	}
}

func TestNestedCallbackArgInvalidatesCapturedFact(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type callbacks struct{ run func() }

func invoke(callbacks) {}

func f(ok bool) {
	if !ok { return }
	invoke(callbacks{run: func() { ok = false }})
	if !ok { println("reachable") }
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if strings.Contains(joined, `condition "!ok" is always false`) {
		t.Fatalf("nested callback did not invalidate captured fact:\n%s", joined)
	}
}

func TestOrderedGuardsAndClauses(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import clock "time"

type seconds int64
type window struct{ stop seconds }

func Due(w window, t, cutoff clock.Time) bool {
	if past(w, t) { return true }
	if w.stop == 0 { return true }
	end := cutoff.UTC()
	if !w.stop.instant().After(end) { return false }
	return !t.Before(end)
}

func past(w window, at clock.Time) bool {
	if w.stop == 0 { return false }
	return !at.Before(w.stop.instant())
}

func (s seconds) instant() clock.Time {
	if s == 0 { return clock.Time{} }
	return clock.Unix(int64(s), 0).UTC()
}

func Bounds(a, b, c int) bool {
	if a >= b { return false }
	if b <= c { return true }
	return a < c
}

func Compare(s, t string) (string, bool) {
	if s == t { return s, true } else { return t, s <= t }
}

func Impossible(x, y, z int) {
	if x < y && y <= z {
		if z <= x { println(x) }
	}
}

func Substitute(a, b, c int) bool {
	if a == b { return false }
	if b == c { return true }
	return a != c
}

func Clause(n int) bool { return n > 10 && n >= 1 }
func Stronger(n int) bool { return n >= 1 && n > 10 }
func Weaker(s string) bool { return s > "y" || s >= "a" }
func WithoutExtraAdvice(a int, b bool) bool {
	if a <= 0 { return false }
	return a > 0 && b
}

func Clip(whole, part window, active bool) window {
	if part.stop > whole.stop { return whole }
	out := whole
	if active && part.stop < whole.stop { out.stop = part.stop }
	return out
}

func KeepCall(a, b int, current func() bool) int {
	if b > a { return a }
	out := a
	if current() && b < a { out = b }
	return out
}

func Replace(a, b int) int {
	out := a
	if b != a { out = b }
	return out
}

func NoChange(a, b int) int {
	out := a
	if a == b { out = b }
	return out
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, want := range []string{
		`when "!w.stop.instant().After(end)" holds`,
		`when "b <= c" holds`,
		`when "b == c" holds`,
		`when "s == t" holds`,
		`condition "z <= x" is always false`,
		`right side of && is always true after the left side: "n >= 1"`,
		`left side of && adds nothing to "n > 10": "n >= 1"`,
		`left side of || adds nothing to "s >= \"a\"": "s > \"y\""`,
		`when "a <= 0" holds`,
		`when "active" holds and this test fails, "out.stop = part.stop" leaves the local copy unchanged: "part.stop < whole.stop"`,
		`when "current()" holds and this test fails, "out = b" leaves the local copy unchanged: "b < a"`,
		`"out = b" can run unconditionally; when "b != a" fails`,
		`when "a == b" holds, "out = b" leaves the local copy unchanged`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, `left side of && is always true: "a > 0"`) {
		t.Fatalf("conflicting changes to a guard and its fallback:\n%s", joined)
	}

	if strings.Contains(joined, `when "w.stop == 0"`) {
		t.Fatalf("the missing bound can change the result:\n%s", joined)
	}
}

func TestCallerConstantsStopAtWrites(t *testing.T) {
	t.Parallel()
	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type Inner struct{ N int; Flag bool }
type Outer struct{ Inner }

func pair(p *int) (bool, bool) { if p == nil { return false, false }; return true, false }

func Run() {
	selectValue(1)
	switchValue(1)
	repeat := 1
	for repeat > 0 && func() bool { repeat=0; return true }() {}
	var x Outer
	p := new(int)
	x.Inner.Flag, x.Flag = pair(p)
	if !x.Inner.Flag { println("overwritten") }
	x.N = 1
	x.Inner.N = 0
	if x.N > 0 { println(x.N) }
	x.Inner.N = 1
	x.N = 0
	if x.Inner.N > 0 { println(x.N) }
	x.N = 1
	x.Inner = Inner{}
	if x.N == 1 { println(x.N) }
}

func selectValue(send int) {
	var ch chan int
	select {
	case ch <- func() int {send = 0; return 0}():
	default:
		if send > 0 { println(send) }
	}
}

func switchValue(tag int) {
	switch tag {
	case func() int {tag = 0; return -1}(): return
	case 1: if tag > 0 { println(tag) }
	}
}
func receiveValue(read int, ch chan int) {
	select {
	case read = <-ch: if read > 0 { println(read) }
	default: if read > 0 { println("kept") }
	}
}

func Receive(ch chan int) { receiveValue(5, ch) }
func Fill(ch chan int, n int) bool {
	if len(ch)!=0{return false}
	for ;n>0;n-- { ch<-1 }
	if len(ch)==0{return true}
	return false
}
func Wait(out chan *int, ack chan bool, n int) bool {
    flag:=0
    address:=&flag
    if flag!=0{return false}
    for ;n>0;n-- { out<-address; <-ack }
    if flag==0{return true}
    return false
}
func Iterate() {
	next := 1
	before := func(yield func()bool) { next = 0; yield() }
	for range before { if next > 0 { println(next) } }
	empty := 1
	none := func(yield func()bool) { empty=0 }
	for range none { return }
	if empty > 0 { println(empty) }

	stop := 1
	after := func(yield func()bool) { yield(); stop=0 }
	for range after { stop=1; break }
	if stop > 0 { println(stop) }
}

func Effect(ch chan bool, xs []bool) {
	switch {
	case <-ch && false: println(0)
	case xs[0] && false: println(1)
	}
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, expr := range []string{"send > 0", "tag > 0", "x.N > 0", "x.Inner.N > 0", "x.N == 1", "!x.Inner.Flag", "next > 0", "empty > 0", "stop > 0"} {
		if strings.Contains(joined, "condition "+strconv.Quote(expr)) {
			t.Fatalf("stale value after write to %s:\n%s", expr, joined)
		}
	}

	if strings.Contains(joined, "switch case") {
		t.Fatalf("the case expression can block or panic:\n%s", joined)
	}

	for _, expr := range []string{"repeat > 0", "len(ch) == 0", "flag == 0"} {
		if strings.Contains(joined, "condition "+strconv.Quote(expr)) {
			t.Fatalf("the loop can change %s:\n%s", expr, joined)
		}
	}

	if strings.Count(joined, `condition "read > 0" is always true`) != 1 {
		t.Fatalf("only the chosen receive overwrites its destination:\n%s", joined)
	}
}

func TestClosedWorldComparesExportedGuardsWithTableRows(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Choose(n int, accept func(int)bool)int{
    for accept!=nil && !accept(n){ n-- }
    if accept==nil||accept(n){return n}
    return -1
}
func Limit[T any](items []T,n int)int{
    if n<=0{return -1}
    return min(n,len(items))
}
func Other(n int,match func(int)bool)bool{
    if match!=nil{return match(n)}
    return false
}
func Default(f func(int)bool)bool{
    if f==nil{return true}
    return f(1)
}
func Gate(active bool, f func(int)bool)bool{
    if !active{f=nil}
    if f!=nil{return f(2)}
    return false
}
func Accept(n int)bool{return n%2==0}
`)
	writeTestMain(
		t,
		dir,
		`println(lib.Choose(1,nil),lib.Other(7,nil),lib.Default(lib.Accept),lib.Gate(true,nil),lib.Limit([]int{5},32),lib.Limit([]string{"yes"},60))`,
	)
	writeFile(t, filepath.Join(dir, "lib", "choice_test.go"), `package lib
import ("testing";"unsafe")
func TestPolicy(t *testing.T){
    for _,test:=range []struct{name string;accept func(int)bool;want int}{
        {"default",nil,3},
        {name:"even",accept:Accept,want:2},
    }{
        t.Run(test.name,func(t *testing.T){
           if got:=Choose(3,test.accept);got!=test.want{t.Fatal(got)}
        })
    }
    for _,test:=range []struct{f func(int)bool}{{Accept}}{
        test.f=nil
        if Other(7,test.f){t.Fatal("unexpected")}
    }
    _=unsafe.Sizeof(Other(7,Accept))
    if !Gate(true,Accept){t.Fatal("enabled")}
    for _,test:=range []struct{f func(int)bool}{{nil},{Accept}}{
        Other(7,test.f)
        break
    }
    for _,test:=range []struct{f func(int)bool}{{nil},{Accept}}{
        if test.f!=nil{continue}
        if Other(7,test.f){t.Fatal("unexpected")}
    }
    for _,test:=range []struct{f func(int)bool;want bool}{
        struct{f func(int)bool;want bool}{f:Accept},
        {want:true},
    }{
        if Default(test.f)!=test.want{t.Fatal("default")}
    }
}
`)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	scan := func() string {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var lines []string

		for _, issue := range issues {
			if issue.Kind == "test_only_guard" ||
				strings.Contains(issue.Message, "every caller of Limit") {
				lines = append(lines, issue.Message)
			}
		}

		return strings.Join(lines, "\n")
	}

	got := scan()
	if strings.Count(got, "TestPolicy (table row 2)") != 3 || strings.Contains(got, "Other") {
		t.Fatalf("guard facts across packages:\n%s", got)
	}

	for _, part := range []string{"every caller of Limit", "in Gate", "in Default", "loop body at lib.go:3 cannot run for production calls", "code at lib.go:5 cannot run for production calls"} {
		if !strings.Contains(got, part) {
			t.Fatalf("missing production exclusion %q:\n%s", part, got)
		}
	}

	module := filepath.Join(dir, "go.mod")
	writeFile(t, module, "module example.com/sample\n\ngo 1.21\n")

	if older := scan(); strings.Contains(older, "in Choose") ||
		!strings.Contains(older, "in Default") {
		t.Fatalf("shared range variable reused a per-iteration proof:\n%s", older)
	}

	writeFile(t, module, "module example.com/sample\n\ngo 1.23\n")
	writeTestMain(
		t,
		dir,
		`println(lib.Choose(1,nil),lib.Choose(1,lib.Accept),lib.Limit([]int{},0),lib.Limit([]int{},32))`,
	)

	if next := scan(); next != "" {
		t.Fatalf("new production choices should invalidate both proofs:\n%s", next)
	}
}

func TestCallerBoundsReachPrivateHelpers(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type input struct { limit int; spare, forced bool }
type batch int
func (qty batch) flush() { if qty < 2 { println("bad") } }

func (n batch) apply() { if n <= 0 { println("bad") } }
func (n batch) validate(cap batch) { if cap < n {println("bad")} }
func (in input) run() {
	if in.spare { println("bad") }
	if in.forced { println("sometimes") }
}

func Dispatch(x int, in input, unknown bool) {
	input{limit: 1}.run()
	input{forced: true}.run()
	batch(2).flush()
	batch(10).flush()
	sized(4)
	sized(20)
	overlap(1)
	overlap(-1)
	unsure(4)
	limited(max(x, 15))
	if x <= 0 || 12 < in.limit { return }
	forward(x, in)
	mutate(in, unknown)
}
func Guard(qty, cap batch) {
	if qty > 0 {qty.apply()}
	if cap >= qty {qty.validate(cap)}
}
func mutate(in input, unknown bool) {
	if unknown { in.limit = 99 }
	mixed(in)
}

func forward(x int, in input) {
	checked(x)
	window(in)
}

func checked(n int) { if n <= 0 { println("bad") } }
func window(d input) { if d.limit > 12 { println("bad") } }
func limited(clamped int) { if clamped < 15 { println("bad") } }
func sized(size int) { if size < 4 || size > 20 { println("bad") } }
func overlap(signed int) { if signed < 0 { println("negative") } }
func unsure(option int) { if option == 0 { println("default") } }
func mixed(m input) { if m.limit > 12 { println("large") } }
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

func fixture(v int) { unsure(v) }
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`condition "n <= 0" is always false here`,
		`condition "d.limit > 12" is always false here`,
		`condition "clamped < 15" is always false here`,
		`"size < 4 || size > 20" is always false`,
		`condition "qty < 2" is always false here`,
		`condition "in.spare" is always false here`,
		`condition "cap < n" is always false here`,
		`every caller of apply guarantees "n > 0"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q:\n%s", want, joined)
		}
	}

	for _, bad := range []string{"signed < 0", "option == 0", "m.limit > 12", "in.forced"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("other callers or writes invalidate %q:\n%s", bad, joined)
		}
	}
}

func TestOrderProofsStopAtUnknowns(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "time"

func Clocks(a, b, c time.Time) bool {
	wall := b.UTC()
	if !a.Before(wall) { return true }
	if !c.Before(wall) { return false }
	return !a.Before(c)
}

func MissingPath(a, b, c time.Time, skip bool) bool {
	if earlier(a, b.UTC(), skip) { return true }
	if !c.UTC().Before(b.UTC()) { return false }
	return !a.Before(c.UTC())
}

func earlier(a, b time.Time, skip bool) bool {
	if skip { return false }
	return !a.Before(b)
}

func Weak(a, b int) bool {
	if a <= b { return true }
	return a < b
}

func Float(x float64) bool {
	if !(x < 0) { return true }
	return x >= 0
}

func Closure(a, b, c int) bool {
	f := func() { a = c }
	if a >= b { return false }
	f()
	if b <= c { return true }
	return a < c
}

func Effect(a, b int) bool {
	if noisy(a, b) { return true }
	return a <= b
}

func noisy(a, b int) bool { println(a); return a < b }

func Index(xs []int) bool {
	if len(xs) == 0 { return false }
	return xs[0] > 0 && len(xs) != 0
}

func Panic(x int, y any) bool {
	if x == 0 { return false }
	return y == y && x != 0
}

func Blank(x int, flag bool) {
	v := x
	if flag { _ = v }
}

func Guarded(x, y int, active bool) int {
	out := x
	if active && y < x { out = y }
	return out
}

func ChangesCopy(a, b int, adjust func(*int) bool) int {
	if b > a { return a }
	out := a
	if adjust(&out) && b < a { out = b }
	return out
}

func ChangesThroughClosure(a, b int) int {
	if b > a { return a }
	out := a
	if func() bool { out = 9; return true }() && b < a { out = b }
	return out
}

func DifferentLocations(t time.Time) {
	time.Local = time.FixedZone("X", 0)
	if t.Local() == (time.Time{}) { return }
	time.Local = time.UTC
	if t.Local() == (time.Time{}) { println("zero") }
}

func PreserveZone(a, b time.Time) time.Time {
	out := a
	if !a.Equal(b.UTC()) { out = b }
	return out
}

type object struct { count int }
func External(o *object, n int) {
	out := o
	if n != o.count { out.count = n }
}

func (o *object) IsEmpty() bool {
	o.count++
	return o.count < 2
}

func Repeated(o *object) {
	if o.IsEmpty() { return }
	if o.IsEmpty() || o.count == 2 { println("changed") }
}

func ChangedTest(a, b int) bool { return noisy(a, b) && a < b }
func ChangedValue(a, b int) bool { return a < b && noisy(a, b) }

func DynamicType(v any) bool {
	if int(1) == v { return true }
	return uint(1) == v
}

func Unequal(a,b,c int) bool {
	if a == b { return false }
	if b != c { return true }
	return a != c
}

func Different(a, b int) (bool, int) {
	if a < b { return true, 0 }
	return a <= b, 1
}
`)

	issues := lintInDir(t, tmp)
	if hasIssueKind(issues, "redundant_guard") || hasIssueKind(issues, "redundant_subexpression") ||
		strings.Contains(joinMessages(issues), `condition "t.Local()`) {
		t.Fatalf("unsafe guard removal:\n%s", joinMessages(issues))
	}
}

func TestBooleanSimplificationsWorkTogether(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample
func Together(x int, active bool) bool { return x > 0 && (active && x > 0) }
func Either(p, q bool) bool { return p || (p || q) }
func Reversed(a, b int, c bool) bool { return a < b && (c && b > a) }
func Independent(a, b int) bool { return (a < 0 && a < 1) || (b > 1 && b > 0) }
func choose(a, b bool) bool { return (a && b) || b }
func Invoke(b bool) bool { return choose(true, b) }
`)

	issues := lintInDir(t, tmp)

	var edits []string

	for _, issue := range issues {
		if issue.Kind == "redundant_subexpression" {
			edits = append(edits, issue.Message)
		}
	}

	// Keep the outer constraint that makes the nested check redundant.
	// An unrelated simplification in a sibling must still be reported.
	// With the caller fact a == true, keep the first b in choose. The
	// local walk alone would have dropped the entire left operand.
	want := []string{
		`right side of && is always true after the left side: "x > 0"`,
		`left side of || is always false: "p"`,
		`right side of && is always true after the left side: "b > a"`,
		`right side of && is always true after the left side: "a < 1"`,
		`right side of && is always true after the left side: "b > 0"`,
		`left side of && is always true: "a"; every caller of choose`,
		`right side of || is always false after the left side: "b"`,
	}
	if len(edits) != len(want) {
		t.Fatalf("unexpected edits:\n%s", joinMessages(issues))
	}

	for i, prefix := range want {
		if !strings.HasPrefix(edits[i], prefix) {
			t.Fatalf("want %q, got %q", prefix, edits[i])
		}
	}
}
