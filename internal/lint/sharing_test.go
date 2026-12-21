package lint

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

func TestVerifiedSharedMethods(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	src := `package decoder

type Score int
type Count string
type Flag bool

func parseScore(s string)(Score,error){ return Score(len(s)),nil }
func parseCount(s string)(Count,error){ return Count(s),nil }
func parseFlag(s string)(Flag,error){ return Flag(len(s)>0),nil }

func (s *Score) Decode(raw []byte) error {
	item, err := parseScore(string(raw))
	if err != nil {
		return err
	}
	*s = item
	return nil
}
`
	other := `package decoder
func (d *Count) Decode(data []byte) error {
	count, failure := parseCount(string(data))
	if failure != nil {
		return failure
	}
	*d = count
	return nil
}

func (d *Flag) Decode(data []byte) error {
	flag, failure := parseFlag(string(data))
	if failure != nil {
		return failure
	}
	*d = flag
	return nil
}

type Text string
type Args string
func parseArgs(s ...string)(Args,error){return Args(s[0]),nil}
func(d *Args) Decode(data []byte) error {
	item, err := parseArgs(string(data))
	if err != nil {
		return err
	}
	*d = item
	return nil
}
var parseText=func(s string)(Text,error){return Text(s),nil}
func (d *Text) Decode(data []byte) error {
	item, err := parseText(string(data))
	if err != nil {
		return err
	}
	*d = item
	return nil
}

func (d *Flag) Update(data []byte) error {
	flag, failure := parseFlag(string(data))
	*d = flag
	if failure != nil {
		return failure
	}
	return nil
}
`

	// Methods with named results are ineligible even when their operations
	// match. They must not exhaust the candidate limit before Decode.
	_, body, _ := strings.Cut(src, "Decode(raw []byte) error")
	body = strings.Replace(body, "parseScore", "parseExtra", 1)

	var early strings.Builder

	early.WriteString(`package decoder
type Extra int
func parseExtra(s string)(Extra,error){return Extra(len(s)+1),nil}
`)

	for i := range 32 {
		fmt.Fprintf(
			&early,
			"func (s *Extra) Read%d(raw []byte, _ [%d]byte) (out error)%s",
			i,
			i,
			body,
		)
	}

	writeFile(t, filepath.Join(dir, "a.go"), early.String())
	writeFile(t, filepath.Join(dir, "decode.go"), src)
	writeFile(t, filepath.Join(dir, "other.go"), other)
	cache := t.TempDir()
	report := cachedProposals(t, dir, cache, false)

	again := cachedProposals(t, dir, cache, true)
	if !reflect.DeepEqual(report.Consolidations, again.Consolidations) {
		t.Fatal("helper changed on proof replay")
	}

	writeFile(
		t,
		filepath.Join(dir, "other.go"),
		strings.Replace(other, "if failure != nil {", "if failure == nil {", 1),
	)
	cachedProposals(t, dir, cache, false)

	plan := byPair(report)["(*Score).Decode/(*Count).Decode"]

	impl := plan.Implementation
	if impl == nil || plan.Kind != smells.SiblingClone {
		t.Fatalf("missing typed implementation for Decode: %+v", plan)
	}

	if len(impl.Edits) != 4 || impl.Before-impl.After != 2 || plan.NetLines != 7 ||
		plan.NetLines != impl.BeforeLines-impl.AfterLines {
		t.Fatalf("unverified cost %d or wrong participants: %+v", plan.NetLines, impl)
	}

	helper := impl.Edits[3].Text
	if !strings.Contains(helper, "func sharedDecode[") ||
		!strings.Contains(helper, "func(string) (T, error)") ||
		!strings.Contains(impl.Edits[2].Text, "parseFlag") {
		t.Fatalf("wrong generated calls: %+v", impl.Edits)
	}
}

func cachedProposals(t *testing.T, dir, cache string, wantHit bool) observe.Report {
	t.Helper()

	var (
		report observe.Report
		hit    bool
	)

	opts := Options{
		ClosedWorld:  true,
		CacheEnabled: true,
		cacheDir:     cache,
		BranchReport: &report,
		CacheHitHook: func(kind string) {
			if kind == proofNamespace {
				hit = true
			}
		},
	}
	if _, err := LintRepository(
		t.Context(),
		[]string{allPackagesPattern},
		dir,
		opts,
		nil,
	); err != nil {
		t.Fatal(err)
	}

	if hit != wantHit {
		t.Fatalf("proof cache hit %v, want %v", hit, wantHit)
	}

	return report
}

