package lint

import (
	"path/filepath"
	"testing"
)

func TestDeadCodeJudgesFieldReadsAndWrites(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
)

type reader struct {
	hook    func() int
	cleared *int
	count   int
	tag     string
	items   []int
	sink    fmt.Stringer
	seen    map[int]bool
	testSet int
	scratch int
	observable int
}

type printed struct{ note string }

type decoded struct{ value int }

type keyed struct{ id int }

type stored struct{ note string }

type box struct{ v any }

type stringer struct{}

func (stringer) String() string { return "" }

func Use(data []byte) int {
	r := &reader{tag: "x"}
	r.cleared = nil
	r.count++
	r.items = append(r.items, 1)
	r.sink = stringer{}

	total := r.local()
	if r.hook != nil {
		total += r.hook()
	}

	if r.cleared != nil {
		total += *r.cleared
	}

	var kept []int
	kept, r.seen = filter(r.seen, kept)
	total += len(kept) + describe(r) + r.testSet

	fmt.Println(printed{note: "n"})

	var d decoded
	_ = decode(data, &d)
	total += d.value

	total += len(map[keyed]int{{id: 1}: 1})
	_ = keep(&stored{note: "n"}).v.(*stored)

	return total
}

func (r *reader) local() int {
	r.scratch = 2
	r.observable = 3

	return r.scratch * r.observable
}

func describe(r *reader) int { return len(r.sink.String()) }

func filter(seen map[int]bool, kept []int) ([]int, map[int]bool) { return kept, seen }

func decode(data []byte, v any) error { return json.Unmarshal(data, v) }

func keep(v any) box { return box{v: v} }

type row struct{ n int }

type ret struct{ n int }

type held struct{ n int }

type sent struct{ n int }

type circle struct{ r int }

type plain struct{ n int }

type plainBox struct{ p plain }

type target struct{ value int }

type cfg struct {
	win   bool
	debug bool
	off   bool
}

type semver struct{ major int }

type Version struct{ parts semver }

type resettable struct{ tmp int }

type namer struct{ name string }

type testDecoded struct{ value int }

type reported struct{ value int; buf [4]byte; written mutating }

type mutating int
func (v *mutating) String() string { *v = 42; return "logged" }

type customLog struct{ value int }

type shape interface{ area() int }

func (c circle) area() int { return 0 }

const buildDebug = false

func Parse() Version { return Version{parts: semver{major: 1}} }

func Probe(w io.Writer, data []byte, rest []any) int {
	emit(w, row{n: 1}, rest...)
	fmt.Fprintln(w, result(), box{v: held{n: 4}})

	ch := make(chan any, 1)
	ch <- sent{n: 5}
	show(w, circle{r: 2})
	_ = plainBox{p: plain{n: 1}}

	var t target
	var decodeInto any = &t
	_ = json.Unmarshal(data, decodeInto)

	c := &cfg{debug: buildDebug}
	c.win = runtime.GOOS == "windows"
	c.off = false

	var r resettable
	var n namer

	return t.value + len(n.getter("x")()) + r.reuse() + decodedValue(testDecoded{}) +
		boolInt(c.win || c.debug || c.off) + len(ch)
}

func emit(w io.Writer, first any, rest ...any) { fmt.Fprintln(w, first, rest) }

func result() any { return ret{n: 1} }

func show(w io.Writer, s shape) { fmt.Fprintf(w, "%+v", s) }

func (r *resettable) reuse() int {
	r.tmp = 2
	r.reset()

	return r.tmp
}

func (r *resettable) reset() { *r = resettable{} }

func (n *namer) getter(name string) func() string {
	n.name = name

	return func() string { return n.name }
}

func decodedValue(d testDecoded) int { return d.value }

func ReportedValue(r reported) int { return r.value + int(r.buf[0]) + int(r.written) }

func CustomLogValue(c customLog) int { return c.value }

func boolInt(ok bool) int {
	if ok {
		return 1
	}

	return 0
}
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import (
	"encoding/json"
	"testing"
)

func logElsewhere(t testing.TB) {
	t.Logf("%v", []customLog{{}})
}

func TestReader(t *testing.T) {
	if (reader{testSet: 1}).testSet != 1 {
		t.Fatal("testSet")
	}

	var r reader
	r.local()
	if r.observable != 3 {
		t.Fatal("lost value")
	}

	var d testDecoded
	var result reported
	t.Logf("decode: %v, %v", json.Unmarshal([]byte("{}"), &d), []reported{result})
	t.Logf("%p %v %v", &result.value, result.buf[:], &result.written)
}
`)

	requireDeadCode(t, tmp, []string{
		`"reader.sink"`,
		`"reader.seen"`,
		`"reader.testSet"`,
		`"reader.observable"`,
		`"printed.note"`,
		`"decoded.value"`,
		`"keyed.id"`,
		`"stored.note"`,
		`"row.n"`,
		`"ret.n"`,
		`"held.n"`,
		`"sent.n"`,
		`"circle.r"`,
		`"target.value"`,
		`"cfg.win" is never set`,
		`"cfg.debug" is never set`,
		`"semver.major"`,
		`"resettable.tmp"`,
		`"namer.name"`,
		`"testDecoded.value"`,
		`"customLog.value"`,
		`"reported.written" is never set`,
	}, []string{
		`field "reader.hook" is never set, so it is always the zero value`,
		`field "reader.cleared" is never set`,
		`field "reported.value" is never set`,
		`field "reported.buf" is never set`,
		`field "reader.count" is set but never read by production code`,
		`field "reader.tag" is set but never read`,
		`field "reader.items" is set but never read`,
		`field "plain.n" is set but never read`,
		`field "cfg.off" is never set`,
		`field "reader.scratch" is used only in local, which sets it before reading it`,
	})
}
