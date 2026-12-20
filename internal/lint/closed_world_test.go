package lint

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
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

func TestClosedWorldFollowsConstantResults(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	reader := filepath.Join(dir, "lib", "read.go")

	const source = `package lib
import ("runtime";"math/bits")
const platform = runtime.GOOS
type machine uint
const word = int(^machine(0)>>63)
func NamedWidth()int {println("word");return word}
func DirectWidth()int {println("direct");return int(^uintptr(0)>>63)}
func Platform() bool { println("checking");return platform=="darwin" }
func ForwardPlatform() bool { return Platform() }
func Width() int { println("word");return bits.UintSize }
func DifferentWidth() error {if bits.UintSize==32 {return &fault{}};return nil}
func Emit() (int,error) {
    show:=func() int{return bits.UintSize}
    println(show())
    return bits.UintSize,nil
}
func Permit(n int) (int,bool) { println(n);return n+1,true }
type fault struct{}
func (*fault) Error() string { return "failed" }
func Read(n int) (int,error) {
	if n<0 { return n,nil }
	println(n)
	return n+1,nil
}
func Grant(n *int) bool { *n++; return true }
func Label() string {return "ok"}
func Boxed(n int) error { if n<0 {return nil}; return (*fault)(nil) }
func Deferred() (err error) {
	defer func(){err=&fault{}}()
	return nil
}
func Recovered(n int) bool {
	defer func(){recover()}()
	println(1/n)
	return true
}
func Callback() error { println("effect");return nil }
func Indirect(fn func() error) error { return fn() }
func Recursive(n int) error { if n<0 { return nil }; return Recursive(n-1) }
func GeneratedUse() bool { println("called by generated code");return true }
func Unevaluated() bool { panicOnCall();return true }
func panicOnCall(){panic("must not run")}
func start() bool { println("initialize");return true }
var Started = start()
`
	writeFile(t, reader, source)
	writeFile(
		t,
		filepath.Join(dir, "lib", "generated.go"),
		`// Code generated by fixture. DO NOT EDIT.
package lib
var Cached = GeneratedUse()
`,
	)
	writeFile(t, filepath.Join(dir, "cmd", "app", "main.go"), `package main
import ("example.com/sample/lib";"unsafe")
func reconcile(n int) error {
	v,err:=lib.Read(n)
	if err!=nil { return err }
	println(v)
	return nil
}
func main(){
	n:=1
	if err:=reconcile(n);err!=nil { panic(err) }
	println(lib.Grant(&n),lib.Label(),lib.Boxed(n),lib.Deferred(),lib.Recovered(n))
	println(lib.Callback(),lib.Indirect(lib.Callback),lib.Recursive(n))
	println(lib.Started, lib.Cached, lib.GeneratedUse())
	println(lib.ForwardPlatform())
	println(unsafe.Sizeof(lib.Unevaluated()))
    println(lib.Width(),lib.DifferentWidth(),lib.NamedWidth(),lib.DirectWidth())
    _,err:=lib.Emit()
    if err!=nil{panic(err)}
    _,ok:=lib.Permit(n)
    if !ok{panic("denied")}
}
`)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(want ...string) string {
		t.Helper()

		issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var got []string

		for _, issue := range issues {
			if issue.Kind == constantResultKind {
				if RuleSeverity(issue.Kind) != SeverityError {
					t.Errorf("constant result should block")
				}

				got = append(got, issue.Message)
			}
		}

		if len(got) != len(want) {
			t.Fatalf("expected %d constant results, got %q", len(want), got)
		}

		for _, fragment := range want {
			if !strings.Contains(strings.Join(got, "\n"), fragment) {
				t.Errorf("missing %q in %q", fragment, got)
			}
		}

		return strings.Join(got, "\n")
	}

	const (
		grant  = `result 1 of "Grant" is always true`
		start  = `result 1 of "start" is always true`
		emit   = `result 2 of "Emit" is always nil`
		permit = `result 2 of "Permit" is always true`
	)

	messages := check(
		grant,
		start,
		emit,
		permit,
		`result 2 of "Read" is always nil`,
		`result 1 of "reconcile" is always nil`,
	)
	for _, loc := range []string{"main.go:11", "main.go:19", "main.go:21"} {
		if !strings.Contains(messages, "branch body at "+loc+" cannot run") {
			t.Errorf("expected branch in main at %s, got:\n%s", loc, messages)
		}
	}

	writeFile(t, reader, strings.Replace(source, "return n,nil", "return n,&fault{}", 1))
	check(grant, start, emit, permit)

	writeFile(
		t,
		filepath.Join(dir, "lib", "generated_test.go"),
		`// Code generated by fixture. DO NOT EDIT.
package lib
var n int
var granted = Grant(&n)
`,
	)
	check(start, emit, permit)
}

