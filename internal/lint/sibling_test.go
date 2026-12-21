package lint

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

func TestSiblingRequiresMoreThanSimilarCalls(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, "lib.Group16(nil); lib.Group32(nil)")

	const code = `
type Range16 struct { Min, Max int16 }
func Group16(sets [][]int16) []Range16 {
 output := make([]Range16,0,len(sets))
 for i, batch := range sets {
  if len(batch)==0 {
   continue
  }
  bounds := bounds16[int16](batch)
  if bounds.Min == bounds.Max {
   continue
  }
  if i == 0 {
   log.Print(i)
  }
  output = append(output,bounds)
 }
 return output
}
func bounds16[T ~int16](batch []T) Range16 {
 low := int16(batch[0])
 high := low
 for _,raw:=range batch[1:] {
  item := int16(raw)
  if item<low {
   low=item
   log.Print(int16(low))
  }
  if item>high {
   high=item
   log.Print(int16(high))
  }
 }
 return Range16{low,high}
}
`

	variant := strings.NewReplacer("16", "32", "batch", "chunk", "low", "lowest").Replace(code)
	writeFile(
		t,
		filepath.Join(dir, "lib", "lib.go"),
		"package lib\nimport \"log\"\n//line alt.go:500\n"+code+variant,
	)

	report := new(observe.Report)
	issues := lintInDirWithOptions(t, dir, Options{BranchReport: report})

	for _, issue := range issues {
		if issue.Kind == smells.SiblingClone {
			t.Errorf("different helper operations: %s", issue.Message)
		}
	}

	if len(report.Consolidations) > 0 {
		t.Errorf("unsupported edits: %+v", report.Consolidations)
	}
}

func TestSiblingExcludesCallsAlreadyShared(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	// A single long call is not a repeated implementation.
	first := "func Format16(x int16) string {\nreturn fmt.Sprint(\n" + strings.Repeat(
		"x,\n",
		24,
	) + ")\n}\n"
	second := strings.ReplaceAll(first, "16", "32")
	writeFile(t, filepath.Join(dir, "sample.go"), "package sample\nimport \"fmt\"\n"+first+second)

	for _, issue := range lintInDir(t, dir) {
		if issue.Kind == smells.SiblingClone {
			t.Errorf("incidental overlap: %s", issue.Message)
		}
	}
}

func TestSiblingExtractablePrefix(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)

	// This second prefix would save lines but create a helper that
	// violates the result limit. All four locals stay live.
	const wide = `
 a,b,c,d:=x,x+1,x+2,x+3
 for i:=1;i<64;i++ {
  a+=b*i
  b^=a-c
  c+=i*d+b
  d^=c+a+b
 }
`

	const part = `
  total := first ^ second
  total += bits.Reverse16(second)
  total >>= 2
  total -= bits.RotateLeft16(first, 9)
  total ^= first
  total += second
  total *= first
  total += bits.ReverseBytes16(total)
  total >>= 1
  total |= second
  total ^= bits.Reverse16(first)
  defer println(total)
`
	writeFile(t, filepath.Join(dir, "lib.go"), `package sample
import "math/bits"
//line virtual.go:500
func firstPair(first,second uint16) uint16 {
 if first==0{return second}
`+part+`
 return 1+total
}
func nextPair(first,second uint16) int {
 first+=second
`+part+`
 return int(total)
}
func sum(x int)int{
 if x<0{return x}
`+wide+`
 return a+b+c+d
}
func check(x int)bool{
 x^=42
`+wide+`
 return a+b==c+d
}
`)

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	if len(report.Consolidations) != 2 || report.Consolidations[1].Implementation != nil {
		t.Fatalf(
			"expected a checked prefix and a duplicate without a suitable helper, got %+v",
			report.Consolidations,
		)
	}

	c := report.Consolidations[0]

	impl := c.Implementation
	if !c.Groups[0].Section || impl == nil || impl.Delta.Tokens >= 0 || len(impl.Edits) != 3 ||
		c.NetLines != c.MatchedLines-c.AddedLines {
		t.Fatalf("unverified section or cost: %+v", c)
	}

	if !strings.Contains(impl.Edits[0].Start, "lib.go:") ||
		!strings.Contains(impl.Edits[0].Text, "total := shared") ||
		!strings.Contains(impl.Edits[2].Text, "return total") ||
		strings.Contains(impl.Edits[2].Text, "defer") {
		t.Fatalf("must return total and keep defer at each caller: %+v", impl.Edits)
	}
}

