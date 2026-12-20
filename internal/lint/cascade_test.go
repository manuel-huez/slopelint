package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const runOptions = "lib.Run()"

func TestClosedWorldInputCascade(t *testing.T) {
	t.Parallel()

	fixture := branchFixture{
		entry: runOptions,
		lib: `package lib
type options struct { rows []int }
type reader struct{}
type depth uint8
const ( brief depth = iota; partial; full )
func Run() {
 r:=&reader{}
 first(r,options{}); second(r,options{})
 r.mode(full); stable(true); shared()
}
func first(r *reader, o options) {
 if len(o.rows)>0 { r.pick() }; if len(o.rows)>0 { stable(true) }
}
func second(r *reader, o options) {
 if len(o.rows)==0 { return }
 r.pick(); r.pick()
}
func (r *reader) pick(){ r.mode(brief); shared() }
func shared(){ println("common") }
func (r *reader) mode(d depth){ r.forward(d); if d==full { shared() } else { extra() } }
func (r *reader) forward(d depth){ r.finish(d); r.finish(d) }
func (r *reader) finish(d depth){ if d==brief { tail() } }
func extra(){ println("extra") }
func tail(){ println("tail") }
func stable(b bool){ if !b { println("tests only from the start") } }
`,
		tests: `package lib
import "testing"
func TestRows(t *testing.T){ o:=options{rows:[]int{1}}; first(&reader{},o); second(&reader{},o) }
func exercise(){ (&reader{}).pick(); stable(false) }
func TestPick(t *testing.T){ exercise() }
func TestMode(t *testing.T){ (&reader{}).mode(brief) }
`,
	}

	issues, report := fixture.analyze(t)
	if len(report.Inputs) != 1 || !strings.Contains(joinMessages(issues), "review 4 source lines") {
		t.Fatalf("missing conditional estimate %+v\n%s", report.Inputs, joinMessages(issues))
	}

	input := report.Inputs[0]
	root := *input.Impact
	got := []string{
		fmt.Sprintf("%s %s lines=%d total=%d truncated=%v", input.Field, input.Kind, root.Lines,
			input.ExposedLines, root.Truncated),
		fmt.Sprintf("tests=%v helpers=%v", spanNames(root.Tests), spanNames(root.TestHelpers)),
		fmt.Sprintf(
			"assigned=%v reads=%v",
			spanNames(input.TestAssignments),
			spanNames(input.ProductionReads),
		),
	}

	for _, step := range append([]observe.Removal{root}, root.Cascade...) {
		got = append(got, fmt.Sprintf("%s keep=%v unused=%v retained=%v", step.Kind, step.Keep,
			spanNames(step.Unused), spanNames(step.TestOnly)))
	}

	for _, change := range root.Signatures {
		got = append(got, strings.TrimSpace(change.Kind+" "+change.Function+" "+change.Value))
	}

	want := []string{
		"options.rows test_only_input lines=4 total=7 truncated=false",
		"tests=[TestMode TestPick TestRows] helpers=[exercise]",
		"assigned=[TestRows] reads=[first first second]",
		"test_only_input keep=false unused=[] retained=[]",
		"test_only_input keep=false unused=[] retained=[]",
		"test_only_input keep=true unused=[] retained=[pick]",
		"redundant_condition keep=true unused=[] retained=[extra]",
		"redundant_condition keep=false unused=[] retained=[tail]",
		"fixed_parameter finish 2",
		"fixed_parameter forward 2",
		"fixed_parameter mode 2",
		"unused_parameter first",
		"unused_parameter second",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected input changes\n%s", strings.Join(got, "\n"))
	}

	fixture.maxStates = 2
	_, bounded := fixture.analyze(t)

	partial := bounded.Inputs[0].Impact
	if !partial.Truncated || len(partial.Cascade) != 1 || partial.Lines != 1 ||
		len(partial.Signatures) != 1 || partial.Signatures[0].Function != "first" {
		t.Fatalf("unbounded input cascade %+v", partial)
	}
}

