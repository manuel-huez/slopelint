package lint

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRepoDeadCodeRequiresClosedWorld(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

func PublicAPI() {}
`)

	writeFile(t, filepath.Join(tmp, "integration", "smoke_test.go"), "package main\n")

	issues, err := LintRepository(
		t.Context(),
		[]string{allPackagesPattern},
		tmp,
		Options{ClosedWorld: true},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(joinMessages(issues), `exported function "PublicAPI"`) {
		t.Fatalf("a test-only main should not close a library:\n%s", joinMessages(issues))
	}

	writeFile(t, filepath.Join(tmp, "cmd", "app", "main.go"), `package main

func main() {}
`)
	pkgs := loadPackagesForTest(t, tmp)

	openWorld := joinMessages(lintLoadedPackages(pkgs, Options{MaxStates: 32}))
	if strings.Contains(openWorld, `exported function "PublicAPI"`) {
		t.Fatalf("open-world analysis reported exported API dead:\n%s", openWorld)
	}

	pkgs = loadPackagesForTest(t, tmp)

	closedWorld := joinMessages(lintLoadedPackages(pkgs, Options{MaxStates: 32, ClosedWorld: true}))
	if !strings.Contains(closedWorld, `exported function "PublicAPI"`) {
		t.Fatalf("closed-world analysis missed unreachable exported API:\n%s", closedWorld)
	}
}

func TestLintLoadedPackagesPreservesInputOrder(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "a", "a.go"), "package a\n")
	writeFile(t, filepath.Join(tmp, "b", "b.go"), "package b\n")

	pkgs := loadPackagesForTest(t, tmp)
	slices.Reverse(pkgs)

	want := make([]string, len(pkgs))
	for index, pkg := range pkgs {
		want[index] = pkg.ImportPath
	}

	lintLoadedPackages(pkgs, Options{MaxStates: 32})

	got := make([]string, len(pkgs))
	for index, pkg := range pkgs {
		got[index] = pkg.ImportPath
	}

	if !slices.Equal(got, want) {
		t.Fatalf("lintLoadedPackages reordered input: got %q, want %q", got, want)
	}
}

func TestClosedWorldFollowsDiscardedResults(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type counter struct{}
func (counter) measure() (int, bool, error) { return 1, true, nil }
func Forward() (int, bool, error) { return counter{}.measure() }

func forwarded() int { println("effect"); return 0 }
func Pair() (int,int) { return forwarded(),2 }
func Loop(n int) (bool,int) {
	if n<=0 {return true,2}
	return Loop(n-1)
}
func Lookup() (int, bool) { return 1,true }
func callback() int {return 1}
func Both() int {return 2}
func Packet() [8]byte {return [8]byte{}}
func hidden() int {return 3}
func Deferred() (n int) {
	defer func(){ println(n) }()
	return hidden()
}
func nested() int {return 4}
func Closure() int {
	f:=func() int {return nested()}
	println(f())
	return 1
}
func ViaInterface() {
	var c interface{read() int}=counter{}
	println(c.read())
	counter{}.read()
}
func (counter) read() int {return 1}
func Run() {
	fn:=callback
	println(fn(), Both())
	callback()
	Both()
}
`)
	writeTestMain(t, dir, `
	a,_,_:=lib.Forward()
	_,b:=lib.Pair()
	_,c:=lib.Loop(2)
	var _,ok=lib.Lookup()
	println(a,b,c,ok,lib.Deferred(),lib.Closure())
	lib.Run()
	lib.Packet()
	lib.ViaInterface()
`)
	writeFile(t, filepath.Join(dir, "lib", "caller_test.go"), `package lib_test
import (
  "example.com/sample/lib"
  "testing"
  "unsafe"
)
func TestAvailable(t *testing.T) {
	t.Parallel()
	if _, ok, err:=lib.Forward(); !ok || err!=nil {t.Fatal(err)}
	if unsafe.Sizeof(lib.Packet()) != 8 {t.Fatal("wrong packet size")}
}
`)
	writeFile(t, filepath.Join(dir, "lib", "external.go"), `package lib
type fault[T any] struct{v T}
func (e fault[T]) Error() T {return e.v}
func report[T any](v T) fault[T] {return fault[T]{v}}
func via[T any](v T) {report(v)}
func typed() int {return 1}
var _ int=typed()
func linked() int {return 2}
type Host struct{}
func (Host) exportedThroughAlias() int {return 2}
func (counter) local()(int,int){return 1,2}
func init() {
	via("bad")
	linked()
	Host{}.exportedThroughAlias()
	counter{}.local()
	{
		type counter interface{local() int}
		var c counter
		if c!=nil { _=c.local() }
	}
}
`)
	writeFile(t, filepath.Join(dir, "cmd", "app", "alias.go"), `package main
import (
  _ "unsafe"
  "example.com/sample/lib"
)
//go:linkname read example.com/sample/lib.linked
func read() int
//go:linkname readHost example.com/sample/lib.Host.exportedThroughAlias
func readHost(lib.Host) int
func init(){ println(read(),readHost(lib.Host{})) }
`)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(want []string) {
		t.Helper()

		issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var got []string

		for _, issue := range issues {
			if issue.Kind != "unused_result" && issue.Kind != "test_only_result" {
				continue
			}

			if (RuleSeverity(issue.Kind) == SeverityWarning) != (issue.Kind == "test_only_result") {
				t.Errorf("incorrect severity for %s", issue.Kind)
			}

			got = append(got, issue.Kind+" "+issue.Message)
		}

		joined := strings.Join(got, "\n")
		if len(got) != len(want) {
			t.Errorf("want %d results, got %d:\n%s", len(want), len(got), joined)
		}

		for _, part := range want {
			if !strings.Contains(joined, part) {
				t.Errorf("missing %q:\n%s", part, joined)
			}
		}
	}
	want := []string{
		`unused_result result 1 of "Pair"`,
		`unused_result result 1 of "forwarded"`,
		`unused_result result 1 of "Loop"`,
		`unused_result result 1 of "Lookup"`,
		`test_only_result result 1 of "Packet" is used by TestAvailable`,
		`test_only_result result 2 of "measure" is used by TestAvailable`,
		`test_only_result result 2 of "Forward" is used by TestAvailable`,
	}
	check(want)
	check(want)
	writeFile(t, filepath.Join(dir, "cmd", "app", "more.go"), `package main
import "example.com/sample/lib"
func init(){ println(lib.Pair());println(lib.Forward()) }
`)
	check(want[2:5])
}

