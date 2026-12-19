package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestClosedWorldRequiresTestPaths(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`println(lib.Cost(1),lib.Probe{}.Fallback(2),lib.Handle(0),lib.Quota(3),lib.Probe{}.Read(3),lib.ExampleCost(4))`,
	)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Cost(n int) int {if n<0{return -n};return n}
type ladder struct{}
func (Probe) Fallback(n int) int {return ladder{}.RecoverCost(n)}
func (ladder) RecoverCost(n int)int {
  if n<0{return Probe{}.Fallback(-n)}
  return Cost(n)
}
func Handle(n int)int {if n<5{return -1};return n}
type Probe struct{}
func (Probe) Read(n int)int {if n>1{return n};return -1}
func ExampleCost(n int) int {return n+2}
func Quota(n int)int {if n<2{return 0};return n}
func init(){println(Quota(4))}
func orphan(n int) int {if n>0{return 1};return 0}
`)
	testPath := filepath.Join(dir, "lib", "lib_test.go")

	writeFile(t, filepath.Join(dir, "cmd", "app", "alias.go"), "package main\nvar command = main")

	const scenario = `package lib_test
import("testing";"fmt"; "example.com/sample/lib")
type fixture struct{}
func (fixture) unused(){println(lib.Probe{}.Fallback(-1))}
func ignored(){println(lib.Probe{}.Fallback(-1))}
func Example(){println(lib.Probe{}.Fallback(-1))}
func ExampleExampleCost(){
 fmt.Println(lib.ExampleCost(2))
 // Output: 4
}
func checked(n int) int {return lib.Cost(n)}
func shared(r interface{ Read(int) int })int{return r.Read(1)}
func TestCost(t *testing.T){
 c:=lib.Handle
 t.Run("value",func(t *testing.T){if c(checked(-1))!=shared(lib.Probe{}){t.Fatal("bad cost")}})
}
`
	writeFile(t, testPath, scenario)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(want bool) {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var hits []string

		for _, issue := range issues {
			if issue.Kind == "untested_path" {
				hits = append(hits, issue.Message)
			}
		}

		if !want && len(hits) != 0 ||
			want &&
				(len(hits) != 1 || !strings.Contains(hits[0], `"Fallback"`) || !strings.Contains(hits[0], "2 functions")) {
			t.Fatalf("want only the missing scenario=%v, got %q", want, hits)
		}
	}
	check(true)
	writeFile(
		t,
		testPath,
		scenario+`func TestFallback(t *testing.T){if (lib.Probe{}).Fallback(-1)!=1{t.Fatal("bad fallback")}}`,
	)
	check(false)
	writeFile(t, testPath, scenario)
	writeFile(t, filepath.Join(dir, "cmd", "app", "main_test.go"), `package main
 import "testing"
 func TestCommand(t *testing.T){command()}
 `)
	check(false)

	opts.ClosedWorld = false

	writeFile(t, filepath.Join(dir, "cmd", "app", "main_test.go"), "package main")
	check(false)
}

func TestClosedWorldCallbackSelection(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `lib.Run("change")
lib.Run("read")
lib.Preview()
lib.OtherUses()
lib.Operations()["change"]()`)
	writeFile(t, filepath.Join(dir, "lib", "run.go"), `package lib
import "unsafe"

type handlers struct { read, change func() }
func makeHandlers() *handlers {
	return &handlers{
		read: read,
		change: update,
	}
}
func (h *handlers) run(key string) {
	complete:=func(){afterChange()}
	if key=="change" {
		h.change()
	} else {
		h.read()
		complete=func(){afterRead()}
	}
	complete()
}
func afterChange(){println("changed")}
func afterRead(){println("read finished")}
func Operations() map[string]func() {
	return map[string]func(){
		"read":func(){record(false);read()},
		"change":func(){record(true);Write()},
	}
}
func Run(key string) {
	makeHandlers().run(key)
	call(key,func(){notify(key)})
	call("change",func(){always()})
	runMap(Operations(),key)
}
func call(key string,fn func()){if key=="change"{fn()}}
func runMap(m map[string]func(), key string){m[key]()}
func Preview(){ call("read",update) }
type options struct { tag byte; key string }
func OtherUses(){
	h:=&handlers{change:func(){viaPointer()}}
	invoke(&h.read)
	o:=options{key:"read"}
	change(&o.tag)
	call(o.key,func(){viaKey()})
	key:="read"
	flip:=func(){key="change"}
	flip()
	call(key,func(){reassigned()})
}
func invoke(p *func()){(*handlers)(unsafe.Pointer(p)).change()}
func change(p *byte){(*options)(unsafe.Pointer(p)).key="change"}
func viaKey(){println("via key")}
func viaPointer(){println("via pointer")}
func reassigned(){println("reassigned")}
func record(changed bool){if changed{println("recorded")}}
func read(){println("read")}
func Write(){println("write")}
func update(){println("update")}
func notify(key string){println(key)}
func always(){println("both")}
`)

	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(body string, want ...string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "lib", "workflow_test.go"), `package lib_test
