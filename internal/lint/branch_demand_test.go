package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

type branchFixture struct {
	entry, core, lib, tests string
	maxStates               int
}

func (f branchFixture) analyze(t *testing.T) ([]Issue, *observe.Report) {
	t.Helper()
	dir := newTestModule(t)
	writeTestMain(t, dir, f.entry)

	if f.core != "" {
		writeFile(t, filepath.Join(dir, "core", "core.go"), f.core)
	}

	writeFile(t, filepath.Join(dir, "lib", "lib.go"), f.lib)

	if f.tests != "" {
		writeFile(t, filepath.Join(dir, "lib", "workflow_test.go"), f.tests)
	}

	report := new(observe.Report)
	opts := Options{ClosedWorld: true, BranchReport: report, MaxStates: f.maxStates}

	issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	return issues, report
}

// Two different values can pass the same check. Test that check on
// every feasible return, including the ones introduced by an edit.
func TestClosedWorldComparesRequiredOutcomes(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{
		entry: `println(lib.Load(true,false).Data.Rows[0],lib.Load(false,true).Data.Rows[0])`,
		core: `package core
type Result struct{Rows [1]int}
func Read(enabled,mode bool)Result{
 if !enabled{return Result{}}
 if mode{return Result{[1]int{7}}}
 return Result{[1]int{4}}
}
`,
		lib: `package lib
import "example.com/sample/core"
type Packet struct{Data core.Result; Meta string}
func Load(enabled,mode bool)Packet{return Packet{Data:core.Read(enabled,mode),Meta:"source"}}
`,
		tests: `package lib_test
import("testing"; "example.com/sample/lib")
func TestPositive(t *testing.T){
 if lib.Load(true,len(t.Name())>5).Data.Rows[0]<1{t.Fatal("empty")}
}
func positive(t *testing.T,n int){t.Helper();if n<1{t.Fatal("empty")}}
func TestHelper(t *testing.T){positive(t,lib.Load(true,len(t.Name())>5).Data.Rows[0])}
func TestSkipped(t *testing.T){
 n:=lib.Load(false,len(t.Name())>5).Data.Rows[0]
 if n>1{return}
 if n!=0{t.Fatal("unreachable after edit")}
}
func TestMixed(t *testing.T){
 if lib.Load(true,len(t.Name())>5).Data.Rows[0]<6{t.Fatal("unknown")}
}
`,
	}).analyze(t)

	got := exactWitnesses(report)
	if len(got) != 2 || !strings.HasSuffix(got[0], ".TestHelper") ||
		!strings.HasSuffix(got[1], ".TestPositive") {
		t.Fatalf("unexpected outcome proof %v, report %+v", got, report)
	}
}

