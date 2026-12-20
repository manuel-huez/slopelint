package lint

import (
	"path/filepath"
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
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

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

func TestAlgorithmSliceFoldsAndGuards(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "example.go"), `package example
import ("sort"; "slices"; "cmp")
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
	} {
		if result := results[pair]; result.Kind != "" {
			t.Errorf("unexpected match for %s in %q", pair, result.Evidence)
		}
	}
}

func TestAlgorithmSortedPrefix(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "domain", "domain.go"), `package domain
import "time"
type tick time.Time
func (d tick) instant() time.Time { return time.Time(d) }
func (d tick) Earlier(u tick) bool { return d.instant().Before(u.instant()) }
func (d tick) Later(u tick) bool { return d.instant().After(u.instant()) }
func (d tick) Same(u tick) bool { return d.instant().Equal(u.instant()) }
func (d tick) Shift(n int) tick { return tick(d.instant().AddDate(0,0,n)) }
func midnight(t time.Time) tick {
 if t.IsZero() { return tick(time.Time{}) }
 return tick(time.Date(t.Year(), t.Month(), t.Day(), 0,0,0,0,time.UTC))
}
type Segment struct { Lo,Hi tick }
func (s Segment) Clean() Segment { return Segment{midnight(s.Lo.instant()),midnight(s.Hi.instant())} }
func (s Segment) Empty() bool { return s.Lo == tick(time.Time{}) && s.Hi == tick(time.Time{}) }
`)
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

	match := results["combine/seeded"]
	if match.Kind != smells.SiblingClone || !strings.Contains(match.Evidence, "equal sort keys") ||
		!strings.Contains(
			match.Evidence,
			"helpers",
		) || !strings.Contains(match.Evidence, "terminate") ||
		!strings.Contains(match.Evidence, "time values") ||
		!strings.Contains(match.Evidence, "example.com/sample/first/") {
		t.Errorf("unexpected conditional match %q", match.Evidence)
	}

	for pair, result := range results {
		if strings.HasPrefix(pair, "combine/") && pair != "combine/seeded" {
			t.Errorf("unexpected match for %s in %q", pair, result.Evidence)
		}
	}
}

func TestAlgorithmEquivalentDecisions(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,x:=range []int{-3,4,50}{
 println(lib.Long(x),lib.Clip(x),lib.Limit(x),lib.Rare(x),lib.Effect(x),lib.Narrow(x))
}`)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), `package lib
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

	results := algorithmFindings(t, dir)

	pairs := []string{"Clip/Limit", "Clip/Long"}
	for _, pair := range pairs {
		r := results[pair]
		if r.Kind != smells.SiblingClone || r.Impact == nil ||
			!strings.Contains(r.Evidence, "every input") {
			t.Fatalf("missing decision and merge estimate for %v: %+v", pair, results)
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
func positive(item int) bool { return item > 0 }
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
	if result.Kind != exactAlgorithmKind || result.Impact == nil ||
		len(result.Impact.Unused) != 1 ||
		result.Impact.Unused[0].Name != "positive" ||
		result.NetLines != result.MatchedLines+1 {
		t.Fatalf(
			"the surviving loop inlines the predicate, so the helper loses its last use: %+v",
			result,
		)
	}

	alias := findings["Apply/FirstClass"]
	if alias.Kind != exactAlgorithmKind || alias.Impact != nil || alias.AddedLines == 0 ||
		alias.NetLines >= alias.MatchedLines {
		t.Fatalf("function value can keep the declaration live: %+v", alias)
	}
}