func TestClosedWorldDistinguishesAssertionsFromDiagnostics(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type Record struct{ Label string }
type printable int
func (printable) String() string { panic("a formatter can fail the test") }
func Count() (int,bool) { return 7,true }
func Read() Record {return Record{"live"}}
func Render() printable {return 1}
func Trace() int {return 1}
func Width() int {return 8}
func Value() int {return 3}
func Discarded() int {return 3}
func Hidden() int {return 8}
func Source() int {return 42}
func Needed() int {return 2}
func Use() (int,int) {
   v:=Source()
   divisor:=Needed()
   return v*2, 8/divisor
}`)
	writeTestMain(t, dir, `
    lib.Count()
    lib.Read()
    lib.Render()
    lib.Trace()
    lib.Value()
    lib.Hidden()
    lib.Use()
    lib.Width()
    _=lib.Discarded()>2
`)
	writeFile(t, filepath.Join(dir, "lib", "reader_test.go"), `package lib_test
import ("testing";"fmt";"example.com/sample/lib")
type custom struct{t *testing.T}
func (c custom) Format(s fmt.State,verb rune){
    if n,_:=s.Width();n!=8{c.t.Error(n)}
}
func TestCheck(t *testing.T){
    count,ok:=lib.Count()
    if !ok || count != 7 {t.Fatalf("count=%v",count)}
    row:=lib.Read()
    if row.Label!="live" {t.Fatal(row.Label)}
    held:=lib.Trace()
    t.Log(held)
    if !ok {t.Fatalf("diagnostic %d",held)}
    t.Log(lib.Render())
    t.Logf("%*v",lib.Width(),custom{t})
    other:=lib.Value()
    _=other>2
    missing:=lib.Hidden()
    accept(t,missing)
}
func accept(t *testing.T,v int){if v==0 {t.Fatal(v)}}`)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func() string {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var rows []string

		for _, issue := range issues {
			rows = append(rows, issue.Kind+" "+issue.Message)
		}

		return strings.Join(rows, "\n")
	}

	got := check()
	for _, text := range []string{
		"rejects result 1 of Count = 0", "rejects result 2 of Count = false",
		`rejects result 1 of Read.Label = ""`,
		`test_only_result result 1 of "Width"`, `test_only_result result 1 of "Render"`, `test_only_result result 1 of "Hidden"`,
		`unasserted_result result 1 of "Trace"`, `unasserted_result result 1 of "Value"`,
		`unused_result result 1 of "Discarded"`, `unused_result result 1 of "Source"`, `unused_result result 1 of "Use"`,
	} {
		if !strings.Contains(got, text) {
			t.Errorf("missing %s in:\n%s", text, got)
		}
	}

	if strings.Contains(got, `of "Needed"`) || RuleSeverity("unasserted_result") != SeverityError {
		t.Fatalf("misclassified production use or severity:\n%s", got)
	}

	removeRepoAnalysisResultsForTest(t, opts.cacheDir)

	var behaviorHit bool

	opts.CacheHitHook = func(name string) {
		if name == repoBehaviorCacheHitName {
			behaviorHit = true
		}
	}

	if next := check(); next != got || !behaviorHit {
		t.Fatalf("behavior cache hit %v, result evidence:\n%s", behaviorHit, next)
	}

	writeFile(t, filepath.Join(dir, "lib", "extra_test.go"), `package lib_test
import ("testing";"example.com/sample/lib")
func TestTrace(t *testing.T){if lib.Trace()!=1{t.Error("wrong value")}}`)

	if next := check(); strings.Contains(next, `unasserted_result result 1 of "Trace"`) ||
		!strings.Contains(next, "extra_test.go:3 rejects result 1 of Trace = 0") {
		t.Fatalf("test change failed to replace diagnostic-only evidence:\n%s", next)
	}
}