import("testing"; "example.com/sample/lib")
func exercise(key string){lib.Run(key)}
func TestRun(t *testing.T){
	lib.Preview()
	lib.OtherUses()
	actions:=map[string]func(){
		"read":func(){exercise("read")},
		"change":func(){exercise("change");lib.Write()},
		"write":lib.Write,
	}
	_ = len([1]func(){lib.Write})
	actions["read"]()
	`+body+`
}
`)

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var got []string

		for _, issue := range issues {
			if issue.Kind == "untested_path" || issue.Kind == untestedBranchKind {
				got = append(got, issue.Kind+" "+strings.Split(issue.Message, `"`)[1])
			}
		}

		slices.Sort(got)

		if !slices.Equal(got, want) {
			t.Fatalf("missing paths %v, want %v:\n%s", got, want, joinMessages(issues))
		}
	}
	check(
		"",
		"untested_branch record",
		"untested_branch run",
		"untested_path Write",
		"untested_path afterChange",
		"untested_path notify",
		"untested_path update",
	)

	for _, body := range []string{
		`actions["write"]()`,
		`t.Cleanup(lib.Write)`,
		`for range func(yield func() bool) { yield() } { t.Cleanup(lib.Write) }`,
	} {
		check(body,
			"untested_branch record",
			"untested_branch run",
			"untested_path afterChange",
			"untested_path notify",
			"untested_path update",
		)
	}

	for _, body := range []string{
		`lib.Operations()["change"]()`,
		`for _, fn:=range lib.Operations(){t.Cleanup(fn)}`,
		`lib.Operations()[t.Name()]()`,
		`m:=lib.Operations();m["read"]=m["change"];m["read"]()`,
	} {
		check(
			body,
			"untested_branch run",
			"untested_path afterChange",
			"untested_path notify",
			"untested_path update",
		)
	}

	check(`actions["change"]()`)
	check(`actions[t.Name()]()`)
	check(`exercise(t.Name())`)
}

