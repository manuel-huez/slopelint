package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestRepoDeadCodeKeepsOptionalIOMethods(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "go.mod"), `module example.com/sample

go 1.22

require github.com/ulikunitz/xz v0.0.0

replace github.com/ulikunitz/xz => ./xz
`)
	writeTestMain(t, tmp, `	_ = lib.Live()`)
	writeFile(t, filepath.Join(tmp, "xz", "go.mod"), "module github.com/ulikunitz/xz\n\ngo 1.22\n")
	writeFile(t, filepath.Join(tmp, "xz", "lzma", "reader.go"), `package lzma

import "io"

type ReaderConfig struct{}

func (ReaderConfig) NewReader(io.Reader) error {
	return nil
}
`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import (
	"io"

	"github.com/ulikunitz/xz/lzma"
)

type headerReader struct{}

func (*headerReader) Read([]byte) (int, error) { return 0, io.EOF }
func (*headerReader) ReadByte() (byte, error) { return 0, io.EOF }
func (*headerReader) WriteTo(io.Writer) (int64, error) { return 0, nil }
type destination struct{}
func (*destination) Write(p []byte) (int,error){return len(p),nil}
func (*destination) ReadFrom(io.Reader)(int64,error){return 0,nil}
func (*headerReader) unusedPrivate() {}

func Live() error {
	_, _ = io.Copy(io.Discard,&headerReader{})
	_, _ = io.CopyBuffer(&destination{},io.LimitReader(&headerReader{},3),nil)
	return lzma.ReaderConfig{}.NewReader(&headerReader{})
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, unexpected := range []string{
		`method "Read"`,
		`method "ReadByte"`,
		`method "WriteTo"`,
		`method "ReadFrom"`,
	} {
		if strings.Contains(joined, unexpected) {
			t.Fatalf(
				"optional IO method reported dead for %q, got:\n%s",
				unexpected,
				joined,
			)
		}
	}

	if !strings.Contains(
		joined,
		`private method "unusedPrivate" is never used by production code`,
	) {
		t.Fatalf("expected unused private method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsMethodsOfTupleReturnedInterface(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	sink, _ := lib.Open()
	sink.Write()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type Sink interface{ Write() }

type fileSink struct{}

func newFileSink() (*fileSink, error) { return &fileSink{}, nil }

func (*fileSink) Write() {}

func Open() (Sink, error) {
	return newFileSink()
}
`)

	if joined := joinMessages(lintInDir(t, tmp)); strings.Contains(joined, `"Write"`) {
		t.Fatalf("tuple-returned interface method reported dead:\n%s", joined)
	}
}

func TestClosedWorldSimulatesRemovals(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n),lib.Shared(n))}`)

	const (
		branch = `if n<0 {
   _,_,_=outer{},seal{},sealedAlias{}
   _=SolelyCompiled{}.Close();_=sent{}.Close()
   println(other(n),also(n),UsedByTest(n),Mark{}.String(),Mark{}.Lookup())
   return hidden(n,nil)
 }`
		source = `package lib
import "io"
type marker interface{Mark() int}
type inner int
type outer struct{F inner}
type sealed interface{ seal() }
type seal struct{}
func(seal) seal(){}
type anotherSeal struct{}
type sealedAlias = anotherSeal
func(sealedAlias)seal(){}
type SolelyCompiled struct{}
func(SolelyCompiled) Close()error{return nil}
type sent struct{}
func(sent) Close()error{return nil}
type Mark struct{}
func(Mark) Lookup()int{return found()}
func found()int{return 5}
func(Mark) String()string{return "ok"}
func Cost(n int) int {
 if n<0{return 0}
 %s
 ch:=make(chan io.Closer,1)
 ch<-sent{}
 return other(n)
}
func hidden(n int,_ marker)int{return a(n)+Shared(n)+pinned(n)}
func a(n int)int{if n==0{return 1};return b(n-1)}
func b(n int)int{return a(n)}
func other(n int)int{return n+2}
func also(n int)int{return n+3}
func UsedByTest(n int)int{return usedBelow(n)}
func usedBelow(n int)int{return n-9}
func Shared(n int)int{return n+4}
func pinned(n int)int{return n*2}
var seen=pinned(5)
`
	)

	path := filepath.Join(dir, "lib", "lib.go")
	writeFile(t, path, fmt.Sprintf(source, branch))
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib_test
import("testing";"fmt";"reflect";"example.com/sample/lib";"io";"unsafe")
const size=unsafe.Sizeof(io.Closer(lib.SolelyCompiled{}))
func TestCost(t *testing.T){
 if reflect.ValueOf(lib.Mark{}).MethodByName("Lookup").Call(nil)[0].Int()!=5{t.Fatal("lookup")}
 if lib.Cost(1)!=3 || fmt.Sprint(lib.Mark{})!="ok" || lib.UsedByTest(2)!=-7{t.Fatal("cost")}}
`)

	report := new(observe.Report)
	opts := Options{
		ClosedWorld:  true,
		CacheEnabled: true,
		cacheDir:     t.TempDir(),
		BranchReport: report,
	}

	issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) == 0 {
		t.Fatalf("no removal. issues %+v", issues)
	}

	r := report.Removals[0]

	got := fmt.Sprint(spanNames(r.Unused), spanNames(r.TestOnly), r.Lines, r.Statements.Lines)
	if got != "[marker inner outer hidden a b also] [SolelyCompiled Close Mark Lookup found String UsedByTest usedBelow] 11 4" {
		t.Fatalf("unexpected removal: %s", got)
	}

	if !slices.ContainsFunc(issues, func(i Issue) bool {
		return i.Kind == "redundant_condition" && strings.Contains(i.Message, "7 declarations")
	}) {
		t.Fatalf("missing cascade in issues: %+v", issues)
	}
	// Check the prediction against a fresh analysis after the same edit.
	writeFile(t, path, fmt.Sprintf(source, ""))

	after, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) != 0 || !slices.ContainsFunc(after, func(i Issue) bool {
		return strings.Contains(i.Message, `"hidden"`) && strings.Contains(i.Message, "3 functions")
	}) {
		t.Fatalf("simulation disagrees with reanalysis: %+v, %+v", report.Removals, after)
	}
}

func spanNames(spans []observe.Span) []string {
	var out []string
	for _, span := range spans {
		out = append(out, span.Name)
	}

	return out
}

func TestClosedWorldFollowsRemovedCalls(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n))}
if ok:=lib.Ready(true); !ok {println(lib.Never())}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
var alias = escaped
var global bool
func Cost(n int) int {
 if n<0{return 0}
 if n<0 {
   println(tested(false),testHelper(),escaped(false),changed(false),shared(false),always(true))
   return mode(false)
 }
 if n<0 {return shared(false)}
 println(tested(true),retained(true),escaped(true),changed(true),shared(true),always(true))
 return mode(true)+forward(true)
}
func mode(v bool) int {
 if effect(); !v {println(stray())}; if !v {return stray()}
 println(v)
 return 1
}
func effect(){println("always runs")}
func stray()int{println(Ready(false));return 1}
func forward(v bool)int{return leaf(v)}
func leaf(v bool)int{
 println("reading")
 if !v{return last()}
 return 3
}
func last()int{return 4}
func Read(v bool)int{return forward(v)}
func Ready(v bool)bool{if Read(v)!=3{return false};return true}
func Never()int{return 42}
func testHelper()int{return retained(false)}
func retained(v bool)int{if !v{return 5};return 6}
func tested(v bool)int{if !v{return 7};return 8}
func escaped(v bool)int{if !v{return 9};return 10}
func changed(v bool)int{v=global;if !v{return 11};return 12}
func shared(v bool)int{if !v{return 13};return 14}
func always(v bool)int{if !v{return 15};return 16}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import ("testing";"unsafe")
const ignored = unsafe.Sizeof(always(false))
func TestKept(t *testing.T){if tested(false)+testHelper()!=12{t.Fatal("mismatch")}}
`)

	// Both calls to stray share one source line. Only the second cut
	// releases the helper and changes the argument passed to forward.
	root := removalChain(t, dir, defaultMaxStates)
	if root.Truncated || root.Lines != 9 ||
		!slices.Equal(spanNames(root.TestOnly), []string{"testHelper"}) ||
		len(root.Cascade) != 5 {
		t.Fatalf("unexpected chain: %+v", root)
	}

	for i, unused := range [][]string{nil, {"stray"}, nil, {"last"}, {"Never"}} {
		step := root.Cascade[i]
		if step.Keep || step.Lines != 1+len(unused) ||
			!slices.Equal(spanNames(step.Unused), unused) {
			t.Fatalf("unexpected step %d: %+v", i, step)
		}
	}

	bounded := removalChain(t, dir, 2)
	if !bounded.Truncated || len(bounded.Cascade) != 1 || bounded.Lines != 3 {
		t.Fatalf("expected a partial chain at the edit limit: %+v", bounded)
	}
}

func removalChain(t *testing.T, dir string, limit int) observe.Removal {
	t.Helper()

	report := new(observe.Report)
	opts := Options{ClosedWorld: true, BranchReport: report, MaxStates: limit}

	issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) != 3 || len(report.Removals[1].Cascade) != 0 ||
		len(report.Removals[2].Cascade) != 0 {
		t.Fatalf("edits should be independent: %+v, %+v", report.Removals, issues)
	}

	return report.Removals[0]
}

