package lint

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

const exactAlgorithmKind = "behavior_clone"

func algorithmFindings(t *testing.T, dir string) map[string]observe.Consolidation {
	t.Helper()

	var report observe.Report
	if _, err := LintRepository(
		t.Context(),
		[]string{allPackagesPattern},
		dir,
		Options{ClosedWorld: true, BranchReport: &report},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	return byPair(report)
}

func byPair(report observe.Report) map[string]observe.Consolidation {
	results := make(map[string]observe.Consolidation)

	for _, change := range report.Consolidations {
		if change.Kind != exactAlgorithmKind && change.Kind != smells.SiblingClone {
			continue
		}

		for _, group := range change.Groups {
			if group.Section {
				continue
			}

			for _, sibling := range group.Siblings {
				results[group.Reference.Name+"/"+sibling.Name] = change
			}
		}
	}

	return results
}

func checkAlgorithmMatch(
	t *testing.T,
	pair string,
	got observe.Consolidation,
	kind string,
	evidence ...string,
) {
	t.Helper()

	if got.Kind != kind {
		t.Errorf("%s got %q, want %q in %q", pair, got.Kind, kind, got.Evidence)
	}

	for _, part := range evidence {
		if !strings.Contains(got.Evidence, part) {
			t.Errorf("%s missing %q in %q", pair, part, got.Evidence)
		}
	}
}

func TestAlgorithmSliceFoldsAndGuards(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "cfg", "cfg.go"), `package cfg
import "strconv"
const Width = strconv.IntSize
const Stable = 64
`)
	writeFile(t, filepath.Join(dir, "example.go"), `package example
import ("sort"; "slices"; "cmp"; "time"; "strconv";"example.com/sample/cfg")
const width = strconv.IntSize
const imported = cfg.Width
func indirectWidth(in []int)int{
 var s int
 for _,x:=range in {if x>imported{s+=x}}
 return s
}
func stableWidth(in []int)int{
 var s int
 for _,x:=range in {if x>cfg.Stable{s+=x}}
 return s
}
func nativeWidth(in []int)int{
 var s int
 for _,x:=range in {if x>width{s+=x}}
 return s
}
func fixedWidth(in []int)int{
 s:=0
 for i:=range in {if in[i]<=64{continue}; s+=in[i]}
 return s
}
type textPair struct { Left,Right string }
func sharedText(in []string)[]textPair{
 var out []textPair
 for _,v:=range in {s:=v+"x";out=append(out,textPair{s,s})}
 return out
}
func separateText(in []string)[]textPair{
 var out []textPair
 for i:=range in {out=append(out,textPair{in[i]+"x",in[i]+"x"})}
 return out
}
func natural(in []string)[]string{
 var out []string
 for _,v:=range in {out=append(out,v)}
 sort.Strings(out)
 return out
}
func stable(in []string)[]string{
 var out []string
 for i:=range in {out=append(out,in[i])}
 sort.SliceStable(out,func(a,b int)bool{return out[a]<out[b]})
 return out
}
func positive(x []int) []int {
 out := make([]int,0,len(x))
 for _, v := range x { if v > 0 { out = append(out,v) } }
 sort.Slice(out, func(i,j int) bool { return out[i] < out[j] })
 return out
}
func guarded(x []int) []int {
 a := make([]int,0,len(x))
 for i := 0; i < len(x); i++ { v := x[i]; if v <= 0 { continue }; a = append(a,v) }
 slices.SortFunc(a,func(x,y int) int { return cmp.Compare(x,y) })
 return a
}
func captured(x []int) []int {
 out := make([]int,0,len(x))
 for _, v := range x { if v > 0 { out = append(out,v) } }
 sort.Slice(out, func(i,j int) bool { return x[i] < x[j] })
 return out
}
func inPlace(x []int) []int {
 out := x[:0]
 for _, v := range x { if v > 0 { out = append(out,v) } }
 slices.Sort(out)
 return out
}
func mutatingCompare(x []int) []int {
 out := make([]int,0,len(x))
 for _, v := range x { if v > 0 { out = append(out,v) } }
 sort.Slice(out, func(i,j int) bool { counter++; return out[i] < out[j] })
 return out
}
func sum(x []int, n int) int {
 var total int
 for _, v := range x { if v > n { total += v } }
 return total
}
func alternate(x []int, n int) int {
 s := 0
 for i := range x { if x[i] <= n { continue }; s = s + x[i] }
 return s
}
func above(value, threshold int) bool { return threshold < value }
func factored(xs []int, threshold int) int {
 var acc int
 for _, item := range xs { if above(item, threshold) { acc += item } }
 return acc
}
func reversed(xs []int, threshold int) int {
 var acc int
 for _, item := range xs { if above(threshold, item) { acc += item } }
 return acc
}
func even(v int) bool { return v%2 == 0 }
func combine(xs []int) int {
 var flags int
 for _, x := range xs { if even(x) { flags |= x } }
 return flags
}
func lengthLoop(xs []int) int {
 flags := 0
 for i := range len(xs) { if xs[i]%2 != 0 { continue }; flags = flags | xs[i] }
 return flags
}
func shorter(xs []int) int {
 flags := 0
 for i := range len(xs)-1 { if even(xs[i]) { flags |= xs[i] } }
 return flags
}
func check(v int) bool { _ = 10 / v; return v%2 == 0 }
func canPanic(xs []int) int {
 var flags int
 for _, x := range xs { if check(x) { flags |= x } }
 return flags
}
func includesEqual(x []int, n int) int {
 s := 0
 for _, v := range x { if v >= n { s += v } }
 return s
}
func boundedSum(x []int, n int) int {
 var s int
 for _, v := range x { if v>n && v<50 { s += v } }
 return s
}
func skipped(x []int, n int) int {
 s := 0
 for i := range x { v:=x[i]; if v<=n || v>=50 { continue }; s = s+v }
 return s
}
func keep(v, n int) bool { return n<v && v<50 }
func boundHelper(x []int, n int) int {
 var s int
 for i := range x { ok:=keep(x[i], n); if ok { s += x[i] } }
 return s
}
func includesLimit(x []int, n int) int {
 var s int
 for _, v := range x { if v<=n { continue }; if v>50 { continue }; s += v }
 return s
}
func year(t time.Time) int { return t.Year() }
func readZone(xs []time.Time, include bool) int {
 var s int
 for _, v := range xs { y:=year(v); if include { s+=y } }
 return s
}
func readAtEntry(xs []time.Time, include bool) int {
 s:=0
 for i := range xs { if y:=year(xs[i]); include { s=s+y } }
 return s
}
func skippedRead(xs []time.Time, include bool) int {
 s:=0
 for i := range xs { if !include { continue }; s=s+year(xs[i]) }
 return s
}
func counted(x []int, n int) int {
 s := 0
 for i := 1; i < len(x); i++ { if x[i] > n { s += x[i] } }
 return s
}
func narrow(x []int) int {
 s := 0
 for _, v := range x { p := int8(127); if p+1 > 0 { s += v } }
 return s
}
func wide(x []int) int {
 s := 0
 for i := range x { p := int16(127); if p+1 > 0 { s += x[i] } }
 return s
}
func nilResult(x []int) []int {
 var out []int
 for _, v := range x { if v > 0 { out = append(out,v) } }
 slices.Sort(out)
 return out
}
func seededUnique(xs []int) []int {
 var a []int
 for _, v := range xs { a = append(a,v) }
 if len(a)==0 { return nil }
 sort.Ints(a)
 out:=a[:1]
 for _, v := range a[1:] { if v!=out[len(out)-1] { out=append(out,v) } }
 return out
}
func shortCircuit(xs []int) []int {
 var a []int
 for i := range xs { a = append(a,xs[i]) }
 if len(a)==0 { return nil }
 slices.Sort(a)
 out:=a[:0]
 for _, v := range a { if len(out)==0 || v!=out[len(out)-1] { out=append(out,v) } }
 return out
}
func first(v, ignored int) int { return v }
func readsEmpty(xs []int) []int {
 var a []int
 for _, v := range xs { a = append(a,v) }
 if len(a)==0 { return nil }
 slices.Sort(a)
 out:=a[:0]
 for _, v := range a {
  if len(out)==0 { out=append(out,first(v,out[len(out)-1])); continue }
  if v!=out[len(out)-1] { out=append(out,v) }
 }
 return out
}
type record struct {rank, id int}
func byRank(x []record) []record {
 var out []record
 for _, v := range x { out = append(out,v) }
 sort.Slice(out, func(i,j int) bool { return out[i].rank < out[j].rank })
 return out
}
func tied(x []record) []record {
 var a []record
 for i := range x { a = append(a,x[i]) }
 slices.SortFunc(a,func(x,y record) int { return cmp.Compare(x.rank,y.rank) })
 return a
}
func overflow(x []record) []record {
 var a []record
 for i := range x { a = append(a,x[i]) }
 slices.SortFunc(a,func(x,y record) int { return x.rank - y.rank })
 return a
}
var counter int
func count(x int) int { counter++; return x }
func transformed(x []int) []int {
 var out []int
 for _, v := range x { if t := count(v); t > 0 { out = append(out,t) } }
 return out
}
func mutatingInit(x []int) []int {
 var out []int
 for i := range x { t := count(x[i]); if t <= 0 { continue }; out = append(out,t) }
 return out
}
func read(x int) int { return x+counter }
func countedFirst(x int) int { if count(x)<read(x) { return x }; return 0 }
func readFirst(x int) int { if read(x)>count(x) { return x }; return 0 }
func tag(v any) bool { _,ok:=v.(int8); return ok }
func tagNarrow(x int) int { if x>0 && tag(int8(1)) { return 1 }; return 0 }
func tagWide(x int) int { if x>0 && tag(int16(1)) { return 1 }; return 0 }
func bounded(x int) int { if x > 10 { return 10 }; return x }
func inverted(n int) int { if n <= 10 { return n } else { return 10 } }
func rounded(f float64) int { if f > 10 { return 10 }; return 0 }
func nanDiffers(f float64) int { if f <= 10 { return 0 }; return 10 }
`)

	results := algorithmFindings(t, dir)
	for _, pair := range []string{
		"positive/guarded", "sum/alternate", "sum/factored", "bounded/inverted", "combine/lengthLoop",
		"boundedSum/skipped", "boundedSum/boundHelper", "readZone/readAtEntry",
		"seededUnique/shortCircuit", "stableWidth/fixedWidth",
	} {
		if results[pair].Kind != exactAlgorithmKind {
			t.Errorf("missing proof for %s", pair)
		}
	}

	ties := results["byRank/tied"]
	if ties.Kind != smells.SiblingClone || !strings.Contains(ties.Evidence, "equal sort keys") {
		t.Errorf("missing warning for distinguishable ties in %q", ties.Evidence)
	}

	for _, pair := range []string{
		"positive/captured", "positive/nilResult", "positive/inPlace", "positive/mutatingCompare",
		"sum/includesEqual", "sum/counted", "transformed/mutatingInit",
		"rounded/nanDiffers", "narrow/wide", "byRank/overflow", "countedFirst/readFirst",
		"tagNarrow/tagWide", "sum/reversed", "combine/shorter", "combine/canPanic",
		"boundedSum/includesLimit", "readZone/skippedRead", "seededUnique/readsEmpty",
		"sharedText/separateText", "natural/stable", "nativeWidth/fixedWidth",
		"indirectWidth/fixedWidth", "indirectWidth/stableWidth",
	} {
		if result := results[pair]; result.Kind != "" {
			t.Errorf("unexpected match for %s in %q", pair, result.Evidence)
		}
	}
}

