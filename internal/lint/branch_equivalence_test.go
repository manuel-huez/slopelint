package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestClosedWorldModelsSingleEdits(t *testing.T) {
	t.Parallel()

	issues, report := (branchFixture{
		entry: `for _,x:=range []int8{-8,12}{
 println(lib.Floor(x,5),lib.Adjust(true,x,7),lib.Adjust(false,x,3))
 println(lib.Effect(x),lib.Divide(x),lib.Wrap(x),lib.Word(int(x)))
 lib.Publish(int(x),[]byte{1})
}`,
		core: `package core
func Higher(x,y int8)int8{if x>y{return x};return y}
`,
		lib: `package lib
import "example.com/sample/core"
func Floor(x,y int8)int8{if x<y{return y};return core.Higher(x,y)}
func Adjust(special bool,x,n int8)int8{if special{return core.Higher(x,n)};return core.Higher(x,7)}
func Effect(x int8)int8{if x<0{println(x);return 0};return max(x,0)}
func Divide(x int8)int8{if x==0{return 0};return x/x}
func Wrap(x int8)bool{if x+1<x{return true};return false}
func Word(x int)int{
 if x==2147483647{
  if x+1<x{return 1}
 }
 return 0
}
func Publish(n int,b []byte){if n>0 && len(b)<n {println(n)}}
`,
		tests: `package lib_test
import("testing";"example.com/sample/lib")
func TestAdjust(t *testing.T){
 if lib.Adjust(true,3,7)!=7 || lib.Adjust(false,4,0)!=7{t.Error("wrong cutoff")}
}
`,
	}).analyze(t)

	var got []string

	for _, issue := range issues {
		if issue.Kind == redundantBranchKind {
			got = append(got, strings.Split(issue.Message, "\"")[1])
		}
	}

	slices.Sort(got)

	if !slices.Equal(got, []string{"Adjust", "Floor", "Publish"}) {
		t.Fatalf("unsafe or missing edit %v\n%s", got, joinMessages(issues))
	}

	if report.Modeled == 0 || report.Counterexamples == 0 {
		t.Fatalf("missing comparisons %+v", report.Changes)
	}

	checkModelResults(t, report.Changes)
}

func TestClosedWorldRejectsImpossibleExamples(t *testing.T) {
	t.Parallel()

	fixture := branchFixture{
		entry: "println(lib.Address(7), lib.Ready(nil,nil,nil))",
		lib: `package lib
var number int
func Ready(n *int, m map[int]int, c chan int)bool{
 if n!=nil && m!=nil && c!=nil {return true}
 return false
}
func Address(x int)int{
 if &number==nil || Address==nil {return x+1}
 return x
}
`,
	}
	if strconv.IntSize == 64 {
		fixture.entry += "; println(lib.Wide(9))"
		fixture.lib += `func Wide(x int)int{
 if x==0x17fffffff && x+1<x{return 1}
 return 0
}
`
	}

	_, report := fixture.analyze(t)

	var found bool

	for _, change := range report.Changes {
		if change.Keep || change.Counterexample == nil {
			continue
		}

		if !strings.HasSuffix(change.Function, ".Ready") {
			t.Fatalf("impossible input for %+v: %+v", change.Redirect, change.Counterexample)
		}

		e := change.Counterexample
		if !slices.Equal(
			e.Arguments,
			[]string{"new(int)", "make(map[int]int)", "make(chan int)"},
		) ||
			!slices.Equal(e.Before, []string{"true"}) ||
			!slices.Equal(e.After, []string{"false"}) {
			t.Fatalf("invalid non-nil inputs %+v", e)
		}

		found = true
	}

	if !found {
		t.Fatal("missing non-nil counterexample")
	}
}

func checkModelResults(t *testing.T, changes []observe.Change) {
	t.Helper()

	var got []string

	for _, change := range changes {
		name := change.Function[strings.LastIndex(change.Function, ".")+1:]
		if change.Proof == "equivalent" {
			got = append(got, fmt.Sprintf("%s %t %s", name, change.Keep, change.EquivalentFor))
		}

		e := change.Counterexample
		if e == nil || change.Keep {
			continue
		}

		if name == "Word" || name == "Wrap" {
			got = append(
				got,
				fmt.Sprintf("%s %d %v %v %v", name, e.IntBits, e.Arguments, e.Before, e.After),
			)
		}
	}

	slices.Sort(got)

	want := []string{
		"Adjust false production and test callers",
		"Floor false all inputs",
		"Publish true all inputs",
		"Word 32 [2147483647] [1] [0]",
		"Word 32 [2147483647] [1] [0]",
		"Wrap 64 [127] [true] [false]",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("proofs and distinguishing inputs %v, want %v", got, want)
	}
}

