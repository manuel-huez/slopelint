package lint

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

func TestBehaviorCloneCanonicalizesGenericParametersAndConstraints(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func First[T ~int](input T) T {
	next := input + 1
	if next > 10 { return next * 2 }
	return next
}

func Second[Value ~int](value Value) Value {
	next := value + 1
	if next > 10 { return next * 2 }
	return next
}

func Different[T ~int64](value T) T {
	next := value + 1
	if next > 10 { return next * 2 }
	return next
}
func FirstType[T,U any](n int) any {
 if n<0{return nil}
 return func()any{return new(T)}()
}
func SecondType[T,U any](n int) any {
 if n<0{return nil}
 return func()any{return new(U)}()
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `function "Second" has same supported behavior as "First"`) {
		t.Fatalf("generic parameter rename missed clone:\n%s", joined)
	}

	if strings.Contains(joined, `"Different"`) ||
		strings.Contains(joined, `function "SecondType" has same supported behavior`) {
		t.Fatalf("different generic constraint matched:\n%s", joined)
	}
}

func TestBehaviorClonePreservesObservableBlockEffects(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)

	const loops = `
func SaveA(n int) {
 for i:=0;i<n;i++ { X+=i; Sink=first; X*=2 }
}
func ForA(seq func(func(int) bool)) {
 for i:=range seq { X-=i; X+=5; X|=i }
}
func RankA(x sort.Interface) {
 for i:=0;i<x.Len();i++ { X^=i; X*=4; X-=i }
}
`
	writeFile(t, filepath.Join(dir, "sample.go"), `package sample
import "sort"
var Sink func(int)int
var X int
func first(i int) int { return i }
func second(i int) int { return i }
`+loops+strings.NewReplacer("A(", "B(", "first", "second").Replace(loops))

	for _, issue := range lintInDir(t, dir) {
		if issue.Kind == "behavior_clone" {
			t.Errorf("identity or call site can be observed: %s", issue.Message)
		}
	}
}

func TestBehaviorCloneHandlesRecursiveGenericInterfaces(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func First[T interface { Equal(T) bool }](value T) bool {
	matched := value.Equal(value)
	if matched { return !value.Equal(value) }
	return value.Equal(value)
}

func Second[U interface { Equal(U) bool }](input U) bool {
	matched := input.Equal(input)
	if matched { return !input.Equal(input) }
	return input.Equal(input)
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, wantConditionalSecond) ||
		strings.Contains(joined, wantSecondCloneOfFirst) {
		t.Fatalf("expected conditional match for interface dispatch:\n%s", joined)
	}
}

func TestBehaviorClonePreservesObservableIdentity(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample
import ("reflect"; "runtime"; "log"; "fmt"; "strings";"sort")
func first(n int) int { return n+1 }
func second(n int) int { return n+1 }
func First() uintptr { return reflect.ValueOf(first).Pointer() }
func Second() uintptr { return reflect.ValueOf(second).Pointer() }
func LiteralA() uintptr { return reflect.ValueOf(func(n int) int { return n+1 }).Pointer() }
func LiteralB() uintptr { return reflect.ValueOf(func(n int) int { return n+1 }).Pointer() }
func CapturedA(n int) func() int { a:=n+1;return func() int {return a} }
func CapturedB(n int) func() int { b:=n+1;return func() int {return b} }
func LocalA(n int) any { type T int; return T(n+1) }
func LocalB(n int) any { type T int; return T(n+1) }
func CallerA() int { _,_,line,_:=runtime.Caller(0);return line }
func CallerB() int { _,_,line,_:=runtime.Caller(0);return line }
func lineNumber() int { _,_,line,_:=runtime.Caller(1);return line }
func IndirectA(x int) int { return x+lineNumber() }
func IndirectB(x int) int { return x+lineNumber() }
func locate(f func(int)(uintptr,string,int,bool)) int { _,_,line,_:=f(1);return line }
func PassedA(x int) int { return x+locate(runtime.Caller) }
func PassedB(x int) int { return x+locate(runtime.Caller) }
var where=runtime.Caller
func AliasA() int { _,_,l,_:=where(0);return l }
func AliasB() int { _,_,l,_:=where(0);return l }
type unit struct{}
func (unit) Method() {}
func MethodA(n int) any {if n<0{return nil};return unit.Method}
func MethodB(n int) any {if n<0{return nil};return (*unit).Method}
func LogA(s string) error { return log.Output(1,"v="+s) }
func LogB(s string) error { return log.Output(1,"v="+s) }
type value int
func (value) String() string { _,file,_,_:=runtime.Caller(4);return file }
func FormatA(v value) string { return fmt.Sprint(v) }
func FormatB(v value) string { return fmt.Sprint(v) }
func MapA(f func(rune) rune,s string) string { return strings.Map(f,s)+"!" }
func MapB(f func(rune) rune,s string) string { return strings.Map(f,s)+"!" }
func SortA(less func(int,int)bool,x []int) { sort.Slice(x,less) }
func SortB(less func(int,int)bool,x []int) { sort.Slice(x,less) }
func ParamA(n int) int {
 _,_,line,_:=runtime.Caller(0)
 if n<31 { return line }
 if n<70 { return n+line }
 if n>100 { return n-line }
 return n
}
func ParamB(n int) int {
 _,_,line,_:=runtime.Caller(0)
 if n<32 { return line }
 if n<70 { return n+line }
 if n>100 { return n-line }
 return n
}
`)

	results := algorithmFindings(t, tmp)
	for _, pair := range []string{
		"First/Second", "LiteralA/LiteralB", "CapturedA/CapturedB", "LocalA/LocalB", "MethodA/MethodB",
	} {
		if r, ok := results[pair]; ok {
			t.Errorf("%s exposes different identities, got %+v", pair, r)
		}
	}

	for _, pair := range []string{
		"CallerA/CallerB", "IndirectA/IndirectB", "AliasA/AliasB", "LogA/LogB", "PassedA/PassedB",
		"ParamA/ParamB", "FormatA/FormatB", "MapA/MapB", "SortA/SortB",
	} {
		r := results[pair]
		if r.Kind != smells.SiblingClone || r.Impact != nil || r.Implementation != nil ||
			!strings.Contains(r.Evidence, "caller") {
			t.Errorf("%s may distinguish its callers, got %+v", pair, r)
		}
	}
}