func TestSharedHelperPreservesConstantEvaluationAndLoopVariables(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	// A stored value method on *Second copies its receiver immediately.
	// A generic method dispatched on T = *Second would instead save a
	// pointer and could read a later value after mutate returns.
	writeFile(t, filepath.Join(dir, "methods.go"), `package arithmetic
type First int
type Second int
func(f First) Value() int{return int(f)}
func(s Second) Value() int{return int(s)}
func RunFirst(x First, mutate func()) int{
 read:=x.Value
 mutate()
 n:=read()
 if n<0{return 0}
 if n>100{return 100}
 return n
}
func RunSecond(x *Second, mutate func()) int{
 read:=x.Value
 mutate()
 n:=read()
 if n<0{return 0}
 if n>100{return 100}
 return n
}
`)

	for i, version := range []string{"go1.21", "go1.22", "go1.22"} {
		pragma := ""
		if i == 2 {
			pragma = "//go:norace\n"
		}

		src := fmt.Sprintf(`//go:build %[1]s

package arithmetic
const offset%[2]d = %[2]d+1
type N%[2]d int
func Fraction%[2]d(x int) float64 {
 v:=x+offset%[2]d
 if v<0 { return -1 }
 if v>50 { return 1 }
 return float64(offset%[2]d/2.0)
}

%[3]sfunc Each%[2]d(xs []N%[2]d) []*N%[2]d {
 var result []*N%[2]d
 for _,x:=range xs {
  if int(x)<%[2]d {continue}
  result=append(result,&x)
 }
 return result
}
`, version, i, pragma)
		writeFile(t, filepath.Join(dir, fmt.Sprintf("a%d.go", i)), src)
	}

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	for _, p := range report.Consolidations {
		if p.Implementation != nil {
			t.Errorf(
				"unsafe sharing across receiver conversions, constant arithmetic, directives or file versions: %+v",
				p.Implementation,
			)
		}
	}
}

func TestSharedHelperEnrichesParametricFinding(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)

	var src strings.Builder
	src.WriteString("package transform\n")

	for i, threshold := range []string{"0", "1", "'A'"} {
		fmt.Fprintf(&src, `func Transform%d(xs []int) []int {
 var result []int
 for _,x:=range xs {
  if x < %s {
   continue
  }
  result = append(result,x)
 }
 return result
}
`, i, threshold)
	}

	writeFile(t, filepath.Join(dir, "transform.go"), src.String())

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	for _, c := range report.Consolidations {
		if impl := c.Implementation; c.Kind == "parametric_clone" && impl != nil &&
			len(impl.Edits) == 4 && c.NetLines == impl.BeforeLines-impl.AfterLines &&
			c.NetLines == c.MatchedLines-c.AddedLines && strings.Contains(c.Evidence, impl.Proof) {
			return
		}
	}

	t.Fatalf("no verified whole-function edit for blocking case: %+v", report.Consolidations)
}

func TestSharedHelperInfersImportedParserAndMethod(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "values", "values.go"), `package values
type User string
type Score int
func(v User) Empty() bool { return v=="" }
func(v Score) Empty() bool { return v<=0 }
func UserOf(s string)(User,error) { return User(s),nil }
func ScoreOf(s string)(Score,error) { return Score(len(s)),nil }
`)

	var src strings.Builder
	src.WriteString("package optional\nimport (\"errors\"; \"example.com/sample/values\")\n")

	for _, name := range []string{"User", "Score"} {
		fmt.Fprintf(&src, `func Read%[1]s(value *string)(*values.%[1]s,error){
 if value==nil {
  // Missing values are valid.
  return nil,nil
 }
 parsed,err:=values.%[1]sOf(*value)
 if err!=nil{
  return nil,err
 }
 if parsed.Empty(){
  return nil,errors.New("empty %[1]s")
 }
 return &parsed,nil
}
`, name)
	}

	writeFile(t, filepath.Join(dir, "optional.go"), src.String())

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	for _, plan := range report.Consolidations {
		if impl := plan.Implementation; impl != nil {
			helper := impl.Edits[len(impl.Edits)-1].Text
			if strings.Contains(helper, "func sharedRead[") &&
				strings.Contains(helper, "Empty() bool") &&
				strings.Contains(helper, "// Missing values are valid.") &&
				strings.Contains(impl.Edits[0].Text, "values.UserOf") {
				return
			}

			t.Fatalf("missing method or comment in shared helper: %s", helper)
		}
	}

	t.Fatalf("no shared function with imported parsers: %+v", report.Consolidations)
}