func TestClosedWorldInputPropagation(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{
		entry: runOptions,
		core: `package core
type Options struct { Debug bool }
func Enabled(o Options) bool { return o.Debug }
`,
		lib: `package lib
import "example.com/sample/core"
type Options struct { Debug bool }
func Run(){
 o:=core.Options{}
 d:=o.Debug
 use(d)
 route(o)
 show(o,1)
 if d { println("local") }
 if (Options{Debug:true}).Debug { println("unrelated") }
}
func route(o core.Options){ accept(core.Enabled(o)) }
func accept(enabled bool){ if enabled { println("enabled") } }
func use(debug bool){ if debug { slow() } }
func slow(){println("debug")}
func show(o core.Options,n int){ if o.Debug { println(n) } }
`,
		tests: `package lib
import ("testing";"example.com/sample/core")
func TestEnabled(t *testing.T){o:=core.Options{Debug:true}; use(o.Debug); route(o)}
func TestDefault(t *testing.T){show(core.Options{},2)}
`,
	}).analyze(t)

	if len(report.Inputs) != 1 || report.Inputs[0].Impact == nil {
		t.Fatalf("missing forwarded field evidence %+v", report.Inputs)
	}

	r := report.Inputs[0].Impact

	var changes []string
	for _, slot := range r.Signatures {
		changes = append(changes, strings.TrimSpace(slot.Function+" "+slot.Kind+" "+slot.Name))
	}

	if r.Lines != 4 || report.Inputs[0].ExposedLines != 5 ||
		!slices.Equal(
			changes,
			[]string{
				"Enabled fixed_result",
				"accept fixed_parameter enabled",
				"show unused_parameter n",
				"use fixed_parameter debug",
			},
		) ||
		!slices.Equal(spanNames(r.Tests), []string{"TestDefault", "TestEnabled"}) {
		t.Fatalf("lost changes or dependencies %+v, all=%d", r, report.Inputs[0].ExposedLines)
	}
}