// Symbols can cancel before a shared effect. Observing an intermediate
// value, ordering wrapped integers, or calling a function twice changes
// what is safe to simplify.
func TestClosedWorldComparesSymbolicBranchEffects(t *testing.T) {
	t.Parallel()
	issues, report := (branchFixture{
		entry: `for _,n:=range []int{-3,10}{
 for _,b:=range []bool{false,true} {
  println(lib.Move(b,n,7,n),lib.Tie(n,3),lib.Match(b,n,7),lib.Overflow(b,n,7),lib.Leak(b,n,7),lib.Partial(b,n,7),lib.Call(b),lib.Signed(float64(n)),lib.Flags(b),lib.Width(uint8(n)))
  lib.Publish(b,n,7)
  println(lib.Converted(b,n))
  xs:=[]int{n}
  if b{xs=nil}
  println(len(lib.Filter(xs,xs)),lib.Empty(xs),lib.Setup(xs),lib.Panics(xs),lib.Second(b))
  lib.Visit(xs)
  println(lib.Identity("bad"))
 }}`,
		lib: `package lib
func Move(b bool, start,end,offset int) int {
 if b {start+=offset;end+=offset}
 return start-end
}
func Tie(x,y int)int {if x==y{return x+3};return 3+y}
func Match(b bool,x,y int)bool{if b{x++;y++};return x==y}
func Publish(b bool,x,y int){if b{x+=y;x+=y}else{x+=2*y};println(x)}
func Converted(b bool,x int)int{
 if b {}
 if bool(b){x=x+1-1}
 return x
}
func Flags(b bool)bool{if b{return false};return !b}
func Overflow(b bool,x,y int)bool{if b{x++;y++};return x<y}
func Leak(b bool,x,y int)int{if b{x++;y++};println(x);return x-y}
func Partial(b bool,x,y int)int{if b{x++;y+=2};return x-y}
var n int
func next()int{n++;return n}
func Call(b bool)int{if b{return next()-next()};return 0}
func Width(x uint8)int{if x+128==x-128{return 256};return 0}
func Filter(xs,out []int) []int{
 if len(xs)==0{return out}
 for _,v:=range xs{out=append(out,v)}
 return out
}
func Visit(xs []int){
 if len(xs)==0{return}
 for _,v:=range xs{println(v)}
}
func Empty(xs []int)bool{
 if len(xs)==0{return false}
 for _,v:=range xs{if v==0{return false}}
 return true
}
func Setup(xs []int)int{if len(xs)==0{return 0};println(len(xs));return len(xs)}
func Panics(xs []int)int{if len(xs)==0{return 0};_ = xs[0];return len(xs)}
func Second(b bool)int{if b{return 0};for i:=0;i<2;i++{if i==1{return 1}};return 0}
func Identity(s string)string{
 if s=="bad"{return "bad"}
 if len(s)==3{return s}
 println(s)
 return s
}
func Signed(x float64)float64{if x==0{return 0};return x}
`,
	}).analyze(t)

	var got []string

	for _, issue := range issues {
		if issue.Kind == redundantBranchKind {
			got = append(got, strings.Split(issue.Message, "\"")[1])
		}
	}

	slices.Sort(got)

	// Go drops Converted's empty guard and reuses b for bool(b).
	// The single surviving branch cannot be tied to the first read.
	if !slices.Equal(got, []string{"Filter", "Match", "Move", "Publish", "Tie", "Visit"}) {
		t.Fatalf("symbolic simplifications %v\n%s", got, joinMessages(issues))
	}

	// The syntax lint already covers Flags. The explanation still proves
	// the edit, without also emitting a redundant_branch for the same guard.
	if !slices.ContainsFunc(report.Changes, func(c observe.Change) bool {
		return strings.HasSuffix(c.Function, ".Flags") && !c.Keep && c.Proof == "equivalent"
	}) || !hasIssueKind(issues, "redundant_guard") {
		t.Fatalf("missing boolean proof %+v", report.Changes)
	}
}

// Preserve correlations between uses of the same input without
// sharing the unknown values of two separate invocations.
func TestClosedWorldSymbolicResultsUseTheActualArguments(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{
		entry: `for _,b:=range []bool{false,true} {println(lib.Offset(b,lib.Next()),lib.Same(lib.Next()))}`,
		lib: `package lib
var state int
func Next() int {state++;return state}
func offset(b bool, n int)(int,error){
 if b{return n+2,nil}
 return n+1,nil
}
func Offset(b bool,n int)int{x,_:=offset(b,n);return x-1}
func Difference(a,b int)(int,bool){return a-b,true}
func Same(n int)int{v,_:=Difference(n,n);return v}
`,
		tests: `package lib_test
import("testing";"example.com/sample/lib")
func TestShared(t *testing.T){
 n:=lib.Next()
 if lib.Offset(true,n)-n!=1{t.Fatal("delta")}
}
func TestDistinct(t *testing.T){
 if lib.Offset(true,lib.Next())-lib.Next()!=1{t.Fatal("two calls")}
}
func TestTuple(t *testing.T){
 n:=lib.Next()
 if lib.Same(n)!=0 {t.Fatal("same argument")}
}
func TestWrap(t *testing.T){
 n:=lib.Next()
 if lib.Offset(true,n)<=n {t.Fatal("overflow possible")}
}
`,
	}).analyze(t)

	if report.Rejected != 1 {
		t.Fatalf("unexpected effects %+v", report)
	}

	rejected := exactWitnesses(report)
	if len(rejected) != 1 || !strings.HasSuffix(rejected[0], ".TestShared") {
		t.Fatalf("rejected %v", rejected)
	}
}