func TestClosedWorldFollowsArgumentsIntoCallerErrors(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	reader := filepath.Join(dir, "lib", "read.go")

	const source = `package lib
import "errors"
func Read(limit int) (int,error) {
    if limit <= 0 || limit > 100 {
        println("rejected")
        return 0,badLimit()
    }
    println(limit)
    return limit+1,nil
}
func badLimit()error{return errors.New("bad limit")}
type text[K any] struct{value string}
func (s text[K]) empty() bool{return s.value==""}
type Option struct{text[int]}
func Apply(opt Option) error {
    if !opt.empty() && check() {return errors.New("unsupported")}
    return nil
}
func check()bool{return external}
var external bool
`
	writeFile(t, reader, source)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import ("errors";"example.com/sample/lib";"runtime";"unsafe")
func run(size int) error {
    n,err:=lib.Read(size)
    if err==nil{println(n)}; if err!=nil || n<1{println(n)}
    if err!=nil {return errors.New("read failed")}
    println(n)
    return nil
}
func throughCallback(n int) {println(n)}
func registered(n int){throughCallback(n)}
func changed(n int){println(n)}
func replace(n int){n=counter; changed(n)}
func flush(final bool){if final{println("done")}else{panic("unexpected")}}
var counter int
func localOS(os string){println(os)}
func hostOS(os string){println(os)}
func width(n uintptr){println(n)}
const (host = runtime.GOOS; inherited)
func system(os string){println(os)}
func instantiate[T any](prefix int, v T){println(prefix,v)}
func logValues(prefix string, values ...int){println(prefix,len(values))}
type file struct{}
func (file) log(prefix string,values ...int){println(prefix,len(values))}
func main(){
    const platform=runtime.GOOS
    println(run(64),lib.Apply(lib.Option{}))
    f:=registered
    registered(64)
    f(0)
    replace(64)
    flush(true)
    localOS(platform)
    hostOS(inherited)
    width(unsafe.Sizeof(counter))
    system("`+runtime.GOOS+`")
    instantiate(3,"a")
    instantiate(4,5)
    logValues("",42)
    logValues("",1,2)
    file.log(file{},"x",3)
}`)
	test := filepath.Join(dir, "main_test.go")

	const scenario = `package main
import ("runtime";"testing")
const target = runtime.GOOS
func TestRead(t *testing.T){
    system(target)
    if run(64)!=nil {t.Fatal("valid limit failed")}
}
`
	writeFile(t, test, scenario)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(want ...string) string {
		t.Helper()

		issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var messages []string

		for _, issue := range issues {
			if slices.Contains(
				[]string{"api_overkill", constantResultKind, "bool_mode_param"},
				issue.Kind,
			) {
				messages = append(messages, issue.Message)
			}
		}

		if len(messages) != len(want) {
			t.Fatalf("expected %d fixed arguments or results, got %q", len(want), messages)
		}

		for _, fragment := range want {
			if !strings.Contains(strings.Join(messages, "\n"), fragment) {
				t.Errorf("missing %q in %q", fragment, messages)
			}
		}

		return joinMessages(issues)
	}

	common := []string{
		`parameter "opt" of "Apply" always receives Option{}`,
		`result 1 of "Apply" is always nil`,
		`parameter "prefix" of "logValues" always receives ""`,
		`parameter "n" of "replace" always receives 64`,
		`parameter "final" of "flush" always receives true`,
	}
	fixed := slices.Concat(common, []string{
		`parameter "size" of "run" always receives 64`,
		`parameter "limit" of "Read" always receives 64`,
		`result 1 of "Read" is always 65`,
		`result 2 of "Read" is always nil`,
		`result 1 of "run" is always nil`,
	})

	findings := check(fixed...)
	for _, loc := range []string{"read.go:5-6", "main.go:6", "read.go:16", "main.go:14"} {
		if !strings.Contains(findings, "branch body at "+loc+" cannot run") {
			t.Errorf("wrong branch for %s:\n%s", loc, findings)
		}
	}

	// A test changes the input domain in the caller's package. Both
	// signatures and both error findings must change on cache replay.
	writeFile(t, test, scenario+`func TestRejectEmptyLimit(t *testing.T){
    if run(0)==nil {t.Fatal("accepted empty limit")}
}`)

	findings = check(common...)
	if strings.Count(findings, "branch body at ") != 2 {
		t.Fatalf("caller change left stale branches:\n%s", findings)
	}

	// Applying a simplification can leave a private helper without a
	// production caller. The cached follow-up scan must see it.
	writeFile(t, test, scenario)

	before, _, _ := strings.Cut(source, "    if limit <=")
	_, after, _ := strings.Cut(source, "    println(limit)")
	writeFile(t, reader, before+"    println(limit)"+after)

	findings = check(fixed...)
	if !strings.Contains(findings, `"badLimit" is never used by production code`) ||
		strings.Contains(findings, "branch body at main.go:5") {
		t.Fatalf("wrong follow-up after branch removal:\n%s", findings)
	}
}

func TestClosedWorldDistinguishesAssertionsFromDiagnostics(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import "time"
type Record struct{ Label string }
type View Record
func (v View) Record() Record {return Record(v)}
func Load() View {return View{"x"}}
type Code int
func (c Code) Number() int {return int(c)}
type Composite struct{Label string;Code}
func Nested() Composite {return Composite{"foo",11}}
type Dated struct{time.Time}
func Wrapper() Dated {return Dated{time.Now()}}
type Stamp time.Time
func (s Stamp) Time() time.Time {return time.Time(s)}
func (s Stamp) Day() time.Time {return time.Time(s).Truncate(24*time.Hour)}
func When()(Stamp,bool){return Stamp(time.Now()),true}
func Self() Stamp{return Stamp(time.Now())}
func Truncated() Stamp{return Stamp(time.Now())}
func Size() int{return 3}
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
    lib.When()
    lib.Self()
    lib.Truncated()
    lib.Size()
    lib.Load()
    lib.Nested()
    lib.Wrapper()
    _=lib.Discarded()>2
`)
	writeFile(t, filepath.Join(dir, "lib", "reader_test.go"), `package lib_test
import ("testing";"fmt";"time";"example.com/sample/lib")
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
    want:=time.Date(2030,1,1,0,0,0,0,time.UTC)
    seen,valid:=lib.When()
    if !valid||!seen.Time().Equal(want){ t.Fatal(seen) }
    a:=lib.Self()
    if !a.Time().Equal(a.Time()){ t.Fatal(a) }
    if !want.Equal(lib.Truncated().Day()){ t.Fatal("wrong day") }
    expected:=want.Day()
    if lib.Size()!=expected{t.Error("wrong size")}
    var empty lib.Record
    if lib.Load().Record()==empty{t.Fatal("empty record")}
    project:=lib.Composite.Number
    if project(lib.Nested())!=11{t.Error("wrong number")}
    compare:=lib.Dated.Equal
    if !compare(lib.Wrapper(),want){t.Error("wrong date")}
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
			rows = append(rows, RuleSeverity(issue.Kind)+" "+issue.Kind+" "+issue.Message)
		}

		return strings.Join(rows, "\n")
	}

	got := check()
	for _, text := range []string{
		"rejects result 1 of Count = 0", "rejects result 2 of Count = false",
		`rejects result 1 of Read.Label = ""`,
		"requires result 1 of When to match the instant from time.Date",
		"requires result 1 of Size to match the value from (time.Time).Day",
		`result 1 of "Nested" is used by TestCheck but no production caller reads it. Discarded in main`,
		`test_only_result result 1 of "Width"`, `test_only_result result 1 of "Render"`, `test_only_result result 1 of "Hidden"`,
		`error unasserted_result result 1 of "Trace"`, `error unasserted_result result 1 of "Value"`,
		`unused_result result 1 of "Discarded"`, `unused_result result 1 of "Source"`, `unused_result result 1 of "Use"`,
	} {
		if !strings.Contains(got, text) {
			t.Errorf("missing %s in:\n%s", text, got)
		}
	}

	if strings.Contains(got, `of "Needed"`) {
		t.Fatalf("misclassified production use:\n%s", got)
	}

	if strings.Count(got, "to match the instant") != 1 {
		t.Fatalf("comparison with self or a truncated timestamp is inconclusive:\n%s", got)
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
func TestTrace(t *testing.T){if lib.Trace()>=2{t.Error("wrong value")}}`)

	if next := check(); strings.Contains(next, `unasserted_result result 1 of "Trace"`) ||
		!strings.Contains(next, "extra_test.go:3 rejects result 1 of Trace = 2") {
		t.Fatalf("test change failed to replace diagnostic-only evidence:\n%s", next)
	}
}

