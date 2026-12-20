package lint

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestCallerSpecialization(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve(1);lib.Serve(2)")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
type options struct { Strict bool }
type settings struct { Retry bool }
func Serve(n int){
 println(dispatch("disk",n))
 println(dispatch("net",n))
 println(parse(n,options{true}))
 println(parse(n,options{}))
 println(classify(boxA(n)))
 println(classify(boxB(n)))
 println(fromCache(next(n)),fromProvider(n),limit(n,false))
 println(throughAudit(),limit(0,false),limit(len(audit()),true))
 println(attempt(n,settings{}))
}
func attempt(n int, cfg settings)int{
 if cfg.Retry {return fetch(n)}
 return read(n)
}
func audit()*[1]int{ println("effect");return nil }
func throughAudit()int{return limit(len(audit()),true)}
func fromCache(n int) int { return limits(n,true) }
func fromProvider(n int) int { return limits(n,false) }
func limits(n int, warm bool) int { return limit(n,warm) }
func next(n int) int {println("evaluated");return n+1}
func limit(n int,warm bool) int {
 if warm {return 3}
 return 9
}
func dispatch(mode string,n int) int { return route(mode,n) }
func route(mode string,n int) int {
 switch mode {
 case "disk": return read(n)
 case "net":  return fetch(n)
 default: return obsolete()
 }
}
func obsolete() int {return helper(false)}
func helper(v bool) int {
 if !v { return -1 }
 return 1
}
func read(n int) int { return n+1 }
func fetch(n int) int {return n+2}
func parse(n int, cfg options) int {
 if cfg.Strict { return read(n) }
 return fetch(n)
}
type boxA int
type boxB int
func classify(x any) int {
 switch value:=x.(type) {
 case boxA: return read(int(value))
 case boxB: return fetch(int(value))
 default: return -1
 }
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestRead(t *testing.T){ if dispatch("disk",7)!=8 {t.Fatal()} }
`)

	report := new(observe.Report)
	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})
	layers := make(map[string]observe.Refactoring)

	for _, plan := range report.Refactorings {
		if plan.Kind == "specialize_layer" {
			layers[plan.Target.Name] = plan
		}
	}

	for _, name := range []string{"route", "parse", "classify"} {
		p, ok := layers[name]
		if !ok || p.Before != 1 || p.After != 0 || p.NetLines <= 0 || len(p.Callers) < 2 {
			t.Fatalf(
				"want two paths through %s, got %+v and %s",
				name,
				layers,
				joinMessages(issues),
			)
		}
	}

	checkSpecializedLayers(t, layers)
	checkModes(t, layers["limit"])
	checkTypedCallers(t, layers["classify"].Callers)
}

func checkSpecializedLayers(t *testing.T, layers map[string]observe.Refactoring) {
	t.Helper()

	route := layers["route"]
	if !hasSpan(route.Removed, "dispatch") || !hasSpan(route.Removed, "obsolete") ||
		!hasSpan(route.Removed, "helper") ||
		hasSpan(route.Removed, "read") ||
		len(route.Tests) == 0 {
		t.Fatalf("common cuts and callers: %+v", route)
	}

	cfg := layers["parse"]
	if !slices.ContainsFunc(cfg.Callers, func(c observe.SpecializedCall) bool {
		return slices.Contains(c.Inputs, "cfg.Strict = false")
	}) {
		t.Fatalf("missing implicit zero binding: %+v", cfg.Callers)
	}

	if !hasSpan(cfg.Removed, "options") || !slices.Equal(cfg.Callers[0].Unused, []string{"cfg"}) {
		t.Fatalf("unreferenced option: %+v", cfg)
	}

	attempt := layers["attempt"]
	if !slices.Equal(spanNames(attempt.Removed), []string{"attempt", "settings"}) ||
		layers["helper"].Kind != "" {
		t.Fatal("a single path must eliminate a second declaration without losing shared helpers")
	}
}

func checkTypedCallers(t *testing.T, callers []observe.SpecializedCall) {
	t.Helper()

	for _, c := range callers {
		if !strings.Contains(strings.Join(c.Inputs, ","), "type ") || len(c.Retained) != 2 {
			t.Fatalf("dynamic input: %+v", c)
		}
	}
}

func hasSpan(spans []observe.Span, name string) bool {
	return slices.ContainsFunc(spans, func(s observe.Span) bool { return s.Name == name })
}

func TestSpecializationRetainsDynamicLabelsAndOpenCalls(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Serve()")
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Serve(){
 println(choose(1),choose(2))
 println(wide(1),wide(2))
 println(shared(1),shared(2))
 println(selected(1),selected(2))
}
func audit()int{ println("observable");return 0 }
func choose(mode int)int {
 switch mode {
 case (audit()): return -1
 case 1:return 1
 default:return 2
 }
}
func wide(mode int) int {
 if mode==1 {return 1}
 return 2
}
var Fn=wide
func shared(mode int) int {
 if mode==1 {return 1}
 if mode==2 {return 2}
 return 3
}
func selected(i int) int { return via(i) }
func via(i int) int {
 if i==1 {return 1}
 if i==2 {return 2}
 return 3
}
`)
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib
import "testing"
func TestOther(t *testing.T){
 if shared(3)!=3 || selected(3)!=3 || Fn(4)!=2 {t.Fatal()}
}
`)

	report := new(observe.Report)
	lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, p := range report.Refactorings {
		if p.Kind == "specialize_layer" {
			t.Fatalf("dropped label effect, escaping function or test-only path: %+v", p)
		}
	}
}

func checkModes(t *testing.T, p observe.Refactoring) {
	t.Helper()

	for _, fn := range []string{"fromCache", "fromProvider", "limits", "limit"} {
		if !hasSpan(p.Removed, fn) {
			t.Fatalf("missing removable wrapper %s in %+v", fn, p)
		}
	}

	var values, evals []string

	for _, c := range p.Callers {
		for _, e := range c.Evaluations {
			evals = append(evals, e.Name)
		}

		if c.Caller.Name != "Serve" && c.Caller.Name != "throughAudit" {
			t.Fatalf("lost external caller: %+v", c)
		}

		values = append(values, c.Constant)
	}

	slices.Sort(values)

	slices.Sort(evals)

	if !slices.Equal(values, []string{"3", "3", "3", "9", "9", "9"}) || p.AddedLines != 3 ||
		!slices.Equal(evals, []string{"len(audit())", "len(audit())", "next(n)"}) ||
		hasSpan(p.Removed, "throughAudit") || hasSpan(p.Removed, "next") {
		t.Fatalf("did not preserve one effectful argument or constants: %+v", p)
	}
}
