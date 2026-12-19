package lint

import (
	"path/filepath"
	"runtime"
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

func TestClosedWorldFollowsConstantResults(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	reader := filepath.Join(dir, "lib", "read.go")

	const source = `package lib
import ("runtime";"math/bits")
const platform = runtime.GOOS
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
    println(lib.Width(),lib.DifferentWidth())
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
			if issue.Kind == "constant_result" {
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
				[]string{"api_overkill", "constant_result", "bool_mode_param"},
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
func TestTrace(t *testing.T){if lib.Trace()!=1{t.Error("wrong value")}}`)

	if next := check(); strings.Contains(next, `unasserted_result result 1 of "Trace"`) ||
		!strings.Contains(next, "extra_test.go:3 rejects result 1 of Trace = 0") {
		t.Fatalf("test change failed to replace diagnostic-only evidence:\n%s", next)
	}
}

func TestClosedWorldComparesChoicesWithLengthChecks(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `println(len(lib.Resolve([]lib.Plan{{Rows:[]int{1}}}).Rows))`)
	writeFile(t, filepath.Join(dir, "filter", "rows.go"), `package filter
func Keep(rows []int) []int{
    var kept []int
    for _,v:=range rows {
        if v>0 {kept=append(kept,v)}
    }
    return kept
}`)
	production := filepath.Join(dir, "lib", "lib.go")
	chooser := `package lib
import "example.com/sample/filter"
type Plan struct{ Reads,Rows []int }
type Output struct{ Rows []int }
func Resolve(options []Plan) Output {
    which:=choose(options)
    return Output{Rows:filter.Keep(which.Rows)}
}
func choose(options []Plan) Plan {
    selected:=options[0]
    best:=weight(selected)
    for _,opt:=range options[1:] {
        if best==0{break}
        if n:=weight(opt);n<best{selected=opt;best=n}
    }
    return selected
}
func weight(opt Plan) int{return cost(opt)}
func cost(opt Plan)int {
    if len(opt.Reads)==0{return 0}
    misses:=0
    for _,id:=range opt.Reads {
        if missing(id){misses++}
    }
    return misses
}
func missing(id int)bool{return id<0}
`
	writeFile(t, production, chooser)

	fixture := `package lib_test
import("testing"; "example.com/sample/lib")
func TestResolve(t *testing.T){
    options:=[]lib.Plan{
        {Reads:[]int{-1},Rows:[]int{1}},
        {Reads:[]int{1,2},Rows:[]int{2,3}},
    }
    got:=lib.Resolve(options)
    if len(got.Rows)!=2{t.Fatal(got)}
}`
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}

	check := func(source string, bound, capSame bool) string {
		t.Helper()
		writeFile(t, filepath.Join(dir, "lib", "resolve_test.go"), source)

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		messages := joinMessages(issues)
		if !hasIssueKind(issues, "test_only_input") ||
			strings.Contains(
				messages,
				"requires len(Resolve.Rows) = 2. Forcing cost to return 0 after its work limits that length to 1",
			) != bound ||
			strings.Contains(messages, "Capping the result at 1 keeps the same option") != capSame {
			t.Fatalf("want bound=%v same choice=%v, got:\n%s", bound, capSame, messages)
		}

		return messages
	}
	if msg := check(
		fixture,
		true,
		true,
	); !strings.Contains(
		msg,
		"code at lib.go:21-25 cannot run if the field is always zero in production",
	) {
		t.Fatalf("missing conditional cost range alongside the assertion:\n%s", msg)
	}
	// Two misses versus one. Capping the score makes this a tie and
	// selects the first option, which has too few rows.
	different := strings.Replace(fixture, "{-1}", "{-1,-2}", 1)
	different = strings.Replace(different, "{1,2}", "{-1,2}", 1)

	_, later, _ := strings.Cut(different, "func TestResolve")

	msg := check(fixture+"\nfunc TestTies"+later, true, false)
	if !strings.Contains(msg, "Capping cost at 1 limits that length to 1") {
		t.Fatalf("missed the stronger assertion in the second test:\n%s", msg)
	}

	// Test cases often start after setup checks or inside a subtest.
	// Only the callback passed to testing.T.Run supplies evidence.
	nested := fixture + `
func TestSubtests(t *testing.T) {
    for _,name:=range []string{"scores"}{
        t.Run(name,func(t *testing.T){
            t.Log(name)
            t.Run("ties",func` + later + `)
        })
    }
}`
	check(strings.Replace(nested, `t.Run("ties",func`, `_=(func`, 1), true, true)
	benchmark := strings.NewReplacer("TestSubtests", "BenchmarkScores", "*testing.T", "*testing.B").
		Replace(nested[len(fixture):])
	check(fixture+benchmark, true, true)

	if msg = check(
		nested,
		true,
		false,
	); !strings.Contains(
		msg,
		"Capping cost at 1 limits that length to 1",
	) {
		t.Fatalf("missed the stronger assertion in a subtest:\n%s", msg)
	}

	check(
		strings.Replace(fixture, "options:=", "if testing.Short(){return};options:=", 1),
		true,
		true,
	)
	check(
		strings.Replace(fixture, "got:=", "if testing.Short(){options[0]=options[1]};got:=", 1),
		false,
		false,
	)

	check(strings.Replace(fixture, "Rows:[]int{1}", "Rows:[]int{1,2}", 1), false, false)
	// The unedited program would already fail this assertion.
	check(strings.Replace(fixture, "Rows:[]int{2,3}", "Rows:[]int{2,3,4}", 1), false, false)

	for _, change := range []string{
		"alias:=options; alias[0]=options[1]",
		"mutate:=func(){options[0]=options[1]};mutate()",
		"mutate:=func(p *lib.Plan){p.Rows=[]int{2,3}};mutate(&options[0])",
	} {
		check(strings.Replace(fixture, "got:=", change+";got:=", 1), false, false)
	}

	array := strings.Replace(fixture, "options:=[]", "raw:=[2]", 1)
	check(strings.Replace(array, "got:=", "options:=raw[:];raw[0]=raw[1];got:=", 1), false, false)

	alias := strings.Replace(
		chooser,
		"which:=choose",
		"view(options)[0]=options[1];which:=choose",
		1,
	)
	writeFile(t, production, alias+`
var flag bool
func view(opts []Plan) []Plan{if flag{return opts}; return opts[:]}
`)
	check(fixture, false, false)

	// Unknown item outcomes permit a 2 then 1 witness in the opposite
	// order. Only the return used here is bounded for a single item.
	opaque := strings.Replace(
		chooser,
		"return id<0",
		"return cache[id]",
		1,
	) + "\nvar cache map[int]bool\n"
	penalty := strings.Replace(opaque, "misses:=0", "if len(opt.Rows)>10{return 9}; misses:=0", 1)
	writeFile(t, production, penalty)

	_, later, _ = strings.Cut(fixture, "func TestResolve")
	first := strings.Replace(fixture, "Reads:[]int{1,2}", "Reads:[]int{1}", 1)

	msg = check(first+"\nfunc TestLarger"+later, true, true)
	if !strings.Contains(msg, "modeled scores 2 then 1") ||
		!strings.Contains(msg, "at most 1 for one item") {
		t.Fatalf("missing return-specific bound or reversed choices:\n%s", msg)
	}

	penalty = strings.Replace(
		opaque,
		"return misses",
		"if len(opt.Rows)>10{misses=9};return misses",
		1,
	)
	writeFile(t, production, penalty)

	if msg = check(fixture, true, true); strings.Contains(msg, "at most 1 for one item") {
		t.Fatalf("one item can still incur a penalty at the same return:\n%s", msg)
	}

	resolver, _, _ := strings.Cut(chooser, "func choose")
	// The cap would make the slice panic before returning the same item.
	writeFile(t, production, resolver+`
func choose(opts []Plan) Plan {
    b:=opts[1]
    n:=cost(opts[0])
    if n==0 {return opts[0]}
    _=opts[n-2:]
    return b
}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    return 2
}
`)
	check(fixture, true, false)

	// The first score affects the second through global state. Replaying
	// both with fixed scores could hide a different winner.
	writeFile(t, production, resolver+`
var bias int
func choose(opts []Plan) Plan {
    n:=cost(opts[0])
    bias=n
    if n>0 && cost(opts[1])==1{return opts[1]}
    return opts[0]
}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    if len(o.Reads)==1{return 2}
    if bias==2{return 1}
    return 0
}
`)
	check(fixture, true, false)
	// The effect of a recursive call can escape through a resultless
	// helper, even when both outer scores are at most one.
	recursive, _, _ := strings.Cut(chooser, "func cost")
	cycle := recursive + `
var bias int
var nested bool
func record(o Plan){nested=true;bias=cost(o);nested=false}
func cost(o Plan)int {
    if len(o.Reads)==0{return 0}
    if nested{return 2}
    if len(o.Reads)==1{record(o);return 1}
    if bias==2{return 0}
    return 1
}
`
	writeFile(t, production, cycle)
	check(fixture, false, false)

	cycle = strings.Replace(cycle, "which:=choose", "reenter=cost;which:=choose", 1)
	cycle = strings.Replace(cycle, "bias=cost", "bias=reenter", 1)
	writeFile(t, production, cycle+"\nvar reenter func(Plan) int\n")
	check(fixture, false, false)
	writeFile(t, production, strings.Replace(chooser, "return misses", "return 0", 1))
	check(fixture, false, false)
	writeFile(t, production, chooser)

	opts.MaxStates = 1

	check(fixture, false, false)
}
