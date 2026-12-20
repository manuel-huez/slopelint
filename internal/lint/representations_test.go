package lint

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/design"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestRecordComposition(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Run()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type source struct{ Left, Right int }
type bridge struct{
 First int
 Second int
}
type task struct{ Value, Key int }
type stored struct{ ID, Quantity int }
func assemble(right, left int) bridge {
 return bridge{Second:left, First:right}
}
func rightOf(x source) int { return x.Right }
func project(x source) bridge {
 left:=x.Left
 return assemble(rightOf(x),left)
}
func indirect(x source) bridge { return project(x) }
func schedule(v bridge) task {
 return task{v.Second, v.First}
}
func store(v task) stored {
 var dst stored
 dst.Quantity=v.Value
 dst.ID=v.Key
 return dst
}
func check(v bridge) {
 if v.First < 0 {panic("invalid")}
}
func Run() {
 src:=source{10,20}
 println(rightOf(src))
 b:=indirect(src)
 check(b)
 println(b.Second,store(schedule(b)).Quantity)
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func exercise() int { return assemble(2,1).First }
func TestBridge(t *testing.T) { if exercise()!=2 {t.Fatal()} }
`)

	analyze := func() []observe.Refactoring {
		t.Helper()

		report := new(observe.Report)

		issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})
		if !strings.Contains(joinMessages(issues), "Use source in place of bridge") {
			t.Fatalf(
				"missing record diagnostic: %s\n%+v",
				joinMessages(issues),
				report.Refactorings,
			)
		}

		var records []observe.Refactoring

		for _, p := range report.Refactorings {
			if p.Kind == design.PassThroughRecord {
				records = append(records, p)
			}
		}

		return records
	}

	records := analyze()
	if !reflect.DeepEqual(records, analyze()) {
		t.Fatal("record plans changed on repeat analysis")
	}

	if len(records) == 0 || records[0].Target.Name != "bridge" {
		t.Fatalf("missing bridge: %+v", records)
	}

	checkRecordPlan(t, records[0])
}

func checkRecordPlan(t *testing.T, p observe.Refactoring) {
	t.Helper()

	removed := []string{"bridge", "project", "indirect", "assemble"}
	if !slices.Equal(spanNames(p.Removed), removed) ||
		!slices.Equal(spanNames(p.Tests), []string{"TestBridge", "exercise"}) ||
		!slices.Contains(spanNames(p.Evidence), "check") || p.AddedLines != 0 || p.NetLines <= 0 {
		t.Fatalf("lost shared use, validation, cost or tests: %+v", p)
	}

	want := []string{"bridge.First comes from source.Right", "bridge.Second comes from source.Left"}

	steps := strings.Join(p.Steps, " ")
	if !slices.Equal(p.Differences, want) ||
		!strings.Contains(steps, "task.Value from source.Left, task.Key from source.Right") ||
		!strings.Contains(steps, "stored.ID from source.Right, stored.Quantity from source.Left") ||
		!strings.Contains(steps, "source → bridge → task → stored") {
		t.Fatalf("wrong composition: %+v", p)
	}
}

func TestRecordIdentityAndSemantics(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{entry: runOptions, lib: `package lib
type input struct{ A, B int }
type subset struct{ X int }
type repeated struct{ X,Y int }
type checked struct{ X,Y int }
type derived struct{ X,Y int }
type tagged struct{ X int "json:\"x\""; Y int }
type escaped struct{ X,Y int }
type shared struct{ X,Y int }
type exposed struct{ X,Y int }
type mutable struct{ X,Y int }
type snapshot struct{ X,Y int }
func capture(x input) snapshot{return snapshot{x.A,x.B}}
func reset(x *input) int{x.A=0;return x.A}
func visit(s snapshot, n int){println(s.X,n)}
func fewer(x input) subset { return subset{x.A} }
func twice(x input) repeated { return repeated{x.A,x.A} }
func validate(x input) checked {
 if x.A<0 { panic("negative") }
 return checked{x.A,x.B}
}
func add(x input) derived { return derived{x.A,x.B+1} }
func tag(x input) tagged { return tagged{x.A,x.B} }
func alias(x input) escaped { return escaped{x.A,x.B} }
func mixed(x input) shared { return shared{x.A,x.B} }
func wrap(x input) exposed { return exposed{x.A,x.B} }
func change(x input) mutable { return mutable{x.A,x.B} }
func inspect(v any) { println(v) }
func Run(){
 x:=input{1,2}
 println(fewer(x).X,twice(x).Y,validate(x).X,add(x).X,tag(x).Y)
 ptr:=alias(x)
 println(&ptr,ptr.X)
 println(mixed(x).X,shared{9,3}.Y)
 z:=wrap(x)
 inspect(z)
 println(z.X)
 m:=change(x)
 m.X++
 println(m.X)
 visit(capture(x),reset(&x))
}
`}).analyze(t)

	for _, p := range report.Refactorings {
		if p.Kind == design.PassThroughRecord {
			t.Fatalf("record with distinct contract or surviving use: %+v", p)
		}
	}
}

func TestRecordDirectConversion(t *testing.T) {
	t.Parallel()

	_, report := (branchFixture{
		entry: runOptions,
		core: `package core
type Event struct{ ID, Quantity int }
`,
		lib: `package lib
import "example.com/sample/core"
type forwarded struct { ID, Quantity int }
func convert(v core.Event) forwarded {
 return forwarded(v)
}
func read(v forwarded) int { return v.Quantity }
func Run(){ println(read(convert(core.Event{ID:1,Quantity:2}))) }
`}).analyze(t)

	if !slices.ContainsFunc(report.Refactorings, func(p observe.Refactoring) bool {
		return p.Kind == design.PassThroughRecord && p.Target.Name == "forwarded" &&
			slices.Contains(
				p.Differences,
				"forwarded.Quantity comes from example.com/sample/core.Event.Quantity",
			)
	}) {
		t.Fatalf("missed direct conversion from an imported type: %+v", report.Refactorings)
	}
}

func TestRecordInlineCopy(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{entry: runOptions, lib: `package lib
type source struct{ Left,Right int }
type view struct{ A,B int }
type unsafeMix struct{ A,B int }
func validate(x view) bool { return x.A<x.B }
func Run(){
 x:=source{1,2}
 y:=source{3,4}
 tmp:=view{
  B:x.Left,
  A:x.Right,
 }
 println(validate(tmp))
 unrelated:=unsafeMix{x.Left,y.Right}
 println(unrelated.A,unrelated.B)
}
`}).analyze(t)

	var found []string

	for _, p := range report.Refactorings {
		if p.Kind == design.PassThroughRecord {
			found = append(found, p.Target.Name)
			if !hasSpan(p.Removed, "Run literal") || hasSpan(p.Removed, "Run") ||
				!hasSpan(p.Evidence, "validate") {
				t.Fatalf("missed literal, retained validation or caller: %+v", p)
			}
		}
	}

	if !slices.Equal(found, []string{"view"}) {
		t.Fatalf("traced views %v", found)
	}
}

func TestRecordLocalProjectionAndMethod(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{entry: runOptions, core: `package core
type Item struct{ ID,Units,Internal int }
`, lib: `package lib
import "example.com/sample/core"
type local struct{
 Count int
 ID int
}
type published struct{ID,Count int}
type hidden struct{ID,Count int}
type partial struct{ID,Count int}
type owned struct{ID,Count int}
type outcome struct{Valid bool}
type status struct{OK bool}
func convert(x outcome)status{return status{x.Valid}}
type input struct{ID,Units int}
type outgoing struct{Count,ID int}
func (s input) move() outgoing { return outgoing{s.Units,s.ID} }
func send(h published){println(h.ID,h.Count)}
func Run(){
 x:=core.Item{ID:1,Units:2}
 var result local
 if x.ID>0 {
   result=local{
     Count:x.Units,
     ID:x.ID,
   }
 }
 println(result.ID,result.Count)
 send(published{x.ID,x.Units})
 y:=hidden{x.ID,x.Units}
 println(&y)
 println(input{4,5}.move().Count)
 if convert(outcome{true}).OK {println("done")}
 t:=core.Item{ID:1,Units:2}
 go func(){ t.Internal++ }()
 r:=partial{t.ID,t.Units}
 println(r.Count,r.ID)
 a:=core.Item{ID:1,Units:2}
 println(&a.Internal)
 o:=owned{a.ID,a.Units}
 println(o.Count,o.ID)
}
`}).analyze(t)

	var found []string

	for _, p := range report.Refactorings {
		if p.Kind == design.PassThroughRecord {
			found = append(found, p.Target.Name)
			if p.Target.Name == "local" && (p.NetLines < 1 || len(p.Limits) == 0) {
				t.Fatalf("missing projection cost or limits: %+v", p)
			}
		}
	}

	slices.Sort(found)

	if !slices.Equal(found, []string{"local", "outgoing", "status"}) {
		t.Fatalf("wrong local or method candidates %v", found)
	}
}

func TestRecordValidationFollowsTheOriginalField(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Run()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type source struct{ Left,Right int }
type view struct{
 First int
 Second int
}
func copyView(v source)view { return view{v.Right,v.Left} }
func consume(v view){
 if v.First<0 { alreadyChecked() }
 if v.Second<0 { stillNeeded() }
 println(v.First,v.Second)
}
func extra(v view){
 if v.First<0 { stillNeeded() }
}
func alreadyChecked(){panic("already rejected")}
func stillNeeded(){panic("different field or unguarded path")}
func pass(x,y source){
 if x.Right<0{return}
 consume(copyView(x))
 extra(copyView(y))
}
func Run(){pass(source{1,2},source{3,-4})}
`)

	p := recordValidation(t, dir)
	if !hasSpan(p.Removed, "consume repeated check") || !hasSpan(p.Removed, "alreadyChecked") ||
		hasSpan(
			p.Removed,
			"extra repeated check",
		) || hasSpan(p.Removed, "stillNeeded") || !hasSpan(p.Evidence, "pass validation") {
		t.Fatalf("field guard or dependent calls: %+v", p)
	}

	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestOther(t *testing.T){
 defer func(){if recover()==nil{t.Fatal()}}()
 consume(copyView(source{1,-2}))
}
`)

	if after := recordValidation(
		t,
		dir,
	); hasSpan(after.Removed, "consume repeated check") ||
		hasSpan(after.Removed, "alreadyChecked") {
		t.Fatal("ignored a test input that requires the check")
	}
}

func recordValidation(t *testing.T, dir string) observe.Refactoring {
	t.Helper()

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, plan := range report.Refactorings {
		if plan.Kind == design.PassThroughRecord && plan.Target.Name == "view" {
			return plan
		}
	}

	t.Fatalf("no record plan in %+v", report.Refactorings)

	return observe.Refactoring{}
}