func TestClosedWorldDuplicateTestCases(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`for _,n:=range []int{1,2}{println(lib.Score(n),lib.Next(n),lib.Double(n))}
for _,s:=range []string{"a","v:a","v:b"}{println(lib.Token(s));a,b,err:=lib.Parse(s);println(a,b,err,lib.Bad())}`,
	)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import ("errors";"strings")
func Bad()error{return errors.New("bad")}
func Parse(s string)(int,int,error){
 if s==""{return 0,0,errors.New("missing token")}
 return len(s),len(s)+1,nil
}
func Token(s string) string {if !strings.HasPrefix(s,"v:"){return ""};return s}
type Word [1+int(^uint(0)>>63)]byte
var counter int
func Next(n int)int{counter++;return Score(n)+counter}
func Double(n int)int{return n+n}
func Score(n int)int{if n>0{return Double(n)};return 0}
`)

	tests := `package lib_test
import("testing";"example.com/sample/lib";"time";"math";"strings")
const (month time.Month = time.January; otherMonth)
const (first=int(otherMonth);same)
const architecture=1+(math.MaxInt>>62)
type alias=PlatformBits
const (wordZero alias = 0;repeatedZero)
const fromType=1+int(^repeatedZero>>63)
func TestExact(t *testing.T){t.Parallel();if got:=lib.Score(same);got!=2{t.Fatalf("got %d",got)}}
func check(t *testing.T,n,want int){t.Helper();result:=lib.Score(n);if result!=want{t.Fatalf("bad result %d",result)}}
func TestCopy(t *testing.T){check(t,1,2)}
func TestStricter(t *testing.T){check(t,1,2);if lib.Score(1)==0{t.Fatal("zero")}}
func TestDifferent(t *testing.T){check(t,2,4)}
func TestThreshold(t *testing.T){if lib.Score(1)<2{t.Fatalf("too small")}}
func TestPlatform(t *testing.T){check(t,int(^uint(0)>>63),2)}
func TestArch(t *testing.T){for _,n:=range []int{1,2,architecture}{if lib.Double(n)==0{t.Error("zero")}}}
func TestWordType(t *testing.T){for _,n:=range []int{1,2,fromType}{if lib.Double(n)==0{t.Error("zero")}}}
func TestBuild(t *testing.T){for _,n:=range []int{1,2,buildNumber}{if lib.Double(n)==0{t.Error("zero")}}}
func TestLength(t *testing.T){check(t,len(lib.Word{}),4)}
func TestPlatformRows(t *testing.T){for _,tc:=range []struct{n int}{{1},{int(^uintptr(0)>>63)}}{if lib.Double(tc.n)==0{t.Error("zero")}}}
func TestRows(t *testing.T){
 for _,tc:=range []struct{name string;n,want int}{{"first",3,6},{"second",3,6},{"third",4,8}}{
  t.Run(tc.name,func(t *testing.T){if lib.Double(tc.n)!=tc.want{t.Error("wrong value")}})
 }
}
func TestScalar(t *testing.T){for _,n:=range []int{8,8}{t.Run("scalar",func(t *testing.T){if lib.Double(n)!=16{t.Fatal("value")}})}}
func TestTokens(t *testing.T){
 for _,s:=range []string{"v:a","v:a"}{
  ok,other:=strings.Contains(lib.Token(s),"a"),"v:b"
  if !ok||len(lib.Token(other))==0{t.Error("empty")}
 }
}
func TestEager(t *testing.T){
 ok,b:=strings.Contains(lib.Token("v:a"),"a"),lib.Token("v:b")
 if !ok||len(b)==0{t.Error("empty")}
}
func TestLibrary(t *testing.T){for _,s:=range []string{"a","a"}{if len(s)==0||!strings.Contains(s,"a"){t.Error("empty")}}}
func TestMissing(t *testing.T){
 for _,s:=range []string{"",""}{if _,_,err:=lib.Parse(s);err==nil{t.Errorf("want error, got %v",err)}}
}
func TestLeft(t *testing.T){if n,_,err:=lib.Parse("v:a");err!=nil||n<1{t.Fatal(err)}}
func TestRight(t *testing.T){if _,n,err:=lib.Parse("v:a");err!=nil||n<1{t.Fatal(err)}}
func TestOrder(t *testing.T){for i,n:=range []int{5,5}{if lib.Double(n)<i{t.Fatal("low")}}}
func TestUseName(t *testing.T){t.Run("a",func(t *testing.T){check(t,len(t.Name()),9)});t.Run("b",func(t *testing.T){check(t,len(t.Name()),9)})}
func TestSkip(t *testing.T){t.Skip("platform");check(t,1,2)}
func TestFiltered(t *testing.T){for _,n:=range []int{1,1}{if n==1{check(t,n,2)}}}
`

	writeFile(
		t,
		filepath.Join(dir, "lib", "width_"+runtime.GOARCH+"_test.go"),
		`package lib_test