func TestSharingReusesImplementationsAcrossPackages(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "store", "keys.go"), `package store

type Item struct{ ID, SKU int; Region string }
func (i Item) Number()int{return i.SKU}
func (i Item) Next()int{println(i.ID);return i.SKU}
type Key struct{ Owner, Code int; Region, Class string }
type Index struct{ ID, SKU int; Region, Category string }
func Default(v Item)Index{
 return Index{
  ID:v.ID,
  SKU:v.SKU,
  Region:v.Region,
  Category:"base",
 }
}
func Entry(category string, v Item)Index{
 return Index{
  ID:v.ID,
  SKU:v.SKU,
  Region:v.Region,
  Category:category,
 }
}
func Save(i Item, class string)Key {
 k:=Key{
  Owner:i.ID,
  Code:i.Number(),
  Region:i.Region,
  Class:class,
 }
 println(k.Code)
 return k
}
func collect[V any](src map[string]V)[]string{
 result:=make([]string,0,len(src))
 for k:=range src{
  result=append(result,k)
 }
 order(result)
 return result
}
func order(keys []string){ if len(keys)>0 { keys[0]="" } }
func Normalize(keys []string){order(keys)}
func Changed(keys []string){order(keys);println(len(keys))}
func First(m map[string]int)string{return collect(m)[0]}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import data "example.com/sample/store"
func main(){
 println(first(nil),different(nil),data.First(nil))
 println(index(data.Item{}),sku(data.Item{}, "new"),data.Default(data.Item{}).ID)
 println(save(data.Item{}),key(data.Item{}).Code,unsafeKey(data.Item{}).Owner)
}
func index(item data.Item)int{
 entry:=data.Index{
  ID:item.ID,
  SKU:item.SKU,
  Region:item.Region,
 }
 return entry.ID+entry.SKU
}
func sku(order data.Item, kind string)int{
 key:=data.Index{
  ID:order.ID,
  SKU:order.SKU,
  Region:order.Region,
  Category:kind,
 }
 println(key.ID)
 return key.SKU
}
func first(m map[string]bool)int{
 if m==nil{return -1}
 keys:=make([]string,0,len(m))
 for name:=range m{
  keys=append(keys,name)
 }
 data.Normalize(keys)
 return len(keys)
}
func different(m map[string]int)string{
 names:=make([]string,0,len(m))
 for id:=range m{
  names=append(names,id)
 }
 data.Changed(names)
 return names[0]
}
func key(order data.Item)data.Key{
 return data.Key{
  Owner:order.ID,
  Code:order.Number(),
  Region:order.Region,
 }
}
func save(item data.Item)bool{
 seen:=map[data.Key]struct{}{}
 seen[data.Key{
  Owner:item.ID,
  Code:item.Number(),
  Region:item.Region,
  Class:"active",
 }]=struct{}{}
 return len(seen)!=0
}
func unsafeKey(order data.Item)data.Key{
 return data.Key{
  Owner:order.ID,
  Code:order.Next(),
  Region:order.Region,
 }
}
`)

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	var edits strings.Builder

	for _, plan := range report.Consolidations {
		if impl := plan.Implementation; impl != nil {
			edits.WriteString(proposedCode(impl))
		}
	}

	if report.Combined == nil || report.Combined.Proposals != 3 ||
		report.Combined.Delta.Tokens >= 0 ||
		len(report.Combined.Delta.Introduced) != 2 {
		t.Fatalf("joint check failed: %+v\n%s", report.Combined, edits.String())
	}

	for _, want := range []string{
		"keys := data.Collect(m)",
		"data.NewKey(&order, \"\")",
		"data.NewKey(&item, \"active\")",
		"Collect(m)",
		"Entry(\"base\", v)",
		"data.Entry(kind, order)",
		"data.Entry(\"\", item)",
	} {
		if !strings.Contains(edits.String(), want) {
			t.Errorf("missing %q:\n%s", want, edits.String())
		}
	}

	if strings.Contains(edits.String(), "names :=") ||
		strings.Count(edits.String(), "data.NewKey(") != 2 {
		t.Fatalf("a different effect or getter was replaced:\n%s", edits.String())
	}
}

