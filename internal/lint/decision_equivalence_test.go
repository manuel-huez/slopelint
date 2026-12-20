package lint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestTypedDecisionResults(t *testing.T) {
	t.Parallel()

	const src = `package choices
type Bounds struct { Low, High int }
type Rule struct { Limit Bounds; Enabled bool }
type Other Rule
type Answer struct { Count int; Clipped bool }
func (r Rule) Direct(x int) (Answer,bool) {
 if !r.Enabled || x<r.Limit.Low { return Answer{},false }
 if x>r.Limit.High { return Answer{r.Limit.High,true},true }
 return Answer{x,false},true
}
func limit(x int, b Bounds) (int,bool) {
 return min(x,b.High),x>b.High
}
func (r Rule) Factored(x int) (Answer,bool) {
 var a Answer
 ok:=x>=r.Limit.Low && r.Enabled
 if ok { a.Count,a.Clipped=limit(x,r.Limit) }
 return a,ok
}
func (r Rule) Rare(x int) (Answer,bool) {
 a,ok:=r.Direct(x)
 if x==87654321 { a.Clipped=!a.Clipped }
 return a,ok
}
func (r Rule) Narrow(x int) (Answer,bool) {
 a,ok:=r.Direct(x)
 if x==2147483647 && x+1<0 { ok=!ok }
 return a,ok
}
func (r Other) Recast(x int) (Answer,bool) { return Rule(r).Direct(x) }
func (r Rule) Recursive(x int) (Answer,bool) {
 if x<0 { return r.Recursive(x) }
 return r.Direct(x)
}
func (r Rule) Loop(x int) (Answer,bool) {
 for x<0 {}
 return r.Direct(x)
}
func inspect(x int) int { println(x); return x }
func (r Rule) SideEffect(x int) (Answer,bool) { return r.Direct(inspect(x)) }
func (r Rule) MayPanic(x int) (Answer,bool) { _=1/x; return r.Direct(x) }
func labels(s string, b []byte) (string,int) {
 if s=="go" || b==nil { return "ok",len(b) }
 return "none",0
}
func choose(s string, b []byte) (string,int) {
 if b!=nil && s!="go" { return "none",0 }
 return "ok",len(b)
}
func reversed(s string, b []byte) (string,int) {
 label,n:=choose(s,b)
 return label,n
}
func wrong(s string, b []byte) (string,int) {
 if b!=nil && s!="go" { return "none",0 }
 return "no",len(b)
}
func scaled(x int8) (int8,int8,int8) { return x*9,x/-4,x%4 }
func split(x int8) (int8,int8,int8) {
 q:=x>>2
 if x<0 && x&3!=0 { q++ }
 return (x<<3)+x,-q,x-(q<<2)
}
func rounded(x int8) (int8,int8,int8) { return x*9,-(x>>2),x&3 }
func move(x int8, n uint) int8 { return x>>n }
func saturate(x int8, n uint) int8 { return x>>min(n,7) }
func wrap(x int8, n uint) int8 { return x>>(n&7) }
type Fault struct{}
func (*Fault) Error() string { return "failed" }
func success(x int) (int,error) { return x,nil }
func pass(x int) (int,error) { n,err:=success(x); return n,err }
func typedNil(x int) (int,error) { var err *Fault; return x,err }
`

	set := token.NewFileSet()

	file, err := parser.ParseFile(set, "choices.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}

	pkg, info, err := ssautil.BuildPackage(&types.Config{}, set,
		types.NewPackage("choices", "choices"), []*ast.File{file}, 0)
	if err != nil {
		t.Fatal(err)
	}

	functions := make(map[string]*ssa.Function)
	eligible := make(map[*ssa.Function]bool)

	for _, def := range info.Defs {
		if obj, ok := def.(*types.Func); ok {
			fn := pkg.Prog.FuncValue(obj)
			functions[obj.Name()] = fn
			eligible[fn] = true
		}
	}

	const direct = "Direct"

	for _, tc := range []struct {
		a, name string
		equal   bool
	}{
		{direct, "Factored", true},
		{direct, "Rare", false},
		{direct, "Narrow", false},
		{direct, "Recast", false},
		{direct, "Recursive", false},
		{direct, "Loop", false},
		{direct, "SideEffect", false},
		{direct, "MayPanic", false},
		{"labels", "reversed", true},
		{"labels", "wrong", false},
		{"scaled", "split", true},
		{"scaled", "rounded", false},
		{"move", "saturate", true},
		{"move", "wrap", false},
		{"success", "pass", true},
		{"success", "typedNil", false},
	} {
		// Force one candidate group even for incompatible receiver types.
		saved := false
		index := model.Decisions{
			Eligible: eligible,
			Reuse: func(_, _ *ssa.Function) (bool, func()) {
				return false, func() { saved = true }
			},
		}

		index.Match(functions[tc.a], "")

		peer := index.Match(functions[tc.name], "")
		if (peer != nil) != tc.equal || saved != tc.equal {
			t.Errorf("%s vs %s: peer %v, saved %t, want equal %t",
				tc.a, tc.name, peer, saved, tc.equal)
		}
	}

	delete(eligible, functions["limit"])
	index := model.Decisions{Eligible: eligible}
	index.Match(functions[direct], "")

	if index.Match(functions["Factored"], "") != nil {
		t.Fatal("proved a decision through an unavailable helper")
	}
}