import ("testing";"example.com/sample/lib")
const buildNumber=2
type PlatformBits uint64
func TestTargetOnly(t *testing.T){if lib.Double(1)!=2{t.Fatal("target")}}
`,
	)
	writeFile(
		t,
		filepath.Join(dir, "lib", "other_test.go"),
		"//go:build !"+runtime.GOARCH+"\n\npackage lib_test\nconst buildNumber=3\ntype PlatformBits uint32\n",
	)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(src string, want int) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "lib", "workflow_test.go"), src)

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var messages []string

		for _, issue := range issues {
			if issue.Kind == "duplicate_test_case" {
				messages = append(messages, issue.Message)
			}
		}

		if len(messages) != want || RuleSeverity("duplicate_test_case") != SeverityError {
			t.Fatalf("duplicates %v want %d\n%s", messages, want, joinMessages(issues))
		}

		if want > 0 {
			for _, name := range []string{"TestCopy", "TestExact", "TestRows row 1", "TestRows row 2", "TestMissing row 2"} {
				if !strings.Contains(strings.Join(messages, " "), name) {
					t.Fatalf("missing %s in %v", name, messages)
				}
			}
		}
	}
	check(tests, 5)

	changed := strings.Replace(tests, "check(t,1,2)", "check(t,0,0)", 1)
	changed = strings.Replace(changed, "[]int{8,8}", "[]int{8}", 1)
	changed = strings.Replace(changed, `"v:a","v:a"`, `"v:a","v:aa"`, 1)
	changed = strings.Replace(changed, `[]string{"",""}`, `[]string{""}`, 1)
	check(strings.Replace(changed, `"second",3,6`, `"second",5,10`, 1), 0)

	opts.BranchReport = new(observe.Report)

	check(`package lib_test
