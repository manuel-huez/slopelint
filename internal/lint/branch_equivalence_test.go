package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClosedWorldFollowsEquivalentEdits(t *testing.T) {
	t.Parallel()

	issues, _ := (branchFixture{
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
 println(n,ok,lib.Dynamic(nil,[]int{x}),lib.Count(m),lib.Array(nil))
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