func TestClosedWorldSeparatesCallersAndAssertions(t *testing.T) {
	t.Parallel()

	fixture := branchFixture{
		entry: `println(lib.Price(lib.Option{"fast",1}),lib.Price(lib.Option{"slow",9}),lib.Label("fast"),lib.Label("slow"),lib.Pick(1))
println(lib.Pair([]int{1},[]int{2}))`,
		lib: `package lib
type Option struct{Mode string; Count int8}
func Price(o Option)int8{
 if o.Mode=="fast" {return o.Count}
 return 1
}
func Pick(x int)int{ if x==0{return 1}; return 2 }
func Pair(x,y []int)int{
 if len(x)==0||len(y)==0{return 0}
 return len(x)+len(y)
}
func Label(mode string)string{
 if mode=="fast"{return "one"}
 return "two"
}
`,
		tests: `package lib_test
import ("testing";"example.com/sample/lib")
func TestQuote(t *testing.T){
 if lib.Price(lib.Option{"fast",7})!=7{t.Fatal("custom price")}
 if lib.Price(lib.Option{"slow",1})!=1{t.Fatal("base price")}
 if lib.Pick(0)!=1{t.Fatal("zero price")}
 if lib.Label("fast")!="one"{t.Fatal("wrong name")}
}
`,
	}
	issues, report := fixture.analyze(t)

	var got []string

	for _, edit := range report.Changes {
		if edit.Keep || edit.Counterexample == nil {
			continue
		}

		name := edit.Function[strings.LastIndexByte(edit.Function, '.')+1:]
		if name == "Label" {
			got = append(
				got,
				fmt.Sprintf(
					"%s %v %v %v",
					name,
					edit.Counterexample.Arguments,
					edit.Counterexample.Before,
					edit.Counterexample.After,
				),
			)

			continue
		}

		if name == "Price" && len(edit.Checks) == 1 {
			got = append(
				got,
				fmt.Sprintf(
					"%s %s %s %s",
					name,
					edit.EquivalentFor,
					edit.Proof,
					edit.Checks[0].Baseline,
				),
			)
		}
	}

	slices.Sort(got)

	want := []string{
		`Label ["fast"] ["one"] ["two"]`,
		"Price production callers check rejects change passes",
	}

	if !slices.Equal(got, want) || hasIssueKind(issues, redundantBranchKind) ||
		!hasIssueKind(
			issues,
			"redundant_condition",
		) || !hasIssueKind(issues, unassertedBranchKind) {
		t.Fatalf("wrong scope %v, changes %+v\n%s", got, report.Changes, joinMessages(issues))
	}

	checkRejectedEdits(t, issues)
}

// Both checks reject a production-safe edit. For Price the opposite edit
// is unasserted. For Pick the flow checker also knows the test-only path.
func checkRejectedEdits(t *testing.T, issues []Issue) {
	t.Helper()

	var got []string

	for _, issue := range issues {
		if issue.Kind != testOnlyGuardKind {
			continue
		}

		if !strings.Contains(issue.Message, "TestQuote") ||
			!strings.Contains(issue.Message, "would fail if reached") {
			t.Fatalf("missing test evidence %q", issue.Message)
		}

		name, _, _ := strings.Cut(issue.Message, ",")
		got = append(got, name)
	}

	slices.Sort(got)

	if !slices.Equal(got, []string{`in "Pick"`, `in "Price"`}) {
		t.Fatalf("expected one warning per rejected edit, got %v", got)
	}
}

func TestClosedWorldReplaysRelevantChecks(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, "println(lib.Pick(1))")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Pick(x int)int{if x==0{return 1};return 2}
`)

	scan := func(check string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib_test
import ("testing";"example.com/sample/lib")
func TestZero(t *testing.T){
 t.Run("value",func(t *testing.T){
  `+check+`
 })
}
func requireOne(t *testing.T, n int){if n!=1{t.Fatal("wrong value")}}
func TestIndependent(t *testing.T){
 requireOne(t,1)
 if n:=len(t.Name());n!=n{t.Fatal("wrong length")}
}
`)

		issues, err := LintRepository(t.Context(), nil, dir, Options{ClosedWorld: true}, nil)
		if err != nil {
			t.Fatal(err)
		}

		rejected := slices.ContainsFunc(issues, func(issue Issue) bool {
			return issue.Kind == testOnlyGuardKind && strings.Contains(issue.Message, "TestZero")
		})
		if !rejected || !hasIssueKind(issues, "ineffective_assertion") {
			t.Fatalf("missing assertion diagnostics for %s:\n%s", check, joinMessages(issues))
		}
	}
	scan(`if lib.Pick(0)!=1{t.Fatal("zero price")}`)

	// Zero has no production callers, so it is absent from the caller index.
	// Replay can still follow the direct call to it.
	writeFile(t, filepath.Join(dir, "lib", "wrapper.go"), `package lib
func Zero()int{return Pick(0)}
`)
	scan("requireOne(t,lib.Zero())")
}

