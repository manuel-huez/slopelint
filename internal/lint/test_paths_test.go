package lint

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func TestClosedWorldChecksTestBranches(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		`println(lib.Window(3,1),lib.First(nil),lib.Price(false),lib.Mode("retry"),lib.More(0),lib.Mutable(0),lib.Unknown(0),lib.Fall("stop"))
		println(lib.Wrapper(true),lib.Pair(true,false),lib.Pair(false,true),lib.Zero(true),lib.Same(0),lib.Later(2),lib.Mixed(true,false),lib.Copy(false))`,
	)
	writeFile(t, filepath.Join(dir, "bounds", "check.go"), `package bounds
func Check(start,end int) int {
 if start>=end {return -1}
 return end-start
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
import "example.com/sample/bounds"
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
func Mutable(n int) int {if n==0{return 0};return 1}
func Unknown(n int) int {if n==0{return 0};return 1}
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
func ignored(){println(lib.Price(false))}
func width(lo,hi int) int {return lib.Window(lo,hi)}
func TestWindows(t *testing.T){
 if lib.Always(true)!=1||lib.Pair(true,true)!=1||lib.Pair(false,false)!=4{t.Fatal("pair")}
 if lib.Later(1)!=1||lib.Same(1)!=0||lib.Mixed(true,true)!=0{t.Fatal("switch")}
 for _,tc:=range []struct{flag bool}{{}}{if lib.Zero(tc.flag)!=1{t.Fatal("zero")}}
 for _,tc:=range []struct{lo,hi int}{{0,2},{5,7}}{
  t.Run("window",func(t *testing.T){if width(tc.lo,tc.hi)!=2{t.Fatal("width")}})
 }
 if lib.Price(true)!=1||lib.First([]int{5})!=5||lib.Mode("once")!=1{t.Fatal("price")}
 for _,tc:=range [2]struct{n int}{{1}}{println(lib.More(tc.n))}
 for _,tc:=range []struct{n int}{{1}}{tc.n--;println(lib.Mutable(tc.n))}
 println(lib.Unknown(len(t.Name())),lib.Unknown(1),lib.Fall("next"),lib.Fall("other"))
}
`

	opts := Options{ClosedWorld: true, CacheEnabled: true, cacheDir: t.TempDir()}
	writeFile(t, testPath, tests)

	check := func(want ...string) {
		t.Helper()

		issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
		if err != nil {
			t.Fatal(err)
		}

		var names []string

		for _, issue := range issues {
			if issue.Kind == "untested_branch" {
				names = append(names, strings.Split(issue.Message, "\"")[1])
			}
		}

		slices.Sort(names)

		if !slices.Equal(names, want) {
			t.Fatalf("missing test branches %v, want %v:\n%s", names, want, joinMessages(issues))
		}
	}
	check("Check", "First", "Later", "Mode", "Pair", "Pair", "Price", "Zero")

	opts.MaxStates = 1

	check("First", "Later", "Mode", "Price", "Zero")

	opts.MaxStates = 0

	writeFile(t, testPath, tests+`func TestMissingCases(t *testing.T){
 if lib.Later(2)!=2||lib.Pair(true,false)!=2||lib.Pair(false,true)!=3||lib.Zero(true)!=0{t.Fatal("missing")}
 if lib.Window(7,4)!=-1||lib.Price(false)!=0||lib.Mode("retry")!=2||lib.First(nil)!=-1{t.Fatal("fallback")}
}`)
	check()
}
