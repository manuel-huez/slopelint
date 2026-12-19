package lint

import (
	"path/filepath"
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
