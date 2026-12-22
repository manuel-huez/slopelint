package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReportsGuardsEveryCallerDecides(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import clock "time"

type item struct{ n int }

func Schedule(t clock.Time) {
	if t != (clock.Time{}) { byValue(t) }
	if !t.IsZero() { byInstant(t) }
}
func byInstant(at clock.Time) { if at.IsZero() { panic("not scheduled") } }
func byValue(zoned clock.Time) { if zoned.IsZero() { println("zero in a non-UTC location") } }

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

func lookup(specs []int) []int {
	lookups := make([]int, len(specs))
	if len(specs) == 0 { return lookups }
	each(len(specs), func(i int) { lookups[i] = specs[i] })
	return lookups
}
func each(n int, visit func(int)) { for i := range n { visit(i) } }

func Use(n int) int {
	lookup([]int{n})
	it := &item{n: n}
	names := []string{"a"}
	return total(it, names, "fast") + total(&item{}, []string{"b", "c"}, "fast")
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`condition "at.IsZero()" is always false here; every caller of byInstant`,
		`condition "it == nil" is always false here; every caller of total guarantees "it != nil"`,
		`condition "len(names) == 0 || names == nil" is always false here; every caller of total guarantees "len(names) != 0"`,
		`condition "len(specs) == 0" is always false here; every caller of lookup guarantees "len(specs) != 0"`,
		`switch case "\"slow\"" is unreachable here; previous cases already cover all reachable values; every caller of total guarantees "it != nil", "len(names) != 0", "mode == \"fast\""`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q, got:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, "every caller of byValue") {
		t.Fatalf("a nonzero representation can refer to the zero instant:\n%s", joined)
	}
}