func TestClosedWorldInputRoots(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
type options struct { debug bool }
func slow(){ println("debug") }
func keep(){ println("keep") }
func mode(on bool){ if on { extra() } }
func extra(){ println("extra") }
func init(){ var o options; mode(false); if o.debug { slow(); keep() } }
func main(){ var o options; if o.debug { slow(); mode(true) }; keep() }
`)

	report := new(observe.Report)
	opts := Options{ClosedWorld: true, BranchReport: report}

	_, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Inputs) != 1 || report.Inputs[0].Impact == nil {
		t.Fatalf("missing root evidence %+v", report.Inputs)
	}

	r := report.Inputs[0].Impact
	if r.Lines != 5 || report.Inputs[0].ExposedLines != 5 || len(r.Cascade) != 2 ||
		!slices.Equal(spanNames(r.Cascade[1].Unused), []string{"extra"}) ||
		!slices.Equal(spanNames(r.Cascade[0].Unused), []string{"slow"}) {
		t.Fatalf("lost independent root or attributed init to tests %+v", r)
	}
}

func TestClosedWorldInputRetainsTestedHelper(t *testing.T) {
	t.Parallel()

	const (
		first = "func emitDebug(o options)int{ if o.debug { slow() }; return 0 }\nfunc slow(){println(1)}\n"
		last  = "func Run(){ var o options; if o.debug { emitDebug(o) } }\n"
	)

	for _, source := range []string{first + last, last + first} {
		for _, test := range []string{
			`import "testing"
func TestHelper(t *testing.T){emitDebug(options{debug:true})}`,
			`import ("testing";"unsafe")
func TestLayout(t *testing.T){_=unsafe.Sizeof(emitDebug(options{}))}`,
		} {
			_, report := (branchFixture{
				entry: runOptions,
				lib:   "package lib\ntype options struct{debug bool}\n" + source,
				tests: "package lib\n" + test,
			}).analyze(t)
			if len(report.Inputs) != 1 || report.Inputs[0].Impact == nil {
				t.Fatalf("missing helper impact %+v", report.Inputs)
			}

			input := report.Inputs[0]

			r := input.Impact
			kept := spanNames(r.TestOnly)
			slices.Sort(kept)

			if r.Lines != 1 || input.ExposedLines != 3 || len(r.Cascade) != 0 ||
				len(r.Unused) != 0 ||
				!slices.Equal(kept, []string{"emitDebug", "slow"}) {
				t.Fatalf("counted an edit inside a retained declaration %+v", r)
			}
		}
	}
}

func TestClosedWorldCascadeSignatureGuards(t *testing.T) {
	t.Parallel()

	issues, report := (branchFixture{
		entry: `for _,n:=range []int{0,1}{lib.Send(n);lib.Retry(n)}`,
		core: `package core
var calls int
func Write(n int)error{calls+=n;return nil}
`,
		lib: `package lib
import "example.com/sample/core"
func Send(n int){
 err:=core.Write(n)
 if err==nil{println("done")}else{println(err)}
 if err!=nil{
   handle(n)
   println(err)
 }
 handleZero(n,true)
}
func Retry(n int){
 if err:=core.Write(n);err!=nil{retry()}
}
func handle(n int){handleZero(n,false)}
func handleZero(n int, strict bool){
 if !strict{println(n)}
}
func retry(){println("retry")}
`,
	}).analyze(t)

	var roots []string

	for _, root := range report.Removals {
		if root.Kind != constantResultKind {
			continue
		}

		roots = append(roots, spanNames(root.Unused)...)
	}

	if !slices.Equal(roots, []string{"handle", "retry"}) || len(report.Removals[0].Cascade) != 1 {
		t.Fatalf("caller guards should produce separate edits: %+v", report.Removals)
	}

	for _, issue := range issues {
		if issue.Kind == constantResultKind && strings.Contains(issue.Message, `of "Write"`) &&
			strings.Contains(issue.Message, "lib.go:6:5 evaluates to false") &&
			strings.Contains(issue.Message, `last use of "handle"`) {
			return
		}
	}

	t.Fatalf("missing consequences of the caller guard: %s", joinMessages(issues))
}

func TestClosedWorldCascadeSignatures(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n,n,n))}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
var state int
func Cost(n, extra, captured int) int {
 local:=wrapper()
 flag:=checkFlag()
 sizeOnly()
 constant(1)
 if n<0{return 0}
 if n<0{
    one:=1
    constant(one)
    if flag{panic("bad flag")}
    println(sizeOnly())
    println(local,extra,captured,mode(false),read(),checked(),protected())
    _,second:=pair()
    println(second)
    return 17
 }
 read()
 checked()
 protected()
 first,_:=pair()
 println(first, mode(true), func()int{return captured}())
 return 0
}
func read() int {state++;return state}
func checked() int {return state}
func protected() error {return nil}
func pair() (int,int) {state++;return state,-state}
func wrapper() int {return bottom()}
func bottom() int {state++;return state}
func sizeOnly() int {return observed()}
func observed() int {state++;return state}
func checkFlag() bool {state++;return state==0}
func constant(n int) {state+=n}
func mode(b bool) int {
 if !b{return 7}
 return count("hello")
}
func count(s string)int{return len(s)}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import ("testing";"unsafe")
const size=unsafe.Sizeof(sizeOnly())
func TestCheck(t *testing.T){if checked()!=0{t.Fatal("changed")}}
func TestCounter(t *testing.T){
 for _,n:=range []int{1,2}{if Cost(2,n,3)!=0{t.Fatal("value")}}
}
`)

	root := checkCallerRemoval(t, dir)

	var got []string

	for _, change := range root.Signatures {
		line := fmt.Sprintf("%s %s %d %s", change.Function, change.Kind, change.Index, change.Value)
		got = append(got, strings.TrimSpace(line))
	}

	want := []string{
		"Cost unused_parameter 2",
		"Cost fixed_result 1 0",
		"bottom unused_result 1",
		"checkFlag unused_result 1",
		"mode fixed_parameter 1 true",
		"mode fixed_result 1 5",
		"pair unused_result 2",
		"read unused_result 1",
		"wrapper unused_result 1",
	}
	if !slices.Equal(got, want) || len(root.Cascade) != 1 || len(root.RepeatedTests) != 0 ||
		!strings.Contains(root.Message(), "unused parameter") {
		t.Fatalf("unexpected signature changes %v, want %v. Root %+v", got, want, root)
	}
}