func TestAlgorithmSortedPrefix(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)

	const domain = `package domain
import "time"
type tick time.Time
func (d tick) instant() time.Time { return time.Time(d) }
func (d tick) Earlier(u tick) bool { return d.instant().Before(u.instant()) }
func (d tick) Later(u tick) bool { return d.instant().After(u.instant()) }
func (d tick) Same(u tick) bool { return d.instant().Equal(u.instant()) }
func (d tick) Shift(n int) tick {
 shifted := d.instant().AddDate(0,0,n)
 return tick(time.Date(shifted.Year(), shifted.Month(), shifted.Day(), 0,0,0,0,time.UTC))
}
func midnight(t time.Time) tick {
 if t.IsZero() { return tick(time.Time{}) }
 return tick(time.Date(t.Year(), t.Month(), t.Day(), 0,0,0,0,time.UTC))
}
type Segment struct { Lo,Hi tick }
func (s Segment) Clean() Segment { return Segment{midnight(s.Lo.instant()),midnight(s.Hi.instant())} }
func (s Segment) Empty() bool { return s.Lo == tick(time.Time{}) && s.Hi == tick(time.Time{}) }
`

	domainPath := filepath.Join(dir, "domain", "domain.go")
	writeFile(t, domainPath, domain)
	writeFile(t, filepath.Join(dir, "first", "a.go"), `package first
import ("sort";"example.com/sample/domain")
func combine(src []domain.Segment) []domain.Segment {
 a := make([]domain.Segment,0,len(src))
 for _, v := range src {
  v = v.Clean()
  if !v.Empty() { a = append(a,v) }
 }
 if len(a)==0 { return nil }
 sort.Slice(a,func(i,j int) bool {
  if a[i].Lo.Same(a[j].Lo) { return a[i].Hi.Earlier(a[j].Hi) }
  return a[i].Lo.Earlier(a[j].Lo)
 })
 out := a[:0]
 for _, v := range a {
  if len(out)==0 { out = append(out,v); continue }
  last := &out[len(out)-1]
  if v.Lo.Later(last.Hi.Shift(1)) { out = append(out,v); continue }
  if v.Hi.Later(last.Hi) { last.Hi = v.Hi }
 }
 return out
}
`)

	const header = `package second
import ("slices";"example.com/sample/domain")
func compare(x,y domain.Segment) int {
 switch {
 case x.Lo.Earlier(y.Lo): return -1
 case x.Lo.Later(y.Lo): return 1
 case x.Hi.Earlier(y.Hi): return -1
 case x.Hi.Later(y.Hi): return 1
 default: return 0
 }
}
`

	const second = `
func seeded(src []domain.Segment) []domain.Segment {
 a := make([]domain.Segment,0,len(src))
 for _, v := range src { if v = v.Clean(); !v.Empty() { a = append(a,v) } }
 if len(a)==0 { return nil }
 slices.SortFunc(a,compare)
 out := a[:1]
 for i := 1; i < len(a); i++ {
  v := a[i]
  n := len(out)-1
  prev := out[n]
  if v.Lo.Later(prev.Hi.Shift(1)) { out = append(out,v) } else if v.Hi.Later(prev.Hi) { out[n].Hi = v.Hi }
 }
 return out
}
`

	var src strings.Builder
	src.WriteString(header + second)

	for _, change := range [][3]string{
		{"suffix", "for i := 1; i < len(a); i++ {\n  v := a[i]", "for _, v := range a[1:] {"},
		{"relativeIndex", "for i := 1; i < len(a); i++ {", "for i := range a[1:] {"},
		{"clipped", "a[:1]", "a[:1:1]"},
		{"alias", "make([]domain.Segment,0,len(src))", "src[:0]"},
		{"inputWrite", "out[n].Hi =", "a[i].Hi ="},
		{"gap", "Shift(1)", "Shift(2)"},
		{"copyOnly", "out[n].Hi =", "prev.Hi ="},
		{"nonNil", "return nil", "return a"},
		{"wrongEnd", "= v.Hi", "= v.Lo"},
		{"changedOrder", "slices.SortFunc(a,compare)", "slices.SortFunc(a,func(x,y domain.Segment) int { return compare(y,x) })"},
	} {
		src.WriteString(strings.Replace(
			strings.Replace(second, "seeded", change[0], 1),
			change[1],
			change[2],
			1,
		))
	}

	writeFile(t, filepath.Join(dir, "second", "b.go"), src.String())

	results := algorithmFindings(t, dir)

	const (
		seeded = "combine/seeded"
		order  = "time values"
	)

	checkAlgorithmMatch(t, seeded, results[seeded], smells.SiblingClone,
		"equal sort keys", "helpers", "terminate", order, "example.com/sample/first/")

	writeFile(t, filepath.Join(dir, "main.go"), `package main
import (_ "example.com/sample/first"; _ "example.com/sample/second")
func main() {}
`)
	results = algorithmFindings(t, dir)

	proven := []string{seeded, "combine/suffix"}
	for _, pair := range proven {
		checkAlgorithmMatch(t, pair, results[pair], exactAlgorithmKind, "UTC", "compacted prefix")
	}

	for pair, result := range results {
		if strings.HasPrefix(pair, "combine/") && !slices.Contains(proven, pair) {
			t.Errorf("unexpected match for %s in %q", pair, result.Evidence)
		}
	}

	for _, test := range []struct{ name, code, want string }{
		{"writeUTC", domain + "func init() { time.UTC = time.Local }", order},
		{"addressUTC", domain + "var location = &time.UTC", order},
		{"customLocation", strings.ReplaceAll(domain, "time.UTC", "time.Local"), order},
		{"rawBranch", strings.Replace(domain,
			"if t.IsZero()", "if t.Year()==2025 { return tick(t) }; if t.IsZero()", 1), order},
		{"lostField", strings.NewReplacer(
			"Lo,Hi tick", "Lo,Hi tick; Tag int",
			"s.Hi.instant())}", "s.Hi.instant()),s.Tag}",
		).Replace(domain), "equal sort keys"},
		{"recursive", strings.Replace(domain, "return s.Lo ==",
			"if s.Lo == tick(time.Time{}) { return s.Empty() }; return s.Lo ==", 1), "terminate"},
		{"panic", strings.Replace(domain,
			"if t.IsZero()", "_ = 1/(t.Year()-2025); if t.IsZero()", 1), "helpers"},
		{"write", strings.Replace(domain, "return d.instant().Before",
			"count++; return d.instant().Before", 1) + "var count int", ""},
	} {
		writeFile(t, domainPath, test.code)

		kind := smells.SiblingClone
		if test.want == "" {
			kind = ""
		}

		checkAlgorithmMatch(t, test.name, algorithmFindings(t, dir)[seeded], kind, test.want)
	}

	writeFile(t, domainPath, domain)
	writeFile(t, filepath.Join(dir, "other", "go.mod"), "module example.com/other\n\ngo 1.23\n")
	writeFile(
		t,
		filepath.Join(dir, "other", "init.go"),
		"package other\nimport \"time\"\nfunc init(){time.UTC=nil}\n",
	)
	writeFile(
		t,
		filepath.Join(dir, "go.mod"),
		"module example.com/sample\n\ngo 1.23\nrequire example.com/other v0.0.0\nreplace example.com/other => ./other\n",
	)
	writeFile(t, filepath.Join(dir, "import.go"), "package main\nimport _ \"example.com/other\"\n")
	checkAlgorithmMatch(
		t,
		"imported init",
		algorithmFindings(t, dir)[seeded],
		smells.SiblingClone,
		order,
	)
}