// A preceding test exit constrains the other values returned by that
// invocation. A non-fatal check or a second call cannot do the same.
func TestClosedWorldConditionalTupleResults(t *testing.T) {
	t.Parallel()
	issues, report := (branchFixture{
		entry: `for _,b:=range []bool{false,true}{
  a,e:=lib.Read(b,b);println(a,e)
  a,e=lib.Wrap(b);println(a,e)
  a,e=lib.Partial(b);println(a,e)
  a,e=lib.Swapped(b);println(a,e)
  c,ok:=lib.Lookup(b);println(c,ok)
  c,ok=lib.Text(c);println(c,ok)
  val,err:=lib.Box(b);println(val,err)
  a,e=lib.History(b);println(a,e)
 }`,
		core: `package core
import "errors"
func Read(ok,full bool)(int,error){
 if !ok{return 0,errors.New("failed")}
 if full{return 42,nil}
 return 41,nil
}
func Partial(ok bool)(int,error){if ok{return 42,nil};return 1,errors.New("partial")}
func Typed(b bool)(*int,error){if b{return nil,errors.New("bad")};return nil,nil}
func Again(b,full bool)(int,error){if !b{return 42,errors.New("skip")};if full{return 42,nil};return 41,nil}
func Text(s string)(string,bool){if s=="bad"{return s,false};return s,true}
func Lookup(b bool)(string,bool){if b{return "ok",true};return "",false}
`,
		lib: `package lib
import "example.com/sample/core"
func Read(b,full bool)(int,error){return core.Read(b,full)}
func Wrap(b bool)(int,error){x,err:=core.Read(b,true);if err!=nil{return 0,err};return x,nil}
func Partial(b bool)(int,error){x,err:=core.Partial(b);if err!=nil{return 0,err};return x,nil}
func Swapped(b bool)(int,error){x,_:=core.Read(b,true);_,err:=core.Read(!b,true);if err!=nil{return 0,err};return x,nil}
func History(b bool)(int,error){return core.Again(b,b)}
func Box(b bool)(any,error){_,err:=core.Typed(b);if err!=nil{return nil,err};return nil,nil}
func Text(s string)(string,bool){v,ok:=core.Text(s);if !ok{return "bad",false};return v,true}
func Lookup(b bool)(string,bool){x,ok:=core.Lookup(b);if !ok{return "",false};return x,true}
`,
		tests: `package lib_test
import("testing"; "example.com/sample/core")
func TestFatal(t *testing.T){
 v,err:=core.Read(len(t.Name())>1,true)
 if err!=nil{t.Fatal(err)}
 if v!=42 {t.Fatal("answer")}
}
func TestNonfatal(t *testing.T){
 v,err:=core.Read(len(t.Name())>1,true)
 if err!=nil {t.Error(err)}
 if v!=42 {t.Fatal("answer")}
}
func TestOtherCall(t *testing.T){
 b:=len(t.Name())>1
 v,_:=core.Read(b,true)
 _,err:=core.Read(!b,true)
 if err!=nil{t.Fatal(err)}
 if v!=42 {t.Fatal("answer")}
}
func TestPrevious(t *testing.T){
 prev,_:=core.Again(true,true)
 for i:=0;i<2;i++{
  v,e:=core.Again(i==1,true)
  old:=prev
  prev=v
  if e!=nil{continue}
  if old!=42{t.Fatal("previous value")}
 }
}
func TestBothPossible(t *testing.T){
 b:=len(t.Name())>1
 v,err:=core.Read(b,b)
 if err!=nil{t.Fatal(err)}
 if v!=42 {t.Fatal("answer")}
}
`,
	}).analyze(t)

	var names []string

	for _, issue := range issues {
		if issue.Kind == redundantBranchKind &&
			strings.Contains(issue.Message, "return the results of") {
			names = append(names, strings.Split(issue.Message, "\"")[1])
		}
	}

	slices.Sort(names)

	if !slices.Equal(names, []string{"Lookup", "Wrap"}) {
		t.Fatalf("joint returns %v, issues %s", names, joinMessages(issues))
	}

	exact := exactWitnesses(report)
	if len(exact) != 1 || !strings.HasSuffix(exact[0], ".TestFatal") {
		t.Fatalf("expected one conditional witness, got %v, changes %+v", exact, report.Changes)
	}
}

func exactWitnesses(report *observe.Report) []string {
	var rejected []string

	for _, change := range report.Changes {
		for _, w := range change.Checks {
			rejected = append(rejected, w.Test)
		}
	}

	return rejected
}