func TestClosedWorldCascadeRepeatedTests(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n,n))}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Cost(n, extra int) int {
 if n<0{return 0}
 if n<0{return extra}
 return n
}
func Direct(n int) int { return n }
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib_test
import ("testing";"example.com/sample/lib")
func check(t *testing.T, option int){if lib.Cost(2,option)!=2{t.Fatal("value")}}
func TestOptions(t *testing.T){
 for _,n:=range []int{1,2,2}{check(t,n)}
}
func TestArgument(t *testing.T){check(t,lib.Direct(3))}
func TestOtherCheck(t *testing.T){if lib.Cost(2,4)<1{t.Fatal("low")}}
func TestOtherInput(t *testing.T){if lib.Cost(3,5)!=2{t.Fatal("high")}}
`)

	root := checkCallerRemoval(t, dir)
	if len(root.RepeatedTests) != 1 || root.RepeatedTests[0].Name != "TestOptions row 2" ||
		root.RepeatedTests[0].SameAs != "TestOptions row 1" ||
		!strings.Contains(root.Message(), "TestOptions row 2 repeats TestOptions row 1") {
		t.Fatalf("expected one new duplicate after dropping extra, got %+v", root)
	}
}

func TestClosedWorldCascadeFieldDependencies(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n))}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import ("unsafe";"reflect")
type lost struct{ n int }
type common struct{ n int }
type row struct {
 id int
 gone lost
 shared common
 keep common
 test int
}
type whole struct{ value int }
type inspected struct{ value int }
type layout struct{ before int; after int }
type variable[T any] struct{ first int64; after T }
func placement[T any]() uintptr {return unsafe.Offsetof(variable[T]{}.after)}
type reflected struct{ value int }
type identity struct{ value int }
var a,b=&identity{},&identity{}
const offset = int(unsafe.Offsetof(layout{}.after))
type engine struct{}
func (engine) retired() { println("removed") }
func (engine) run() { println("interface") }
func (engine) bound() { println("method value") }
func (engine) direct() { println("another caller") }
func (engine) Public() { println("dynamic") }
func dispatch(x interface{run()}) { x.run() }
func Cost(n int) int {
 if n<0{return 0}
 if n<0{return old(n)}
 e:=engine{}
 dispatch(e); f:=e.bound; f(); e.direct()
 println(whole{}==whole{},offset,placement[int](),reflect.TypeFor[reflected]().NumField(),a!=b)
 return row{id:n}.id + row{}.keep.n
}
func old(n int) int {
 e:=engine{}; e.retired(); e.run(); e.bound(); e.direct(); e.Public()
 r:=row{test:n}
 return r.gone.n+r.shared.n+r.test+whole{value:n}.value+inspected{value:n}.value+layout{before:n}.before+int(variable[int]{first:1}.first)+reflected{value:n}.value+identity{value:n}.value
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import ("testing"; "unsafe")
func read() int { return row{test:3}.test }
type helper struct{}
func (helper) check() int { return read() }
func unused() int { return read() }
func TestDependent(t *testing.T){if (helper{}).check()!=3{t.Fatal("value")}}
func TestSize(t *testing.T){_=unsafe.Sizeof(row{}.test)}
func TestSurvivor(t *testing.T){if Cost(2)!=2{t.Fatal("cost")}}
func TestLayout(t *testing.T){if (inspected{})!=(inspected{}){t.Fatal("layout")}}
`)

	root := checkCallerRemoval(t, dir)
	if !slices.Equal(
		spanNames(root.Unused),
		[]string{"lost", "row.gone", "row.shared", "retired", "old"},
	) ||
		!slices.Equal(spanNames(root.TestOnly), []string{"row.test", "inspected"}) ||
		!slices.Equal(spanNames(root.Tests), []string{"TestDependent", "TestLayout", "TestSize"}) ||
		!slices.Equal(spanNames(root.TestHelpers), []string{"check", "read"}) ||
		root.Lines != 10 {
		t.Fatalf("unexpected affected declarations or test sources %+v", root)
	}
}