import("testing";"example.com/sample/lib")
func TestReplay(t *testing.T){for _,n:=range []int{2,2}{if lib.Next(n)<4{t.Fatal("low")}}}
func TestSameError(t *testing.T){a,b:=lib.Bad(),lib.Bad();if a==a{t.Fatal(b)}}
func TestDifferentErrors(t *testing.T){a,b:=lib.Bad(),lib.Bad();if a==b{t.Fatal(b)}}
func len(s string)int{return lib.Next(1)}
func TestShadow(t *testing.T){
 for _,s:=range []string{"v:a","v:a"}{if len(lib.Token(s))<1{t.Error("short")}}
}
`, 0)

	r := opts.BranchReport

	got := [4]int{r.Tests, r.IndexedTests, r.IndexedCases, r.UnverifiedMatches}
	if want := [4]int{5, 3, 4, 1}; got != want {
		t.Fatalf("tests, indexed tests, cases and unverified matches = %v, want %v", got, want)
	}
}

func TestClosedWorldFollowsStringRanges(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,s:=range []string{"","é#","26"}{
 println(lib.Ready(s),lib.Starts(s),lib.Weight(s,true),lib.Weight(s,false),lib.Swap(s),lib.Mutable(s),lib.Narrow(len(s)))
}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func find(s string)int{for i,c:=range s{if c=='#'{return i}};return -1}
func Ready(s string)int{if find(s)==2{return 1};return 0}
func first(s string)int{for _,c:=range s{return int(c)};return -1}
func Starts(s string)int{if first(s)=='é'{return 1};return 0}
type options struct{wide bool;base,rounds int}
func weight(s string,cfg options)int{
 n:=1
 if cfg.wide{n=2}
 for i,c:=range s{
  cfg.rounds++
  v:=int(c-'0')
  if i%2==1{v*=2}
  n+=v/10+v%10
 }
 return n+cfg.base
}
func Weight(s string,wide bool)int{if weight(s,options{wide:wide,base:3})==10{return 1};return 0}
func Swap(s string)int{
 a,b:=1,2
 for _,c:=range s{
  if c=='-'{continue}
  if c=='!'{break}
  a,b=b,a
 }
 if a==1{return 7}
 return 8
}
func Mutable(s string)int{
 var cfg options
 for range s{cfg.base++}
 if cfg.base>1{return 1}
 return 0
}
func Narrow(n int)int{if int8(n)==0{return 1};return 0}
`)
	writeFile(t, filepath.Join(dir, "lib", "workflow_test.go"), `package lib_test
import("testing";"example.com/sample/lib")
func TestOffset(t *testing.T){for _,s:=range []string{"é#","az#"}{if lib.Ready(s)!=1{t.Fatal("byte offset")}}}
func TestStart(t *testing.T){if lib.Starts("é")!=1||lib.Starts("")!=0{t.Fatal("initial")}}
func TestSeed(t *testing.T){if lib.Weight("26",true)!=1||lib.Weight("26",false)!=0{t.Fatal("weight")}}
func TestPair(t *testing.T){if lib.Swap("-é!a")!=8||lib.Swap("ab")!=7{t.Fatal("swap")}}
func TestUnknown(t *testing.T){
 if lib.Mutable("ab")!=1{t.Error("written field")}
 if lib.Narrow(256)!=1{t.Error("truncation")}
}
`)

	report := new(observe.Report)

	issues, err := LintRepository(
		t.Context(),
		nil,
		dir,
		Options{ClosedWorld: true, BranchReport: report},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	var gaps, tests []string

	for _, issue := range issues {
		if issue.Kind == untestedBranchKind {
			gaps = append(gaps, strings.Split(issue.Message, "\"")[1])
		}
	}

	for _, edit := range report.Changes {
		for _, check := range edit.Checks {
			if check.Baseline == "passes" {
				tests = append(tests, check.Test[strings.LastIndexByte(check.Test, '.')+1:])
			}
		}
	}

	slices.Sort(tests)

	tests = slices.Compact(tests)
	// Neither check in TestUnknown has a proved baseline.
	if report.Assertions-report.Evaluated != 2 || !slices.Equal(gaps, []string{"Ready"}) ||
		!slices.Equal(tests, []string{"TestOffset", "TestPair", "TestSeed", "TestStart"}) {
		t.Fatalf("untested %v, rejecting tests %v, report %+v", gaps, tests, report)
	}
}