func TestClosedWorldComparesIterations(t *testing.T) {
	t.Parallel()

	issues, report := (branchFixture{
		entry: `for _,x:=range []int8{-8,12}{
 println(lib.FloorLoop(x,3),lib.Carry(x),lib.Outer(x),lib.Continue(x),lib.Stops(x))
}`,
		lib: `package lib
func FloorLoop(x,n int8)int8 {
 for i:=int8(0);i<n;i++{
  if x<i{x=i}else{x=max(x,i)}
  x-=i
 }
 return x
}
func Carry(x int8)int8{
 for i:=int8(0);i<5;i++{
  if i==3{x++}
 }
 return x
}
func Outer(x int8)int8{
 a:=x
 if x<0{a=0}
 for i:=0;i<2;i++{
  if i==1{return a}
 }
 return x
}
func Continue(x int8)int8{
 for i:=0;i<4;i++{
  if i==1{continue}
  x++
 }
 return x
}
func Stops(x int8)int8{
 for {
  if x==0{return x}
  x--
 }
}
`,
	}).analyze(t)

	var proven []string

	for _, change := range report.Changes {
		if change.EquivalentFor == "all inputs" {
			proven = append(proven, fmt.Sprintf("%s %t", change.Function, change.Keep))
		}
	}

	if !slices.Equal(proven, []string{"example.com/sample/lib.FloorLoop false"}) {
		t.Fatalf("loop edits %v\n%s", proven, joinMessages(issues))
	}
}

