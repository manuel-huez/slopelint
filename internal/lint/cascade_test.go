package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
func Cost(n int) int {
 if n<0{return 0}
 if n<0{return old(n)}
 println(whole{}==whole{},offset,placement[int](),reflect.TypeFor[reflected]().NumField(),a!=b)
 return row{id:n}.id + row{}.keep.n
}
func old(n int) int {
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
	if !slices.Equal(spanNames(root.Unused), []string{"lost", "row.gone", "row.shared", "old"}) ||
		!slices.Equal(spanNames(root.TestOnly), []string{"row.test", "inspected"}) ||
		!slices.Equal(spanNames(root.Tests), []string{"TestDependent", "TestLayout", "TestSize"}) ||
		!slices.Equal(spanNames(root.TestHelpers), []string{"check", "read"}) ||
		root.Lines != 8 {
		t.Fatalf("unexpected affected declarations or test sources %+v", root)
	}
}
