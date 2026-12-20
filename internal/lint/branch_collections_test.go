package lint

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

func TestClosedWorldCollectionChecks(t *testing.T) {
	t.Parallel()
	issues, report := (branchFixture{
		entry: `lib.CopyGeneric[[]int](2)
for _,b:=range []bool{false,true}{
  rows,_:=lib.Read(b)
  packet:=lib.PacketFor(b)
  println(packet.Meta[0].Flag,packet.Rows[0].Info.Flag,len(packet.Rows),lib.Buffered(b))
  println(lib.PackFlag(b)[0].Info.Flag,lib.Forward(b)[0].Info.Flag,lib.Scrub(b)[0].Info.Flag,lib.First(rows),lib.Pack(b)[0].Info.Flag,lib.Add(b)[0].Info.Flag,lib.Clone(b)[0].Info.Flag,lib.Hidden(b)[0].Tag)
 }`,
		lib: `package lib
func CopyGeneric[S ~[]int](n int) {
 data:=[]int{1}
 alias:=S(data)
 alias[0]=0
 println(written(data[0]))
 s:=make(S,1,n)
 copy(s,[]int{1})
 println(Score(s==nil),Score(append(S(nil),[]int{3}...)==nil))
}
func written(value int) int {if value==1{return 3};return 5}
type Detail struct { Flag bool }
type Row struct { Info Detail; Tag int }
func Score(b bool)int{if b{return 4};return 1}
func row(b bool)Row{return Row{Info:Detail{Flag:Score(b)==4},Tag:9}}
func Read(b bool)([]Row,error){return []Row{row(b)},nil}
func PackFlag(b bool)[1]Row{
 if b{return [1]Row{{Info:Detail{Flag:true}}}}
 return [1]Row{}
}
func Select(b bool)[]Row{
 if b{return []Row{{Info:Detail{Flag:true}}}}
 return []Row{{}}
}
func Forward(b bool)[]Row{return Select(b)}
type Packet struct {Meta [1]Detail;Rows []Row}
func PacketFor(b bool)Packet{
 if b{return Packet{Meta:[1]Detail{{true}},Rows:[]Row{{Info:Detail{Flag:true}},{}}}}
 return Packet{Rows:[]Row{{}}}
}
func Scrub(b bool)[]Row{r:=Select(b);r[0].Info.Flag=false;return r}
func First(rows []Row)bool{return rows[0].Info.Flag}
func Pack(b bool)[2]Row{return [2]Row{row(b)}}
func Add(b bool)[]Row{return append([]Row(nil),row(b))}
func Buffered(b bool)int{
 buf:=make([]int,0,1)
 var old []int
 for i:=range "ab" {
  n:=1
  if i==0{n=Score(b)}
  next:=append(buf,n)
  if i>0{return old[0]}
  old=next
 }
 return 1
}
func Clone(b bool)[]Row{
 rows,_:=Read(b)
 clone:=make([]Row,len(rows))
 copy(clone,rows)
 return clone
}
func hiddenTag(b bool)int{if b{return 2};return 1}
func Hidden(b bool)[]Row{
 rows:=append([]Row(nil),Row{Tag:hiddenTag(b)})
 copyOfRows:=make([]Row,len(rows))
 copy(copyOfRows,rows)
 return copyOfRows
}
`,
		tests: `package lib_test
import("testing";"example.com/sample/lib")
func TestRead(t *testing.T){
 rows,err:=lib.Read(false)
 if err!=nil||len(rows)!=1||rows[0].Info.Flag{t.Fatal("unexpected flag")}
}
func TestDemand(t *testing.T){
 if lib.Forward(false)[0].Info.Flag{t.Fatal("unexpected flag")}
}
func requireFlag(t *testing.T, rows []lib.Row){
 if rows[0].Info.Flag{t.Fatal("helper flag")}
}
func TestHelper(t *testing.T){requireFlag(t,lib.Forward(false))}
func TestArray(t *testing.T){
 if lib.PackFlag(false)[0].Info.Flag{t.Fatal("array value")}
}
func TestScrub(t *testing.T){
 if lib.Scrub(false)[0].Info.Flag{t.Fatal("cleared flag")}
}
func TestTable(t *testing.T){
 for _,tc:=range []struct{on,want bool}{{true,true},{false,false}}{
  rows,_:=lib.Read(tc.on)
  if rows[0].Info.Flag!=tc.want{t.Fatal("table")}
 }
}
func TestArgument(t *testing.T){
 rows,_:=lib.Read(true)
 if !lib.First(rows){t.Fatal("missing flag")}
}
func TestPack(t *testing.T){
 a:=lib.Pack(false)
 c:=a
 c[1].Tag=3
 if c[0].Info.Flag{t.Fatal("array")}
}
func alternate(b,option bool)[]lib.Row{
 if option {return []lib.Row{{Info:lib.Detail{Flag:lib.Score(b)==4},Tag:1}}}
 return []lib.Row{{Info:lib.Detail{Flag:lib.Score(b)==4},Tag:2}}
}
func TestJoin(t *testing.T){
 if alternate(false,len(t.Name())>0)[0].Info.Flag{t.Fatal("unrelated field")}
}
func TestBuilt(t *testing.T){
 rows:=make([]lib.Row,1)
 rows[0].Info.Flag=lib.Score(true)==4
 if !rows[0].Info.Flag{t.Fatal("write")}
}
func TestAdd(t *testing.T){if !lib.Add(true)[0].Info.Flag{t.Fatal("append")}}
func TestReuseBuffer(t *testing.T){if lib.Buffered(false)!=1{t.Fatal("reused backing array")}}
func TestClone(t *testing.T){if lib.Clone(false)[0].Info.Flag{t.Fatal("copy")}}
func TestHidden(t *testing.T){
 if lib.Hidden(true)[0].Info.Flag || lib.Hidden(false)[0].Info.Flag { t.Fatal("sibling") }
}
func replace(r []lib.Row){r[0].Info.Flag=false}
func TestPacket(t *testing.T){
 p:=lib.PacketFor(true)
 replace(p.Rows)
 if !p.Meta[0].Flag{t.Error("copied field")}
 if len(p.Rows)!=2{t.Error("copied header")}
 if p.Rows[0].Info.Flag{t.Fatal("replaced element")}
}
func alias(r []lib.Row)[]lib.Row{return r}
func TestWriter(t *testing.T){
 rows,_:=lib.Read(false)
 replace(rows)
 if rows[0].Info.Flag{t.Fatal("writer")}
}
func TestAlias(t *testing.T){
 rows,_:=lib.Read(false)
 x:=alias(rows)
 x[0].Info.Flag=false
 if rows[0].Info.Flag{t.Fatal("alias")}
}
func duplicate(b bool)([]lib.Row,[]lib.Row){rows,_:=lib.Read(b);return rows,rows}
func TestPair(t *testing.T){
 rows,x:=duplicate(false)
 x[0].Info.Flag=false
 if rows[0].Info.Flag{t.Fatal("tuple")}
}
func TestCapture(t *testing.T){
 rows,_:=lib.Read(false)
 mutate:=func(){rows[0].Info.Flag=false}
 mutate()
 if rows[0].Info.Flag{t.Fatal("capture")}
}
func TestReuse(t *testing.T){
 data:=make([]lib.Row,1)
 rows:=append(data[:0],lib.Row{Info:lib.Detail{Flag:lib.Score(false)==4}})
 data[0].Info.Flag=false
 if rows[0].Info.Flag{t.Fatal("append through alias")}
}
func TestIndex(t *testing.T){
 rows,_:=lib.Read(false)
 if rows[len(t.Name())-len("TestIndex")].Info.Flag{t.Fatal("unknown index")}
}
`,
	}).analyze(t)

	if strings.Contains(joinMessages(issues), "\"written\"") {
		t.Fatalf("mutation through a generic slice lost: %s", joinMessages(issues))
	}

	var got []string

	for _, change := range report.Changes {
		name := change.Function[strings.LastIndexByte(change.Function, '.')+1:]
		for _, w := range change.Checks {
			test := w.Test[strings.LastIndexByte(w.Test, '.')+1:]
			got = append(got, fmt.Sprintf("%s %t %s %s", name, change.Keep, test, w.Baseline))
		}
	}

	slices.Sort(got)

	want := []string{
		"PackFlag true TestArray passes",
		"PacketFor false TestPacket passes",
		"PacketFor false TestPacket passes",
		"Score false TestAdd passes",
		"Score false TestArgument passes",
		"Score false TestBuilt passes",
		"Score false TestTable passes",
		"Score true TestClone passes",
		"Score true TestJoin passes",
		"Score true TestPack passes",
		"Score true TestRead passes",
		"Score true TestTable passes",
		"Select true TestDemand passes",
		"Select true TestHelper passes",
	}

	checkExcludedCollections(t, report.Requirements)

	// At the sole test input Score(false) is 1. Skipping that call in the
	// loop changes neither append's operand nor the subsequent aliased read.
	buffered := slices.ContainsFunc(issues, func(issue Issue) bool {
		return issue.Kind == unassertedBranchKind && strings.Contains(issue.Message, `"Buffered"`)
	})
	if !slices.Equal(got, want) || report.Unasserted != 3 || !buffered {
		t.Fatalf(
			"checks %v, want %v. Unasserted %d. Changes %+v. Issues %s",
			got,
			want,
			report.Unasserted,
			report.Changes,
			joinMessages(issues),
		)
	}
}

func checkExcludedCollections(t *testing.T, requirements []observe.Requirement) {
	t.Helper()

	var excluded []string

	for _, req := range requirements {
		if len(req.Excludes) > 0 {
			excluded = append(excluded, req.Test[strings.LastIndexByte(req.Test, '.')+1:])
		} else if strings.HasSuffix(req.Test, ".TestPacket") && req.Baseline != "unknown" {
			t.Fatalf("read a mutable element as a copied field: %+v", req)
		}
	}

	slices.Sort(excluded)

	if !slices.Equal(
		excluded,
		[]string{"TestArray", "TestDemand", "TestHelper", "TestPacket", "TestPacket"},
	) {
		t.Fatalf("traced incompatible outcomes %v", excluded)
	}
}