func TestClosedWorldFollowsEquivalentEdits(t *testing.T) {
	t.Parallel()

	issues, report := (branchFixture{
		entry: `for _, x := range []int{0,1,2,3} {
 b := x == 2
 y:=x-1
 var m map[int]int
 if b{y=x;m=map[int]int{x:1}}
 println(lib.Mask(x,y),lib.Scale(x,y),lib.Truncated(x,y),lib.WrongMask(x,y))
 println(lib.Tree(b,x),lib.Effect(b,x),lib.Diverge(b,x),lib.Unsafe(b,x))
 println(lib.Overflow(x,"x"),lib.Arm(b,"x"),lib.Limit("x"),lib.Bounded("x"))
 println(lib.Fork(b,x),lib.OtherPath(b,x),lib.Text(b),lib.Expose(b))
 println(lib.Hash(b,x),lib.Compare(b,x),lib.Delayed(b,x),lib.Before(b,x))
 println(lib.Opaque(b),lib.SameCall(b),lib.TwoCalls(b),lib.Between(b,x))
 n,ok:=lib.Cached(m,x)
 println(n,ok,lib.Dynamic(nil,[]int{x}),lib.Count(map[int]int{x:1}),lib.Array(nil))
 xs:=[]int{x}
 if b{xs=nil}
 println(lib.Empty(""),lib.Empty("hello"),lib.Reuse(xs,xs),lib.Copied(xs,xs),lib.Writes(xs,xs,x))
}`,
		lib: `package lib
func Mask(x,y int) int {if x==y{return x&15};return y&15}
func Scale(x,y int) int {if x==y{return x+x+x};return 3*y}
func Truncated(x,y int) uint8 {if x==y{return uint8(x)};return uint8(y)}
func WrongMask(x,y int) int {if x==y{return x&15};return y&31}
func Tree(b bool,n int) int {
 if n==0{return 0}
 if b{return n*2}
 return n+3*n
}
func Effect(b bool,n int) int {
 if n==0{return 0}
 if b{println(n); return n*2}
 return n+3*n
}
func Diverge(b bool,n int) int {
 if n==0{return 0}
 for b{}
 return n*2
}
func Unsafe(b bool,n int) int {
 if n==0{return 0}
 if b{return 1/n}
 return n+3*n
}
func Overflow(n int,s string)int {
 if n==0{return 0}
 if len(s+s)>0{return n}
 return 2*n
}
func Arm(b bool,s string)int{if b{t:=s+s;return len(t)-len(t)};return 0}
func Limit(s string)int{
 if len(s)==1<<30{return 0}
 if len(s+s)>0{return len(s)-(1<<30)}
 return 2*(len(s)-(1<<30))
}
func Bounded(s string)int{
 if len(s)==1{return 0}
 if len(s+s)>0{return len(s)-1}
 return 2*(len(s)-1)
}
func Fork(b bool,n int)int{
 if n==0{return 0}
 x:=n+1
 if b{x=n-1}
 return x*x-1
}
func OtherPath(b bool,n int)int{
 if n==0{return 0}
 x:=n+1
 if b{x=n-2}
 return x*x-1
}
func Text(b bool)int{s:="on";if b{s="no"};println(len(s));return len(s)}
func Expose(b bool)int{s:="on";if b{s="no"};println(s);return len(s)}
func Hash(b bool,x int)int {if b{x+=4};return x&3}
func Compare(b bool,x int)int {if b{x+=2};return x&3}
func Delayed(b bool,x int)int {
 y:=0
 if b{x+=3;y++}
 if x-y*3==0{return x-3*y}
 println(3*y-x)
 return x-y*3
}
func Before(b bool,x int)int {
 y:=0
 if b{x+=3;y++}
 if x-y*3==0{println(x)}
 return x-y*3
}
var state int
func next()int{state++;return state}
func Opaque(b bool)int{if b{return next()&15};return next()&15}
func SameCall(b bool)int{x:=next();if b{return 15&x};return x&15}
func TwoCalls(b bool)int{x,y:=next(),next();if b{return x&15};return y&15}
func Between(b bool,x int)int{
 if b{return state&15}
 state=x
 return state&15
}
func Empty(s string)int {
 if s==""{return 0}
 for _,r:=range s{println(r)}
 return len(s)
}
func Reuse(dst,src []int)int{
 if len(src)==0{return len(dst)}
 return len(append(dst,src...))
}
func Copied(dst,src []int)int{if len(dst)==0{return 0};return copy(dst,src)}
func Writes(dst,src []int,x int)int{if x==0{return 0};copy(dst,src);return x}
func Cached(m map[int]int,k int)(int,bool){
 if m==nil{return 0,false}
 n,ok:=m[k]
 return n,ok
}
func Dynamic(m map[any]int,k any)int{if m==nil{return 0};return m[k]}
func Count(m map[int]int)int{if m==nil{return 0};return len(m)}
func Array(p *[3]int)int{if p==nil{return 0};return len(p)}
`,
	}).analyze(t)

	// The caller passes a non-nil map, but the edit also works for nil.
	if !slices.ContainsFunc(report.Changes, func(c observe.Change) bool {
		return strings.HasSuffix(c.Function, ".Count") && !c.Keep && c.EquivalentFor == "all inputs"
	}) {
		t.Error("lost the all-input proof for Count")
	}

	var got []string

	for _, issue := range issues {
		if issue.Kind == redundantBranchKind {
			got = append(got, strings.Split(issue.Message, "\"")[1])
		}
	}

	slices.Sort(got)

	want := []string{
		"Bounded", "Cached", "Copied", "Count", "Delayed", "Empty", "Fork", "Hash", "Mask",
		"Reuse", "SameCall", "Scale", "Text", "Tree", "Truncated",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("equivalent edits %v, want %v\n%s", got, want, joinMessages(issues))
	}
}

func TestClosedWorldComparesChecksOnUnknownInputs(t *testing.T) {
	t.Parallel()

	issues, _ := (branchFixture{
		entry: `for _,x:=range []int{1,2,3} {
 b:=x==1
 println(lib.Offset(b,x),lib.Wrapped(b,x),lib.Exact(b,x),lib.Early(b,x),lib.Other(b,x))
 println(lib.Prefix(b),lib.Unbounded(b))
}`,
		lib: `package lib
func Offset(b bool,x int)int{if b{return x+2};return x+6}
func Joined(b bool,x int)int{if b{x+=4};return x}
func Wrapped(b bool,x int)int{return Joined(b,x)}
func Exact(b bool,x int)int{if b{return x+2};return x+6}
func Early(b bool,x int)int{if b{return 3};if x>0{return 5};return 7}
func Other(b bool,x int)int{if b{return 3};if x>0{return 5};return 0}
func Prefix(b bool)string{if b{return "ab"};return "cd"}
func Unbounded(b bool)string{if b{return ""};return "no"}
`,
		tests: `package lib_test
import("testing"; "example.com/sample/lib")
func lowBits(n int) int{return n&3}
func TestResult(t *testing.T) {
 x:=len(t.Name())
 b:=x>3
 if lib.Offset(b,x)&3!=(x+2)&3{t.Fatal("low bits")}
 if lowBits(lib.Wrapped(b,x))!=x&3{t.Fatal("forwarded")}
 if lib.Exact(b,x)!=x+2{t.Fatal("whole result")}
 if lib.Early(b,x)<=0{t.Fatal("not positive")}
 if lib.Other(b,x)<=0{t.Fatal("not positive")}
 if len("left-"+lib.Prefix(b))!=7{t.Fatal("length")}
 t.Log(t.Name()+lib.Unbounded(b))
}
`,
	}).analyze(t)

	var got []string

	for _, issue := range issues {
		if issue.Kind == unassertedBranchKind || issue.Kind == redundantBranchKind {
			got = append(got, issue.Kind+" "+strings.Split(issue.Message, "\"")[1])
		}
	}

	slices.Sort(got)

	want := []string{
		"unasserted_branch Early",
		"unasserted_branch Early",
		"unasserted_branch Joined",
		"unasserted_branch Offset",
		"unasserted_branch Prefix",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("observed edits %v, want %v\n%s", got, want, joinMessages(issues))
	}
}