func TestClosedWorldRechecksReturnsAndOuterBranches(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{if lib.Cost(n)!=0 {lib.Warn()}}`)

	const source = `package lib
func Cost(n int)int{
 if n<0{return 0}
 %s
 if n<0{
  plan(true,false)
  %s
 }
 plan(true,true)
 return %s
}
func plan(a,b bool)bool{
 if !a {
   if !b{unseen()}
   extra()
 }
 if !b{plan(false,true)}
 return b
}
func unseen(){println("inner")}
func extra(){println("outer")}
func Warn(){println("different result")}
`

	// Both an early return and an assignment to a shared result can
	// become unreachable. The caller must see the same constant either way.
	for _, body := range []string{
		fmt.Sprintf(source, "", "return 1", "0"),
		fmt.Sprintf(source, "out:=0", "out=1", "out"),
	} {
		writeFile(t, filepath.Join(dir, "lib", "lib.go"), body)

		root := checkCallerRemoval(t, dir, "Warn", "extra", "unseen")
		if root.Lines != 9 || !strings.Contains(root.Message(), "3 declarations") ||
			!strings.Contains(root.Message(), "9 source lines") {
			t.Fatalf("incomplete or double-counted chain %+v", root)
		}
	}
}

// A merge used by a later guard must see the edited incoming edges.
// Reading it before that guard must not hide a fixed result from callers.
func TestClosedWorldRechecksLocalAssignments(t *testing.T) {
	t.Parallel()

	local := []string{"warnLocal"}

	both := append([]string{"Warn"}, local...)
	for _, tc := range []struct {
		name, entry, fn string
		want            []string
	}{
		{"return", "if lib.Cost(n)!=0{lib.Warn()}",
			`func Cost(n int)int{
 if n<0{return 0}
 x:=zero()
 if n<0{x=1}
 if x!=0{warnLocal()}
 return x
}`, both},
		// The effect keeps the callee from being inlined into the
		// closure. Only the edit can expose the fixed return here.
		{"closure", "lib.Run(n)",
			`func Run(n int){
 fn:=func(){if !ok(n){warnLocal()}}
 fn()
}
func ok(n int)bool{
 if n<0{println(n);return true}
 if n<0{return false}
 return true
}`, local},
		{"boolean", "if lib.Cost(n<0)!=0{lib.Warn()}",
			`func Cost(b bool)int{
 if b{return 0}
 x:=zero()
 if b{x=1}
 if x!=0{warnLocal()}
 return x
}`, both},
		{"conversion", "if lib.Cost(n<0)!=1{lib.Warn()}",
			`func Cost(b bool)int{
 if bool(b){return 1}
 if b{return 2}
 return 2
}`, nil},
		{"void", "lib.Cost(n)",
			`func Cost(n int){
 if n<0{return}
 x:=zero()
 if n<0{x=1}
 y:=1
 if x==0{y=zero()}
 if y!=0{warnLocal()}
}`, local},
		{"merged boolean", "lib.Cost(n)",
			`func Cost(n int){
 if n<0{return}
 y:=zeroBool()
 if n<0{y=true}
 if y{warnLocal()}
}`, local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := newTestModule(t)
			writeTestMain(t, dir, "for _,n:=range []int{-3,4}{"+tc.entry+"}")
			writeFile(t, filepath.Join(dir, "lib", "lib.go"), "package lib\n"+tc.fn+`
func zero()int{println("start");return 0}
func zeroBool()bool{println("start");return false}
func warnLocal(){println("inner")}
func Warn(){println("caller")}
`)

			checkCallerRemoval(t, dir, tc.want...)
		})
	}
}

func checkCallerRemoval(t *testing.T, dir string, want ...string) observe.Removal {
	t.Helper()

	report := new(observe.Report)

	_, err := LintRepository(
		t.Context(),
		nil,
		dir,
		Options{ClosedWorld: true, BranchReport: report},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) != 1 {
		t.Fatalf("expected one initial edit, got %+v", report.Removals)
	}

	root := report.Removals[0]

	var names []string
	for _, step := range root.Cascade {
		names = append(names, spanNames(step.Unused)...)
	}

	slices.Sort(names)

	if root.Truncated || !slices.Equal(names, want) {
		t.Fatalf("got %v, want %v, edits %+v", names, want, root)
	}

	return root
}