func TestClosedWorldChecksTestBranches(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`println(lib.Window(3,1),lib.First(nil),lib.Price(false),lib.Mode("retry"),lib.More(0),lib.Mutable(0),lib.Sparse(0),lib.Unknown(0),lib.Fall("stop"))
		o:=lib.Options{Retry:true, Names:[]string{"all"}};println(lib.Send(o),lib.Batch(o),lib.Mutated(o),lib.Escaped(o),lib.Swapped(o))
		println(lib.Matches(o,[]string{"first"}), lib.Input(true), lib.System(), lib.Report())
		println(lib.Wrapper(true),lib.Pair(true,false),lib.Pair(false,true),lib.Zero(true),lib.Same(0),lib.Later(2),lib.Mixed(true,false),lib.Copy(false))`,
	)
	writeFile(t, filepath.Join(dir, "bounds", "check.go"), `package bounds
func Check(start,end int) int {
 if start>=end {return -1}
 return end-start
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import ("example.com/sample/bounds";"runtime";"strings")
func Input(value bool) int { return forwarded(value) }
func forwarded(flag bool) int { if flag {return 1}; return 0 }
func System()int{ local:=runtime.GOOS=="linux"; return system(local)+portable(true) }
func portable(active bool)int{ if active{return 1}; return 0 }
func system(linux bool)int{ if linux{return 1};return 0 }
func Report() int { return bridge[error](nil) }
func bridge[T error](v T) int { return message(v) }
func message(e any) int { if e==nil{return 0}; return 1 }
func Wrapper(x bool)int{return Always(x)}
func Always(x bool)int{if x{return 1};return 0}
func dead()int{return Always(false)}
func Pair(a,b bool)int{
 if a{
  if b{return 1}
  return 2
 }
 if b{return 3}
 return 4
}
func Zero(flag bool)int{if flag{return 0};return 1}
func Same(x int)int{if x>0{if x==2{return 2}};return 0}
func Later(x int)int{switch x{case 1:return 1;case 2:return 2};return 0}
func opaque()bool{return false}
func Mixed(tag,a bool)int{switch tag{case a&&opaque():return 1;default:return 0}}
func Window(start,end int) int { return bounds.Check(start+1,end+1) }
func First(items []int) int {if len(items)==0{return -1};return items[0]}
func Price(active bool) int {if active{return 1}; return 0}
func Copy(fast bool) int {if fast{return 1};return 0}
func Mode(s string) int {switch s{case "retry":return 2; default:return 1}}
func More(n int) int {if n==0{return 0};return 1}
func Sparse(n int) int {if n==0{return -1};return n}
func Mutable(n int) int {if n==0{return 0};return 1}
var disabled bool
var tag string
func Unknown(n int) int {
 if disabled{return -1}
 if strings.HasPrefix(tag,"old/"){return -3}
 if -n < -1{return -2}
 if n==0{return 0}
 return 1
}
type Options struct{ Retry bool; Trace bool; Names []string }
func Send(o Options) int {return attempt(o)}
func attempt(o Options) int {if o.Retry{return 2};return 1}
func Batch(o Options) int {if len(o.Names)>0{return 1};return 0}
func Matches(o Options,other []string)bool{return match(o.Names,other)}
func match(left,right []string)bool{
 if len(left)==0||len(right)==0{return false}
 return left[0]==right[0]
}
func Mutated(o Options) int {if o.Retry{return 2};return 1}
func Escaped(o Options) int {if o.Retry{return 2};return 1}
func Swapped(o Options) int {if o.Retry{return 2};return 1}
func Fall(s string) int {switch s{case "next":fallthrough;case "stop":return 2};return 1}
`)
	testPath := filepath.Join(dir, "lib", "workflow_test.go")

	const tests = `package lib_test
import ("testing";"io";"example.com/sample/lib")
type source struct{}
func (source) Read([]byte)(int,error){return 0,io.EOF}
func (source) WriteTo(io.Writer)(int64,error){return int64(lib.Copy(false)),nil}
func TestCopy(t *testing.T){
 if n,err:=io.Copy(io.Discard,source{});err!=nil||n!=0||lib.Copy(true)!=1{t.Fatal("copy")}
}
func ignored(){println(lib.Price(false),lib.Input(false))}
func width(lo,hi int) int {return lib.Window(lo,hi)}
func TestWindows(t *testing.T){
 cfg:=lib.Options{Trace:true}
 if lib.Send(cfg)!=1||lib.Batch(lib.Options{})!=0{t.Fatal("config")}
 if !lib.Matches(lib.Options{Names:[]string{"a","b"}},[]string{"a"}){t.Fatal("match")}
 x:=lib.Options{Retry:false}
 if len(t.Name())!=0{x.Retry=true}
 println(lib.Mutated(x),lib.Mutated(lib.Options{}))
 y:=lib.Options{}
 ptr:=&y.Retry
 *ptr=true
 println(lib.Escaped(y),lib.Escaped(lib.Options{}))
 z:=lib.Options{}
 if len(t.Name())!=0{z=lib.Options{Retry:true}}
 println(lib.Swapped(z),lib.Swapped(lib.Options{}))
 if lib.Always(true)!=1||lib.Pair(true,true)!=1||lib.Pair(false,false)!=4{t.Fatal("pair")}
 if lib.Later(1)!=1||lib.Same(1)!=0||lib.Mixed(true,true)!=0{t.Fatal("switch")}
 for _,tc:=range []struct{flag bool}{{}}{if lib.Zero(tc.flag)!=1{t.Fatal("zero")}}
 for _,tc:=range []struct{lo,hi int}{{0,2},{5,7}}{
  t.Run("window",func(t *testing.T){if width(tc.lo,tc.hi)!=2{t.Fatal("width")}})
 }
 if lib.Price(true)!=1||lib.First([]int{5})!=5{t.Fatal("price")}
 for _,mode:=range []string{"once"}{if lib.Mode(mode)!=1{t.Fatal("mode")}}
 for _,n:=range []int{1:1}{println(lib.Sparse(n))}
 for _,tc:=range [2]struct{n int}{{1}}{println(lib.More(tc.n))}
 for _,tc:=range []struct{n int}{{1}}{tc.n--;println(lib.Mutable(tc.n))}
 println(lib.Unknown(len(t.Name())),lib.Unknown(1),lib.Fall("next"),lib.Fall("other"))
}
`

	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	writeFile(t, testPath, tests)
	writeFile(t, filepath.Join(dir, "lib", "local_test.go"), `package lib
import "testing"
func TestPortable(t *testing.T){if portable(true)!=1{t.Fatal("literal")}}
`)

	check := func(shared bool, want ...string) {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var names, guards []string

		for _, issue := range issues {
			if issue.Kind == untestedBranchKind {
				names = append(names, strings.Split(issue.Message, "\"")[1])
			}

			if strings.Contains(issue.Message, "every caller of match guarantees") {
				guards = append(guards, issue.Message)
			}

			for _, name := range []string{"Input", "forwarded", "system", "message"} {
				if strings.Contains(issue.Message, "every caller of "+name+" guarantees") {
					t.Fatalf("unproven caller constraint: %s", issue.Message)
				}
			}
		}

		var wantGuards []string
		if shared {
			wantGuards = []string{
				`condition "len(left) == 0 || len(right) == 0" is always false here; every caller of match guarantees "len(left) != 0 && len(right) != 0"`,
			}
		}

		if !slices.Equal(guards, wantGuards) {
			t.Fatalf("shared guard = %v, want %v", guards, wantGuards)
		}

		slices.Sort(names)

		if !slices.Equal(names, want) {
			t.Fatalf("missing test branches %v, want %v:\n%s", names, want, joinMessages(issues))
		}
	}
	check(
		true,
		"Batch",
		"Check",
		"First",
		"Later",
		"Mode",
		"Pair",
		"Pair",
		"Price",
		"Zero",
		"attempt",
	)

	// Replaying only the cached findings would lose the explanation.
	opts.MaxStates = 1

	check(true, "Batch", "First", "Later", "Mode", "Price", "Zero", "attempt")

	report := new(observe.Report)
	opts.BranchReport = report

	check(true, "Batch", "First", "Later", "Mode", "Price", "Zero", "attempt")

	checkBranchReport(t, report, true)

	opts.MaxStates = 0

	writeFile(t, testPath, tests+`func TestMissingCases(t *testing.T){
 if lib.Matches(lib.Options{},nil){t.Fatal("empty")}
 if lib.Send(lib.Options{Retry:true})!=2||lib.Batch(lib.Options{Names:[]string{"day"}})!=1{t.Fatal("config")}
 if lib.Later(2)!=2||lib.Pair(true,false)!=2||lib.Pair(false,true)!=3||lib.Zero(true)!=0{t.Fatal("missing")}
 if lib.Window(7,4)!=-1||lib.Price(false)!=0||lib.Mode("retry")!=2||lib.First(nil)!=-1{t.Fatal("fallback")}
}`)
	check(false)
	checkBranchReport(t, report, false)
}