func TestClosedWorldChecksTestOnlyBehavior(t *testing.T) {
	t.Parallel()

	issues, _ := (branchFixture{
		entry: `println(lib.Score(false),lib.Exact(false),lib.Effect(false),lib.Unused(true))`,
		lib: `package lib
func Score(extra bool)int{if extra{return 3};return 1}
func Exact(extra bool)int{if extra{return 3};return 1}
func Effect(extra bool)int{if extra{println("requested");return 3};return 1}
func Unused(extra bool)int{if extra{return 3};return 1}
`,
		tests: `package lib_test
import ("testing";"example.com/sample/lib")
func TestScore(t *testing.T){
 if lib.Score(true)<1{t.Fatal("not positive")}
 if lib.Exact(true)!=3{t.Fatal("exact")}
 if lib.Effect(true)<1{t.Fatal("not positive")}
 if lib.Unused(true)!=3{t.Fatal("test matches production")}
}
`,
	}).analyze(t)

	var changed []string

	for _, issue := range issues {
		if issue.Kind == redundantBranchKind || issue.Kind == unassertedBranchKind {
			changed = append(changed, issue.Kind+" "+strings.Split(issue.Message, "\"")[1])
		}
	}

	if !slices.Equal(changed, []string{"redundant_branch Score"}) {
		t.Fatalf("test-only behavior %v, findings %s", changed, joinMessages(issues))
	}
}

func TestClosedWorldDescribesRetainedPaths(t *testing.T) {
	t.Parallel()

	issues, report := (branchFixture{
		entry: `for _,n:=range []int{0,1,2}{println(lib.Outer(n>0,n==1),lib.Negated(n,n==1),lib.Skip(n,n==1))}`,
		lib: `package lib
func Outer(b,c bool)int{
 if b {
  if c{return 1}
  return 2
 }
 return 3
}
func Negated(n int,c bool)int{
 if !(n==0) {
  if c{return n+1}
  return n*2+1
 }
 return 1
}
func Skip(n int,c bool)int{
 if !(n!=0){return 1}
 if c{return n+1}
 return n*2+1
}
`,
		tests: `package lib_test
import("testing"; "example.com/sample/lib")
func TestPositive(t *testing.T){
 n:=len(t.Name())
 if lib.Outer(n>1,n>2)<1{t.Fatal("positive")}
}
`,
	}).analyze(t)

	messages := joinMessages(issues)
	for _, want := range []string{
		`in "Outer", inlining the true path for both outcomes and removing the return at lib.go:7:`,
		`in "Negated", inline the true path for both outcomes and remove the return at lib.go:14:`,
		`in "Skip", inline the false path for both outcomes and remove the return at lib.go:17:`,
	} {
		if !strings.Contains(messages, want) {
			t.Errorf("missing %q in %s", want, messages)
		}
	}

	var got []string

	for _, change := range report.Changes {
		if strings.Contains(change.Position, "lib.go:3:") &&
			change.Proof == "test outcomes unchanged" {
			got = append(got, fmt.Sprintf("Outer %t", change.Keep))
		}
	}

	for _, removal := range report.Removals {
		if removal.Kind == redundantBranchKind {
			guard := filepath.Base(removal.Position)
			dropped := filepath.Base(removal.Statements.Position)
			got = append(got, fmt.Sprintf("%s %t drops %s", guard, removal.Keep, dropped))
		}
	}

	slices.Sort(got)

	want := []string{
		"Outer true",
		"lib.go:10:2 true drops lib.go:14:2",
		"lib.go:17:2 false drops lib.go:17:13",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("redirected paths %v, want %v", got, want)
	}
}