func TestClosedWorldFindsRejectingChecks(t *testing.T) {
	t.Parallel()
	_, report := (branchFixture{
		entry: `for _,v:=range []bool{false,true}{row:=lib.Read(v);println(row.Count,row.Code,lib.Check(v),lib.Visible(v),lib.Another(v),lib.Nested(v),lib.One(),lib.Loop(nil,[]int{1}))}
 for _,s:=range []string{"#a"," #a/-us|x ","#a.v/-us|x","#a/us|x"}{println(lib.Region(s),lib.Priced(len(s)))}`,
		core: `package core
func Score(full bool)int{if full{return 4};return 1}
func Note(full bool)string{if full{return "abc"};return "bcd"}
`,
		lib: `package lib
import("fmt";"strings";"example.com/sample/core")
type Row struct{Count int;Code string}
func Read(b bool)Row{return Row{Count:PlusOne(core.Score(b)),Code:core.Note(b)}}
func PlusOne(n int)int{return n+1}
func minimum(n int)int{if n<0{println(n)};if n==0{println("empty")};return 1}
func Priced(n int)int{if minimum(n)>0{return PlusOne(4)};return PlusOne(1)}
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
`,
		tests: `package lib_test
import("testing";"example.com/sample/lib")
func TestTable(t *testing.T){
 cases:=[]struct{name string;full bool;want int}{{"fast",true,5},{"cold",false,2}}
 for _,tc:=range cases{
  t.Run(tc.name,func(t *testing.T){
   label:=struct{v string}{v:tc.name}
   want:=tc.want
   if n:=lib.Read(tc.full).Count;n!=want{t.Errorf("%s count %d",label.v,n)}
  })
 }
}
func verify(t *testing.T,r lib.Row,want int) {t.Helper();if r.Count!=want||len(r.Code)!=3{t.Error("wrong row")}}
func TestExitBeforeRow(t *testing.T){
 for _,tc:=range []struct{full bool;want int}{{true,5},{false,2}}{
  if tc.full{t.SkipNow()}
  if lib.Read(tc.full).Count!=tc.want{t.Fatal("after earlier skip")}
 }
}
func TestExitBeforeHelper(t *testing.T){
 cases:=[]struct{full bool;want int}{{true,5},{false,2}}
 for _,tc:=range cases{
  if tc.full{t.SkipNow()}
  checkRow(t,tc.full,tc.want)
 }
}
func TestFilteredRows(t *testing.T){
 cases:=[]struct{full bool;want int}{{true,5},{false,2}}
 alias:=cases;alias[0].full=false
 for _,tc:=range cases{
  if lib.Read(tc.full).Count!=tc.want{t.Fatal("modified through an alias")}
 }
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
func TestPrice(t *testing.T){if lib.Priced(len(t.Name()))!=5{t.Fatal("price")}}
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
 cases:=[]struct{full bool;want int}{{true,5},{false,2}}
 {for _,tc:=range cases{checkRow(t,tc.full,tc.want)}}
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
`,
		maxStates: 3,
	}).analyze(t)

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
				fmt.Sprintf("%s %t %s %v", name, edit.Keep, test, rows),
			)
		}
	}

	slices.Sort(got)

	want := []string{
		// TestCheck and TestCompound have no proven passing baseline.
		// Nested logging must not crowd out the caller's result.
		"Priced false TestPrice [0]",
		"Region operand:33 false TestInvalid [2]",
		"Region operand:33 true TestRegion [0]",
		"Region operand:5 false TestInvalid [1]",
		"Region operand:5 true TestRegion [0]",
		"Region true TestInvalid [1]",
		"Region true TestInvalid [2]",
		"Region true TestRegion [0]",
		"Score false TestBothCalls [0]",
		"Score false TestInnerRows [0 1 0]",
		"Score false TestReadTwice [0]",
		"Score false TestReadTwice [0]",
		"Score false TestTable [1]",
		"Score false TestViaHelper [0 0]",
		"Score true TestBothCalls [0]",
		"Score true TestInnerRows [0 2 0]",
		"Score true TestTable [2]",
		"Visible false TestVisible [1]",
		"Visible true TestVisible [2]",
	}
	if !slices.Equal(got, want) || report.Unasserted != 2 || report.Rejected != 10 {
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