func TestAlgorithmEquivalentDecisions(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,x:=range []int{-3,4,50}{
 println(lib.Long(x),lib.Clip(x),lib.Limit(x),lib.Rare(x),lib.Effect(x),lib.Narrow(x))
 get:=func()int{return x}; println(lib.Rank(get),lib.Score(get))
}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Rank(get func()int)int{x:=get(); if x<0{return -1};return (x+3)*x}
//slopelint:ignore sibling_clone -- callbacks can inspect their callers
func Score(get func()int)int{x:=get(); if x<0{return -1};return (x+3)*x}
func Long(x int)int{
 y:=max(x,0)
 if y<=20 {return y}
 y=20
 return y
}
func Clip(x int)int{return min(max(x,0),20)}
func Limit(x int)int{
 if x<0{return 0}
 if x>20{return 20}
 return x
}
func Rare(x int)int{
 if x==87654321{return -1}
 return min(20,max(0,x))
}
func Effect(x int)int{
 if x<0{println(x)}
 return min(max(x,0),20)
}
func Narrow(x int)int{
 if x+1<x && x==2147483647{return 0}
 return min(max(x,0),20)
}
`)

	cache := t.TempDir()
	initial := cachedProposals(t, dir, cache, false)
	// Force fresh verification of the callers, leaving the decision
	// functions unchanged so their individual proofs can still replay.
	writeFile(t, filepath.Join(dir, "main_extra.go"), "package main\nconst revision=1\n")

	again := cachedProposals(t, dir, cache, true)
	if again.Combined == nil || !reflect.DeepEqual(initial.Combined, again.Combined) ||
		again.Combined.Proposals != 2 {
		t.Fatalf(
			"expected a single measured result for both redirects, got %+v and %+v",
			initial.Combined,
			again.Combined,
		)
	}

	results := byPair(again)

	pairs := []string{"Clip/Limit", "Clip/Long"}
	for _, pair := range pairs {
		r := results[pair]
		if r.Kind != smells.SiblingClone || r.Impact == nil ||
			!strings.Contains(r.Evidence, "every input") {
			t.Fatalf("missing decision and merge impact for %v: %+v", pair, results)
		}
	}

	for pair, match := range results {
		if !slices.Contains(pairs, pair) && strings.Contains(match.Evidence, "every input") {
			t.Fatalf("invalid equivalence %s: %+v", pair, match)
		}
	}
}

func TestAlgorithmMergeExposesPrivateHelper(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(
		t,
		dir,
		"xs := []int{1, 2}; f:=lib.FirstClass; println(lib.Apply(xs), lib.Filter(xs), f(xs))",
	)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
func Apply(items []int) int {
 var sum int
 for _, item := range items {
  if item > 0 { sum += item }
 }
 return sum
}
const (zero = iota; one)
type limit = int
const floor limit = zero
func positive(item int) bool { return item > floor }
func Filter(xs []int) int {
 total := 0
 for i := range xs {
  if !positive(xs[i]) { continue }
  total = total + xs[i]
 }
 return total
}
func FirstClass(xs []int) int {
 total := 0
 for i := range xs {
  if !(xs[i]>0) { continue }
  total = total + xs[i]
 }
 return total
}
`)

	findings := algorithmFindings(t, dir)

	result := findings["Apply/Filter"]
	if result.Kind != exactAlgorithmKind || result.Impact == nil || result.Implementation == nil {
		t.Fatalf("missing checked implementation: %+v", result)
	}

	if len(result.Implementation.Edits) != 5 ||
		!slices.Equal(spanNames(result.Impact.Unused), []string{"limit", "floor", "positive"}) ||
		result.Impact.Lines != result.Impact.Statements.Lines+3 ||
		result.NetLines != result.Implementation.BeforeLines-result.Implementation.AfterLines {
		t.Fatalf(
			"remove the predicate, constant and type alias, preserving the iota group: %+v",
			result,
		)
	}

	alias := findings["Apply/FirstClass"]
	if alias.Impact != nil || alias.Implementation != nil {
		t.Fatalf("function value can keep the declaration live: %+v", alias)
	}
}