func checkBranchReport(t *testing.T, report *observe.Report, widened bool) {
	t.Helper()
	// Each global read counts once across both calls. The prefix
	// literal cannot be another reason for the unknown result.
	if !slices.ContainsFunc(report.Obstacles, func(o observe.Obstacle) bool {
		return o.Reason == "memory read" && o.Decisions == 2 && o.Alone == 2
	}) {
		t.Fatalf("misclassified memory reads: %+v", report.Obstacles)
	}

	limited := slices.ContainsFunc(report.Obstacles, func(o observe.Obstacle) bool {
		return o.Reason == "input limit" && o.Decisions > 0 && o.Example != ""
	})
	if limited != widened || report.Fixed == 0 || report.Unknown == 0 ||
		!widened &&
			report.Both == 0 || report.Decisions != report.Fixed+report.Both+report.Unknown {
		t.Fatalf("wrong branch report (widened=%v): %+v", widened, report)
	}
}

func TestClosedWorldFollowsRequestsThroughReturnedValues(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`for _,n:=range []int{-1,0,1}{println(lib.Publish(n),lib.Priority(n),lib.Retry(n),lib.Read(n),lib.Prepare(n),lib.Lookup(n),lib.Overwrite(n))}`,
	)
	writeFile(t, filepath.Join(dir, "request", "request.go"), `package request
type Plan struct{ Urgent bool }
type invalid struct{}
func (*invalid) Error() string { return "invalid" }
func Make(n int)(Plan,error){
 if n<0{return Plan{},&invalid{}}
 return Plan{Urgent:n>0},nil
}
func Classify(n int) (int,bool){return n,n>0}
func Ready(n int) bool{return n>0}
func Recover(n int)(retry bool){
 defer func(){retry=n>0}()
 return false
}
var fallback bool
func Mixed(n int)bool{
 if fallback{return n==1}
 return n==2
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import "example.com/sample/request"
func Publish(n int)int{
 plan,err:=request.Make(n)
 if err!=nil{return -1}
 if plan.Urgent{return 2}
 return 1
}
func Priority(n int)int{ if n>0{return 2};return 1 }
func Retry(n int)int{if request.Recover(n){return 1};return 0}
func Read(n int)int{if request.Mixed(n){return 1};return 0}
func Prepare(n int)int{ ready:=request.Ready(n);if ready{return 1};return 0 }
func Lookup(n int)int{ if _,ok:=request.Classify(n); ok{return 1};return 0 }
func Overwrite(n int)int{
 ok:=request.Ready(n)
 if ok{ok=request.Mixed(n)}
 if ok{return 1}
 return 0
}
`)
	path := filepath.Join(dir, "lib", "workflow_test.go")

	const workflow = `package lib_test
import("testing"; "example.com/sample/lib")
type request struct{size int}
func fixture(t *testing.T)request{t.Helper();return request{size:1}}
func TestPublish(t *testing.T){
 n:=fixture(t).size
 if lib.Publish(n)!=2||lib.Priority(n)<1||lib.Prepare(n)!=1||lib.Lookup(n)!=1{ t.Fatal("live") }
 println(lib.Retry(n),lib.Read(n),lib.Overwrite(n))
}
`

	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(test string, want ...string) {
		t.Helper()
		writeFile(t, path, workflow+test)

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var got []string

		for _, issue := range issues {
			switch issue.Kind {
			case untestedBranchKind, unassertedBranchKind, redundantBranchKind:
				got = append(got, issue.Kind+" "+strings.Split(issue.Message, "\"")[1])
			}
		}

		slices.Sort(got)

		if !slices.Equal(got, want) {
			t.Fatalf("branch proofs %v, want %v:\n%s", got, want, joinMessages(issues))
		}
	}
	check(
		"",
		"untested_branch Lookup",
		"untested_branch Make",
		"untested_branch Prepare",
		"untested_branch Priority",
		"untested_branch Publish",
		"untested_branch Publish",
	)

	const recovery = `func TestRequests(t *testing.T){
 if lib.Publish(-1)!=-1||lib.Publish(0)!=1||lib.Priority(0)<1||lib.Prepare(-1)!=0||lib.Lookup(-1)!=0{t.Fatal("other")}
}
`
	check(recovery, "unasserted_branch Priority")
	check(
		recovery + `func TestPriority(t *testing.T){if lib.Priority(1)!=2||lib.Priority(0)!=1{t.Fatal("wrong priority")}}`,
	)
}