func TestCallerBoundsFollowParameterValues(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib

func Batch[T any](items []T, n int) int {
	if n <= 0 { n = len(items) }
	return n
}

func Size(size int) int {
	if size < 1 { size = 1 }
	return size
}

type Window struct{ End int }
func Run(w Window, max int, change bool) {
	check(2, w.End, change, "first")
	check(8, w.End, change, "last")
	copied(2)
	copied(8)
	compound(2, false)
	compound(8, true)
	if w.End <= max {
		limit(w.End, max)
		trim(w, max)
	}
}
func copied(n int) {
	m := n
	if m < 1 { m = 1 }
	println(m)
}
func compound(n int, flag bool) {
	if n > 0 && flag { n = 1 }
	println(n)
}
func trim(w Window, max int) {
	if max < w.End { w.End = max }
	w.End += 9
	if w.End > max { println(w.End) }
}
func limit(count, max int) {
	if count > max { count = max }
	println(count)
}
func check(v, next int, change bool, key string) {
	if key == "" { key = "default" }
	saved := v
	if change { v = next }
	if saved == 2 { println(key) }
	if v <= 0 { println(key, v) }
	if saved > 8 { println(saved) }
}
`)
	writeTestMain(t, dir, `println(lib.Batch([]int{5},1024),lib.Size(64),lib.Size(32))
	lib.Run(lib.Window{-1}, 4, true)
	lib.Run(lib.Window{-20}, 5, false)
	lib.Run(lib.Window{7}, 5, false)`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestBatch(t *testing.T) {
	t.Parallel()
	if Batch([]string{"a"},2)!=2 || Size(0)!=1 { t.Fatal("wrong size") }
}
`)

	joined := joinMessages(lintInDirWithOptions(t, dir, Options{ClosedWorld: true, MaxStates: 1}))
	for _, want := range []string{
		`condition "n <= 0" is always false here; every caller of Batch`,
		`when reached in Size, "size < 1" is false for production calls and true for a call in TestBatch`,
		`condition "count > max" is always false here; every caller of limit`,
		`condition "max < w.End" is always false here; every caller of trim`,
		`condition "key == \"\"" is always false here; every caller of check`,
		`condition "saved > 8" is always false here; every caller of check`,
		`condition "m < 1" is always false here; every caller of copied`,
		`left side of && is always true: "n > 0"; every caller of compound guarantees "n >= 2`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, `condition "v <= 0"`) ||
		strings.Contains(joined, `condition "w.End > max"`) ||
		strings.Contains(joined, `condition "size < 1"`) ||
		strings.Contains(joined, "when reached in Batch") {
		t.Fatalf("a changed value or test call can reach the guard:\n%s", joined)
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

func ViaAnd(active bool, n int) bool { return active && allowed(active, n) }
func allowed(enabled bool, n int) bool {
	if !enabled { return false }
	return n > 1
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(joined, `"return run(p, n)" already gives the same result`) ||
		!strings.Contains(joined, `"return check(active, n)" already gives the same result`) ||
		!strings.Contains(joined, `left side of && adds nothing to "allowed(active, n)"`) ||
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

func TestForwardedFieldsAndCallbackBounds(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "span", "span.go"), `package span

type Range struct { End int; Valid bool }
type Mark struct { Value any }
type Pair struct { Start, End Mark }
func (v Mark) Empty() bool { return v == Mark{} }
func (p Pair) Empty() bool { return p.Start.Empty() && p.End.Empty() }

func (s Range) Ready(limit int) bool { return s.Valid && s.End > limit }
func (s Range) Clip(other Range) Range {
	return Range{End: min(s.End, other.End), Valid: true}
}

func Visit(s, other Range, use func(Range, Range) bool) bool {
	return use(s, s.Clip(other))
}

func Filter(items []Range, limit int, use func(Range) bool) bool {
	for _, item := range items {
		if !item.Ready(limit) { continue }
		if !use(item) { return false }
	}
	return true
}
`)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "example.com/sample/span"

func Choose(s, other span.Range, active bool) bool {
	return span.Visit(s,other,func(whole, part span.Range) bool {
		return forward(whole,part,active).Valid
	})
}
func apply(whole, part span.Range, active bool) span.Range {
	if !part.Valid { panic("not validated") }
	out := whole
	if active && part.End < whole.End { out.End = part.End }
	return out
}
func forward(a,b span.Range, active bool) span.Range { return apply(a,b,active) }

func Check(items []span.Range, limit int) bool {
	return span.Filter(items,limit,func(selected span.Range) bool {
		if !selected.Valid { panic("not selected") }
		return accepted(selected)
	})
}
func accepted(item span.Range) bool {
	if !item.Valid { panic("not accepted") }
	return item.End > 0
}

func Nested(s span.Range, n int) bool {
	if !s.Ready(n) { return false }
	if s.End <= n { panic(n) }
	return s.End < 100
}

func HasGap(s span.Pair) bool {
	return s.Empty() || s.Start.Empty() || s.End.Empty()
}

type task struct { name string }
func (t *task) run() {
	if t == nil { panic("not initialized") }
	println(t.name)
}
func Call(t *task, next func() int) {
	if t == nil { return }
	t.name = "scheduled"
	schedule(t, next())
}
func schedule(t *task, priority int) { if priority > 1 { t.run() } }

func WithBound(maximum, n int) {
	if n > maximum { return }
	if valid(n,maximum) { println(n) }
}
func valid(count, limit int) bool {
	if count > limit { panic("too large") }
	return count != 0
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`condition "!part.Valid" is always false here; every caller of apply`,
		`when "active" holds and this test fails, "out.End = part.End" leaves the local copy unchanged: "part.End < whole.End"`,
		`"part.End <= whole.End"`,
		`condition "!selected.Valid" is always false here; every caller of the callback to Filter`,
		`condition "!item.Valid" is always false here; every caller of accepted`,
		`condition "s.End <= n" is always false`,
		`left side of || adds nothing to "s.Start.Empty()": "s.Empty()"`,
		`condition "t == nil" is always false here; every caller of run`,
		`condition "count > limit" is always false here; every caller of valid`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestCallbackBoundsStopAtUnknowns(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "unsafe"

func drain(buf *[]int) { *buf = nil }
func consume(items []int) { if len(items) == 0 { println("empty") } }
func scheduled(items []int) { if len(items) == 0 { println("deferred") } }
func captured(items []int) { if len(items) == 0 { println("changed") } }
func save(batch []int) error { if len(batch) == 0 { println("changed") }; return nil }
func Compare(items []int) {
	if len(items) == 0 { return }
	if (func() error { items = nil; return nil })() == save(items) { println("match") }
}
func Aliased(items []int) {
	if len(items) == 0 { return }
	consume(items)
	drain(&items)
	consume(items)
}
func Schedule(items []int) {
	if len(items) == 0 { return }
	scheduled(items)
	defer scheduled(nil)
}
func Concurrent(items []int) {
	start, done := make(chan struct{}), make(chan struct{})
	go func() { <-start; items = nil; close(done) }()
	if len(items) == 0 { close(start); return }
	close(start)
	<-done
	captured(items)
}

type window struct { End int }
type visitor func(window, window) bool
var saved visitor

func escaped(w window, visit visitor) bool {
	saved = visit
	return visit(w, window{End:min(w.End, 7)})
}
func mixed(w, other window, visit visitor) bool {
	return visit(w, window{End:min(other.End, w.End)}) && visit(w,other)
}
func open(w, other window, visit visitor) bool {
	return visit(w,cut(w,other))
}
func cut(w, other window) window {
	end := w.End
	if end == 0 || other.End < end { end = other.End }
	return window{End:end}
}

var enabled bool
func reset() { enabled = false }
func AfterReset(use func(bool)) { if !enabled { return }; reset(); use(enabled) }

type flag bool
func (flag) require(ok flag) { if !ok { panic(1) } }
func ByMethod(v flag, use func(flag)) { flag.require(v, true); use(v) }

type embedded struct{ OK bool }
func (e embedded) require() { if !e.OK { panic(1) } }
type wrapper struct{ embedded; OK bool }
func ByPromotion(w wrapper, use func(wrapper)) { w.require(); use(w) }

func requireValue(v any) { if v == nil { panic(1) } }
func Box(p *int, use func(*int)) { requireValue(p); use(p) }

func requireBool(v bool) int { if !v { panic(1) }; return 0 }
func BySize(v bool, use func(bool)) { _ = unsafe.Sizeof(requireBool(v)); use(v) }

func Visit(c chan int, use func(chan int)) {
	if len(c) != 0 { use(c) }
}
func Fresh(use func(map[int]int)) { use(map[int]int{1:1}) }
func must(ok bool, f func()) { if !ok { panic(1) }; f() }
func Send(ok bool, use func(bool)) { must(ok, func(){ ok=false }); use(ok) }
func Demo(c chan int) {
	enabled = true
	AfterReset(func(v bool) { if !v { println("reset") } })
	ByMethod(false, func(v flag) { if !v { println("receiver") } })
	ByPromotion(wrapper{embedded:embedded{OK:true}}, func(w wrapper) {
		if !w.OK { println("outer") }
	})
	Box(nil, func(p *int) { if p == nil { println("typed nil") } })
	BySize(false, func(v bool) { if !v { println("not evaluated") } })
	Visit(c, func(q chan int) { <-q; if len(q)==0 { println("drained") } })
	Fresh(func(q map[int]int) {
		alias := []map[int]int{q}
		clear(alias[0])
		if len(q)==0 { println("cleared") }
	})
	Send(true, func(v bool) { if !v { println("changed") } })
}

func Run(w, other window, active bool) bool {
	pointerCopy(2, w.End, active)
	pointerCopy(8, other.End, active)
	mutate(2, 2, 2, 2, w.End)
	mutate(8, 8, 8, 8, other.End)
	escaped(w,func(a,b window) bool {
		out := a
		if active && b.End < a.End { out.End = b.End }
		return out.End > 0
	})
	mixed(w,other,func(c,d window) bool {
		out := c
		if active && d.End < c.End { out.End = d.End }
		return out.End > 1
	})
	return open(w,other,func(e,f window) bool {
		out := e
		if active && f.End < e.End { out.End = f.End }
		return out.End > 2
	})
}

func pointerCopy(n, next int, change bool) {
	var s struct{ N int }
	p := &s
	p.N = n
	n++
	if change { s.N = next }
	m := p.N
	if m < 1 { println(m) }
	p.N = 7
	s, fresh := struct{ N int }{next}, next
	if p.N < 1 { println(fresh) }
	type inner struct{ Item struct{ N int } }
	var outer struct{ inner }
	alias := &outer.Item
	alias.N = 7
	outer.inner.Item.N = next
	if alias.N < 1 { println(alias.N) }
}

func mutate(direct, loop, ptr, captured, next int) {
	direct = next
	if direct < 1 { println(direct) }
	for i := 0; i < 2 && loop > 0; i++ {
		if loop > 8 { println(loop) }
		loop = next
	}
	p := &ptr
	*p = next
	if ptr < 1 { println(ptr) }
	change := func() { captured = next }
	alias := change
	alias()
	if captured < 1 { println(captured) }
}

func (w *window) guard() bool {
	if w == nil { return false }
	return w.End > 0
}
func UseGuard(w *window) bool {
	if w != nil { println(w.End) }
	return w.guard()
}

func (w *window) change() bool { w.End++; return true }
func use(w, part window, active bool) window {
	change := part.change
	change()
	out := w
	if active && part.End < w.End { out.End = part.End }
	return out
}
func Edit(w window, n int, active bool) window {
	return use(w, window{End:min(n,w.End)}, active)
}

func Forward(w window, n int, active bool) window {
	return one(w,window{End:min(n,w.End)},active)
}
func one(w, part window, active bool) window { return two(w,part,active) }
func two(w, part window, active bool) window {
	if part.End == 0 { return one(w,window{End:20},active) }
	out := w
	if active && part.End < w.End { out.End = part.End }
	return out
}
`)

	issues := lintInDir(t, tmp)
	if hasIssueKind(issues, "redundant_condition") ||
		hasIssueKind(issues, "redundant_subexpression") ||
		hasIssueKind(issues, "redundant_guard") {
		t.Fatalf(
			"a callback, mutation or recursive call can violate the bound:\n%s",
			joinMessages(issues),
		)
	}
}