func TestSharingPreservesObservedWrites(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	// A pointer, a closure or a recovery can expose a partial write even
	// when the transformed program still type-checks.
	const part = `
 n++
 n*=3
 n^=17
 for i:=0;i<4;i++{
  n+=i
  probe()
  n*=7
  n>>=2
 }
 n+=42
 n^=5
`
	writeFile(t, filepath.Join(dir, "local.go"), `package sample
var action func()
func probe(){ if action!=nil{action()} }
func keep(*int){}
func handle(){recover()}
func A(n int)int{
 if n<0{return 0}
`+part+`
 return n+1
}
func B(n int)int{
 println(n)
`+part+`
 return -n
}
func Address(n int)int{
 keep(&n)
`+part+`
 return n*2
}
func Capture(n int)int{
 action=func(){println(n)}
`+part+`
 return n/2
}
func Named()(n int){
 defer handle()
`+part+`
 return
}
`)

	var report observe.Report
	lintInDirWithOptions(t, dir, Options{BranchReport: &report})

	for _, plan := range report.Consolidations {
		if impl := plan.Implementation; impl != nil {
			g := plan.Groups[0]
			if g.Reference.Name != "A" || len(g.Siblings) != 1 || g.Siblings[0].Name != "B" {
				t.Fatalf("exposed writes moved: %+v", plan.Groups)
			}

			if len(impl.Edits) != 3 || !strings.HasPrefix(impl.Edits[0].Text, "n = ") ||
				!strings.HasPrefix(impl.Edits[1].Text, "n = ") {
				t.Fatalf("unverified copies: %+v", impl.Edits)
			}

			return
		}
	}

	t.Fatal("no checked extraction for the two unaliased inputs")
}

// Resolving a possible forwarder loads the body of image.Pt. The two
// Rectangle copies must never make that read-only dependency an edit target.
func TestSharingKeepsDependenciesReadOnly(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import "image"
func point(x,y int)image.Point{return image.Pt(x+1,y)}
func draw(x,y int){
 p:=image.Pt(x,y)
 if p.X==x{
  println(p.Y)
 }
}
func shift(x,y int)int{
 p:=point(x,y)
 if p.X==x{
  println(p.Y)
 }
 return x+y
}
func copyA(r image.Rectangle)image.Rectangle{
 if r.Empty(){return image.Rectangle{}}
 return image.Rectangle{
  Min:r.Min,
  Max:r.Max,
 }
}
func copyB(x image.Rectangle)image.Rectangle{
 println(x.Max.X)
 b:=image.Rectangle{
  Min:x.Min,
  Max:x.Max,
 }
 return b
}
func main(){draw(1,2);println(shift(3,4),copyA(image.Rectangle{}).Max.X,copyB(image.Rectangle{}).Min.Y)}
`)

	opts := Options{ClosedWorld: true, BranchReport: new(observe.Report)}
	if _, err := LintRepository(t.Context(), nil, dir, opts, nil); err != nil {
		t.Fatal(err)
	}

	for _, p := range opts.BranchReport.Consolidations {
		if p.Implementation != nil {
			t.Errorf("unexpected proposal: %+v", p.Implementation)
		}
	}
}