func TestClosedWorldComparesBranchResults(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for i,err:=range []error{nil,lib.Failure{}}{
 result,finish:=lib.Emitter{}.Finish(err)
 original:=lib.Original(err)
 println(lib.Flush(err),result.Val,finish,lib.Record(err),lib.Distinct(float64(i)),lib.Decide(err),lib.Compound(i!=0,err),lib.Saved(err),lib.Emit()(err))
 n,e:=lib.Alter(original)
 m,f:=lib.Count(original)
 println(n,e,m,f)
}
println(lib.Box(nil),lib.Box(&lib.Failure{}),lib.NilOnly(nil),lib.NilOnly(new(int)))
println(lib.Shared(true,false)==1,lib.Shared(false,true)>0,lib.Shared(false,false)==2)
println(lib.Initial(true,true,1),lib.Initial(true,false,2),lib.Initial(false,false,1))
println(lib.Preferred(true),lib.Preferred(false)>0,lib.Select(1),lib.Select(3))
for _,a:=range []bool{false,true} {
 row,ok:=lib.Run(a)
 println(row.Rows,row.Batches,ok,lib.Captured(a),lib.Total(a),lib.Series(a,2))
 println(lib.Size(a),lib.Plan(a),lib.Label(a),lib.Quota(a),lib.Both(a),lib.Effect(a),lib.Risk(a,1),lib.Forward(a))
 n,ok:=lib.Packet(a);println(n,ok,lib.Inner(true,a),lib.Same(a),lib.Duplicate(a,a),lib.Observed(a));lib.Output(a)
}`)
	writeFile(t, filepath.Join(dir, "core", "core.go"), `package core
func Size(fast bool) int {if fast{return 2};return 1}
func Limit(fast bool) int {if fast{return 7};return 4}
func Rows(retry bool)int{ if retry{return 8};return 3 }
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import "example.com/sample/core"
type Failure struct{}
func(Failure) Error()string{return "bad"}
type Emitter struct{}
type Summary struct{Val int}
type Result struct{Rows, Batches int}
func Run(retry bool)(Result,bool){
 n:=core.Rows(retry)
 return Result{Rows:n,Batches:n+1},true
}
func Total(retry bool)int{if retry{return 1};return 4}
func Captured(retry bool)int{if retry{return 1};return 4}
func Series(fast bool,n int)int{if fast{return n};return n+1}
func(Emitter) Finish(err error)(Summary,error){if err!=nil{return Summary{},err};return Summary{},nil}
func Flush(err error)error{if e:=Original(err); e!=nil{return e};return nil}
func Original(err error)error{println("called");return err}
func Record(err error)error{if err!=nil{return err};println("complete");return nil}
func Alter(err error)(int,error){if err!=nil{return 0,err};return 1,nil}
func Box(err *Failure)error{if err==nil{return nil};return err}
func Distinct(x float64)float64{if x==0{return 0};return x}
func Count(err error)(int,error){if err!=nil{return 1,err};return 2,nil}
func Decide(err error)error{if !(err!=nil){err=nil};return err}
func Compound(enabled bool,err error)error{if enabled&&err!=nil{return err};return nil}
func Saved(err error)error{bad:=err!=nil;println(bad);if !bad{err=nil};return err}
func NilOnly(p *int)*int{if p!=nil{return p};return nil}
func Shared(a,b bool)int{if a||b{return 1};return 2}
func Initial(active,b bool,n int)int{if !active{return 9};if t:=b;t{return n};return n}
func Emit()func(error)error{return func(err error)error{if err!=nil{return err};return nil}}
func Size(b bool)int{return core.Size(b)+1}
func Forward(b bool)int{return core.Limit(b)}
func Plan(b bool)int{n:=1;if !(b) {n=2};return n+2}
func Label(b bool)string{if b{return "ab"};return "ac"}
func Quota(b bool)int{if b{return 4};return 1}
func Packet(b bool)(int,bool){if b{return 5,true};return 6,true}
func Both(b bool)int{if b{return 3};return 8}
func Effect(b bool)int{if b{println("effect");return 2};return 1}
func Risk(b bool,n int)int{if b{return 4/n};return 1}
func Inner(active,b bool)int{if !active{return 1};if b{return 2};return 1}
func Duplicate(active,b bool)int{const n=2; if !active{return 9};if b{return n};return 2}
func Preferred(b bool)int{if b{return 2};return 1}
func Select(n int)bool{switch n{case 0:return true;case 1,2:return false};return false}
func Same(b bool)int{if b{return 1};return 1}
func Observed(b bool)int{if b{return 7};return 9}
`)
	writeFile(t, filepath.Join(dir, "lib", "report.go"), `package lib
import "testing"
func Message(b bool)int{if b{return 10};return 11}
func Output(b bool){
 testing.Main(func(string,string)(bool,error){return true,nil},[]testing.InternalTest{
  {Name:"Demo",F:func(t *testing.T){ t.Errorf("production %d",Message(b)) }},
 },nil,nil)
}
`)
	testPath := filepath.Join(dir, "lib", "workflow_test.go")

	const tests = `package lib_test
import("testing";"strings";"example.com/sample/lib")
func atLeast(x,min int)bool{return x>=min}
func size(b bool)int{return lib.Size(b)}
func requireConsistent(t *testing.T, row lib.Result){
 t.Helper()
 if row.Batches-row.Rows!=1 { t.Error("missing batch") }
}
func alias(x *lib.Result){global=x.Rows}
var global int
func TestRun(t *testing.T){
 if lib.Inner(false,true)!=1||lib.Inner(false,false)!=1||lib.Inner(true,false)<1||lib.Inner(true,true)<1{t.Fatal("inner")}
 if lib.NilOnly(nil)!=nil{t.Fatal("nil")}
 if lib.Shared(true,false)!=1||lib.Shared(false,true)<1||lib.Shared(false,false)!=2{t.Fatal("shared")}
 if lib.Initial(true,true,1)!=1||lib.Initial(true,false,2)!=2||lib.Initial(false,false,1)!=9{t.Fatal("init")}
 if lib.Duplicate(true,true)!=2||lib.Duplicate(true,false)!=2||lib.Duplicate(false,false)!=9||lib.Same(true)!=lib.Same(false){t.Fatal("duplicate")}
 global=lib.Observed(true)
 for _,err:=range []error{nil,lib.Failure{}} {
  if n,got:=lib.Count(err);n<1||got!=err{t.Fatal("count")}
 }
 if global==lib.Observed(false){t.Fatal("escaped")}
 if size(false)!=2 || !atLeast(size(true),1){t.Fatal("size")}
 if lib.Forward(true)!=7||lib.Forward(false)!=4{t.Fatal("limit")}
 if lib.Quota(true)!=4||lib.Quota(false)<0{t.Fatal("quota")}
 if lib.Preferred(true)<=0||lib.Preferred(false)<=0{t.Fatal("preference")}
 prev:=0
 for _,tc:=range []struct{fast bool;n int}{{false,2},{true,0}}{
   n:=lib.Series(tc.fast,tc.n)
   if prev*n!=0{t.Fatal("previous iteration")}
   prev=n*(n-1)
 }
 t.Log(lib.Message(true),lib.Message(false))
 for _,tc:=range []struct{b bool}{{true},{false}} {
  t.Run("plan",func(t *testing.T){
    row,ok:=lib.Run(tc.b)
    if !ok{t.Fatal("empty")}
    requireConsistent(t,row)
    captured:=lib.Result{Rows:lib.Captured(tc.b)}
    alias(&captured)
    both:=lib.Total(tc.b)
    if both+both!=2&&both+both!=8{t.Fatal("total")}
    if n:=lib.Plan(tc.b);n<3{t.Fatalf("plan %d",n)}
    if s:=lib.Label(tc.b);len(s)!=2||!strings.HasPrefix(s,"a"){t.Fatal("label")}
    if n,ok:=lib.Packet(tc.b);!ok||n==0{t.Fatal("packet")}
    if n:=lib.Both(tc.b);n<0 || tc.b && n!=3 || !tc.b && n!=8{t.Fatal("both")}
    if lib.Effect(tc.b)<1 || lib.Risk(tc.b,1)<1{t.Fatal("unsafe")}
  })
 }
}
`
	writeFile(t, testPath, tests)
	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	check := func(want ...string) {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var (
			got, redundant []string
			duplicate      bool
		)

		for _, issue := range issues {
			if issue.Kind == untestedBranchKind {
				t.Errorf("an equivalent branch should not require a test: %v", issue)
			}

			if issue.Kind == "redundant_guard" && strings.Contains(issue.Message, `"return n"`) {
				duplicate = true
			}

			if issue.Kind == redundantBranchKind {
				redundant = append(redundant, strings.Split(issue.Message, "\"")[1])
			}

			if issue.Kind != unassertedBranchKind {
				continue
			}

			if RuleSeverity(issue.Kind) != SeverityError {
				t.Fatalf("expected blocker %v", issue)
			}

			got = append(got, strings.Split(issue.Message, "\"")[1])
		}

		slices.Sort(got)

		slices.Sort(redundant)

		wantRedundant := []string{
			"Decide",
			"Emit$1",
			"Finish",
			"Flush",
			"Initial",
			"NilOnly",
			"Preferred",
			"Select",
		}
		if !duplicate || !slices.Equal(redundant, wantRedundant) || !slices.Equal(got, want) {
			t.Fatalf(
				"redundant branches %v, unasserted %v, want unasserted %v:\n%s",
				redundant,
				got,
				want,
				joinMessages(issues),
			)
		}
	}
	check("Count", "Inner", "Label", "Message", "Packet", "Plan", "Quota", "Rows", "Size")
	writeFile(t, testPath, tests+`func TestExact(t *testing.T){
 if n,err:=lib.Count(nil);n!=2||err!=nil{t.Fatal("count")}
 if lib.Inner(true,true)!=2||lib.Inner(true,false)!=1{t.Fatal("inner")}
 if lib.Message(true)!=10||lib.Message(false)!=11{t.Fatal("message")}
 if size(true)!=3||lib.Plan(false)!=4||!strings.HasSuffix(lib.Label(true),"b")||lib.Quota(false)!=1{t.Fatal("retry")}
 if lib.Plan(true)!=3||strings.Index(lib.Label(false),"c")!=1{t.Fatal("default")}
 if n,_:=lib.Packet(true);n!=5{t.Fatal("on")}
 if n,_:=lib.Packet(false);n!=6{t.Fatal("off")}
 if row,_:=lib.Run(true);row.Rows!=8{t.Fatal("retry rows")}
 if row,_:=lib.Run(false);row.Rows!=3{t.Fatal("fast rows")}
}`)
	check()
}

func TestClosedWorldFindsRejectingChecks(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`for _,v:=range []bool{false,true}{row:=lib.Read(v);println(row.Count,row.Code,lib.Check(v),lib.Visible(v),lib.Another(v),lib.Nested(v),lib.One(),lib.Loop(nil,[]int{1}))}
 for _,s:=range []string{"#a"," #a/-us|x ","#a.v/-us|x","#a/us|x"}{println(lib.Region(s))}`,
	)
	writeFile(t, filepath.Join(dir, "core", "core.go"), `package core
func Score(full bool)int{if full{return 4};return 1}
func Note(full bool)string{if full{return "abc"};return "bcd"}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import("fmt";"strings";"example.com/sample/core")
type Row struct{Count int;Code string}
func Read(b bool)Row{return Row{Count:PlusOne(core.Score(b)),Code:core.Note(b)}}
func PlusOne(n int)int{return n+1}
func One()int{return PlusOne(0)}
func Another(b bool)int{return core.Score(b)+1}
func Nested(x bool)int{n,_:=pair(true);if x{return n};return 2}
func pair(b bool)(int,bool){if b{return 1,Flag()};return 1,false}
func Flag()bool{_,b:=pair(false);return b}
func Check(b bool)error{if !b{return fmt.Errorf("invalid")};return nil}
func Visible(active bool)int{n:=1;if active{n=2};return n}
func Loop(flags map[int]bool,values []int)int{for _,x:=range values{if flags[x]{println(x)};return 1};return 2}
func Region(s string)string{
 name,suffix,ok:=strings.Cut(strings.ToUpper(strings.TrimLeft(strings.TrimSpace(s),"!#")),"/")
 if !ok{return "unspecified"}
 if strings.Contains(name,".")||!strings.HasPrefix(suffix,"-"){return "invalid"}
 return name[1:]+suffix[:strings.LastIndex(suffix,"|")]
}
`)
	writeFile(t, filepath.Join(dir, "lib", "workflow_test.go"), `package lib_test
import("testing";"example.com/sample/lib")
func TestTable(t *testing.T){
 for _,tc:=range []struct{name string;full bool;want int}{{"fast",true,5},{"cold",false,2}}{
  t.Run(tc.name,func(t *testing.T){if n:=lib.Read(tc.full).Count;n!=tc.want{t.Errorf("count %d",n)}})
 }
}
func verify(t *testing.T,r lib.Row,want int) {t.Helper();if r.Count!=want||len(r.Code)!=3{t.Error("wrong row")}}
func TestFilteredRows(t *testing.T){
 for _,tc:=range []struct{full bool;want int}{{true,5},{false,2}}{
  if tc.full{t.Run("included",func(t *testing.T){if lib.Read(tc.full).Count!=tc.want{t.Fatal("filtered")}})}
 }
 for _,b:=range []bool{false,true}{
  child:=func(t *testing.T){if (lib.Visible(b)==2)!=b{t.Fatal("late")}}
  if b{t.Run("late",child)}
 }
 for _,b:=range []bool{true,false}{
  t.Run("skip",func(t *testing.T){if (lib.Visible(b)==2)!=b{t.Fatal("skipped")}})
  if b{t.SkipNow()}
 }
}
func TestViaHelper(t *testing.T){verify(t,lib.Read(true),5)}
func TestBounded(t *testing.T){
 n:=lib.Visible(false)
 if n!=1&&lib.PlusOne(0)==1{return}
 if n+lib.One()+lib.PlusOne(n-1)+lib.PlusOne(2*(n-1))+lib.PlusOne(3*(n-1))!=5{t.Fatal("skipped")}
}
func TestNested(t *testing.T){n:=lib.Nested(true);if n!=1&&!lib.Flag(){return};if n!=1{t.Fatal("skipped")}}
func TestSynthetic(t *testing.T){if lib.Loop(nil,[]int{2})!=1{t.Fatal("range")}}
func TestRegion(t *testing.T){if lib.Region(" !#!@a/-us|x ")!="A-US"{t.Fatal("region")}}
func TestInvalid(t *testing.T){
 for _,s:=range []string{"#a.v/-us|x","#a/us|x"}{
  t.Run(s,func(t *testing.T){if lib.Region(s)!="invalid"{t.Fatal("invalid")}})
 }
}
func TestInnerRows(t *testing.T){runTable(t)}
func runTable(t *testing.T){
 for _,tc:=range []struct{full bool;want int}{{true,5},{false,2}}{checkRow(t,tc.full,tc.want)}
}
func checkRow(t *testing.T,full bool,want int){if lib.Read(full).Count!=want{t.Fatal("row")}}
func TestReadTwice(t *testing.T){
 x:=lib.Read(true).Count
 if x<0{return}
 if x!=5{t.Error("score")}
 if x!=5{t.Fatal("stop")}
 if x!=5{t.Error("after fatal")}
}
func disabled(t *testing.T){t.Helper();t.SkipNow()}
func TestDisabledHelper(t *testing.T){
 x:=lib.Read(true)
 if x.Count!=5{disabled(t)}
 verify(t,x,5)
}
func TestDisabledClosure(t *testing.T){
 stop:=func(){t.SkipNow()}
 stop()
 if lib.Read(true).Count!=5{t.Fatal("disabled")}
}
func stopA(t *testing.T){if t.Name()==""{stopB(t)};t.SkipNow()}
func stopB(t *testing.T){stopA(t)}
func TestRecursiveExit(t *testing.T){
 if t.Name()==""{stopA(t)}else{stopB(t)}
 if lib.Read(true).Count!=5{t.Fatal("disabled")}
}
func TestDisabledRegistration(t *testing.T){
 name:=t.Name()
 child:=func(t *testing.T){if lib.Read(true).Count!=5{t.Fatal(name)}}
 t.Skip("disabled")
 t.Run("late",child)
 t.Run("child",func(t *testing.T){if lib.Read(true).Count!=5{t.Fatal("not run")}})
 if lib.Read(true).Count!=5{t.Fatal("disabled")}
}
func TestCompound(t *testing.T){if lib.Read(true).Count!=5||len(t.Name())==0{t.Fatal("partial")}}
func TestSkippedHelper(t *testing.T){x:=lib.Read(true);if x.Count!=5{return};verify(t,x,5)}
func TestBothCalls(t *testing.T){if lib.Read(true).Count==lib.Read(false).Count{t.Fatal("collapsed")}}
func TestCheck(t *testing.T){if lib.Check(len(t.Name())>0)!=nil{t.Error("check")}}
func TestVisible(t *testing.T){
 for _,b:=range [2]bool{true,false}{if (lib.Visible(b)==2)!=b{t.Fatal("selection")}}
}
func TestNeverReached(t *testing.T){if lib.Read(true).Count==5{return};if lib.Read(true).Count!=5{t.Fatal("excluded")}}
func TestSkipsAfterChange(t *testing.T){if lib.Read(true).Count!=5{return};if lib.Read(true).Count!=5{t.Fatal("excluded")}}
func TestSameResult(t *testing.T){if lib.Read(true).Count!=lib.Another(true){t.Fatal("equal")}}
func unused(t *testing.T){if lib.Read(true).Count!=5{t.Fatal("unused")}}
`)

	report := new(observe.Report)

	opts := Options{ClosedWorld: true, BranchReport: report, MaxStates: 3}
	if _, err := LintRepository(t.Context(), nil, dir, opts, nil); err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, edit := range report.Changes {
		name := edit.Function[strings.LastIndexByte(edit.Function, '.')+1:]
		if edit.Operand {
			name += " operand" + edit.Position[strings.LastIndexByte(edit.Position, ':'):]
		}

		for _, w := range edit.Checks {
			test := w.Test[strings.LastIndexByte(w.Test, '.')+1:]
			if w.Check == "" {
				t.Fatal("missing failure location")
			}

			var rows []int
			for _, frame := range w.Via {
				rows = append(rows, frame.Row)
			}

			rows = append(rows, w.Row)
			got = append(
				got,
				fmt.Sprintf("%s %t %s %v %s", name, edit.Keep, test, rows, w.Baseline),
			)
		}
	}

	slices.Sort(got)

	want := []string{
		"Check true TestCheck [0] unknown, opposite outcome passes",
		"Region operand:33 false TestInvalid [2] passes",
		"Region operand:33 true TestRegion [0] passes",
		"Region operand:5 false TestInvalid [1] passes",
		"Region operand:5 true TestRegion [0] passes",
		"Region true TestInvalid [1] passes",
		"Region true TestInvalid [2] passes",
		"Region true TestRegion [0] passes",
		"Score false TestBothCalls [0] passes",
		"Score false TestCompound [0] unknown",
		"Score false TestInnerRows [0 1 0] passes",
		"Score false TestReadTwice [0] passes",
		"Score false TestReadTwice [0] passes",
		"Score false TestTable [1] passes",
		"Score false TestViaHelper [0 0] passes",
		"Score true TestBothCalls [0] passes",
		"Score true TestInnerRows [0 2 0] passes",
		"Score true TestTable [2] passes",
		"Visible false TestVisible [1] passes",
		"Visible true TestVisible [2] passes",
	}
	if !slices.Equal(got, want) || report.Unasserted != 2 || report.Rejected != 9 ||
		report.Required != 1 {
		t.Fatalf("checks %v, want %v. Report %+v", got, want, report)
	}

	checkOverlap(t, report.TestOverlap)
}

func checkOverlap(t *testing.T, overlap []observe.TestOverlap) {
	t.Helper()

	var groups []string

	for _, group := range overlap {
		var names []string
		for _, test := range group.Tests {
			names = append(names, test[strings.LastIndexByte(test, '.')+1:])
		}

		groups = append(groups, fmt.Sprintf("%s %d", strings.Join(names, " "), len(group.Changes)))
	}

	if !slices.Equal(
		groups,
		[]string{"TestBothCalls TestInnerRows TestTable 2", "TestReadTwice TestViaHelper 1"},
	) {
		t.Fatalf("overlap %+v", overlap)
	}
}
