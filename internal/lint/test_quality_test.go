package lint

import (
	"strings"
	"testing"
)

func TestClosedWorldIneffectiveChecks(t *testing.T) {
	t.Parallel()
	issues, _ := (branchFixture{
		entry: `println(lib.Read())`,
		lib: `package lib
import "os"
func Read()error {_,err:=os.Stat("file");return err}
`,
		tests: `package lib_test
import("testing"; "math"; "example.com/sample/lib")
func TestIndependent(t *testing.T){
 if n:=len(t.Name());n!=n{t.Error("wrong length")}
 if len(t.Name())<0{t.Error("invalid length")}
}
func TestEarlier(t *testing.T){
 err:=lib.Read()
 if err!=nil{t.Fatal(err)}
 if err!=nil{t.Fatal("already checked")}
 checkSize(t,t.Name())
}
func checkSize(t *testing.T, s string){
 if len(s)!=4{t.Fatal("expected 4")}
 if 2>len(s){t.Error("short")}
}
func TestBound(t *testing.T){
 n:=len(t.Name())
 if n<2{t.Skip("short")}
 if n<=1{t.Error("unreachable")}
 if n<=2{t.Fatal("may be 2")}
}
func TestMutable(t *testing.T){
 err:=lib.Read()
 if err!=nil{t.Error(err)}
 if err!=nil{t.Fatal("still relevant")}
 if err=lib.Read();err!=nil{t.Fatal(err)}
 v:=math.Float64frombits(uint64(len(t.Name())))
 if v!=v{t.Fatal("nan")}
 if s:=t.Name();s!=s||s==""{t.Error("empty")}
 m:=map[string]bool{"a":true}
 if len(m)!=1 {t.Fatal("one")}
 delete(m,"a")
 if len(m)==0 {t.Fatal("empty")}
}
func unusedCheck(t *testing.T,n int){
 if n!=1{t.Fatal("one")}
 if n<1{t.Fatal("unreachable in uncalled helper")}
}
`,
	}).analyze(t)

	var got []string

	for _, i := range issues {
		if i.Kind == "ineffective_assertion" {
			got = append(got, i.Message)
		}
	}

	checks := strings.Join(got, "\n")
	if len(got) != 5 || strings.Count(checks, "TestIndependent") != 2 ||
		!strings.Contains(checks, "TestEarlier") || !strings.Contains(checks, "checkSize") ||
		!strings.Contains(checks, "TestBound") {
		t.Fatalf("impossible checks %v", got)
	}
}

func TestClosedWorldMaskedErrors(t *testing.T) {
	t.Parallel()
	issues, report := (branchFixture{
		entry: `println(lib.Verify("open",1))`,
		lib: `package lib
import ("errors"; "encoding/json"; "encoding/json/jsontext"; "net/http"; "io";"strings")
type Message struct {Level string ` + "`" + `json:"tier"` + "`" + `; Count int}
func accept(count int)error{if count<0{return errors.New("bad number")};return nil}
func Verify(level string,count int)error{
 if level!="open"{return errors.New("access denied")}
 if err:=accept(count);err!=nil{return err}
 return nil
}
func read(r *http.Request,v any)error{
 defer func(){_=r.Body.Close()}()
 limited:=&io.LimitedReader{R:r.Body,N:512}
 d:=json.NewDecoder(limited)
 d.DisallowUnknownFields()
 if err:=d.Decode(v);err!=nil{return err}
 if limited.N<=0{return errors.New("size")}
 return nil
}
func Parse(r *http.Request)(Message,error){
 var m Message
 if err:=read(r,&m);err!=nil{return Message{},err}
 if m.Level!="open"&&m.Level!="admin"{return Message{},errors.New("access denied")}
 if err:=accept(m.Count);err!=nil{return Message{},err}
 return m,nil
}
func Direct(s string)error{
 var m Message
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level==""{return errors.New("missing tier")}
 if err:=accept(m.Count);err!=nil{return err}
 return nil
}
func Shifted(s string)error{
 var m Message
 limited:=&io.LimitedReader{R:strings.NewReader(s),N:512}
 _,_=io.CopyN(io.Discard,limited.R,5)
 if err:=json.NewDecoder(limited).Decode(&m);err!=nil{return err}
 if m.Level==""{return errors.New("missing tier")}
 if err:=accept(m.Count);err!=nil{return err}
 return nil
}
type Managed Message
func (m *Managed) UnmarshalJSON(b []byte)error{m.Level="open";return nil}
func ManagedInput(s string)error{
 var m Managed
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level==""{return errors.New("missing tier")}
 if err:=accept(m.Count);err!=nil{return err}
 return nil
}
type Source Message
func (m *Source) UnmarshalJSONFrom(d *jsontext.Decoder)error{m.Level="open";return d.SkipValue()}
func Custom(s string)error{
 var m Source
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level==""{return errors.New("missing tier")}
 if err:=accept(m.Count);err!=nil{return err}
 return nil
}
func Sequential(s string)error{
 var m Message
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level==""{return errors.New("missing tier")}
 if m.Count<0{return errors.New("negative")}
 return nil
}
func Default(s string)error{
 var m Message
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level==""{m.Level="open"}
 if m.Level!="open"{return errors.New("missing tier")}
 if err:=accept(m.Count);err!=nil{return err}
 return nil
}
func Adjacent(s string)error{
 var m Message
 if err:=json.Unmarshal([]byte(s),&m);err!=nil{return err}
 if m.Level=="banned"{return errors.New("banned")}
 if m.Level==""{return errors.New("missing tier")}
 return nil
}
`,
		tests: `package lib_test
import("testing"; "strings"; "net/http/httptest"; "example.com/sample/lib")
func TestJSON(t *testing.T) {
 for name,body:=range map[string]string{
  "a":` + "`" + `{"count":-5}` + "`" + `,"b":` + "`" + `{"count":-2}` + "`" + `,
  "c":` + "`" + `{"TIER":"open","count":-1}` + "`" + `,"d":` + "`" + `{}{}` + "`" + `,
 } {
  t.Run(name,func(t *testing.T){
   t.Parallel()
   req:=httptest.NewRequest("POST","/",strings.NewReader(body))
   if _,err:=lib.Parse(req);err==nil{t.Fatal("invalid")}
  })
 }
}
func TestRows(t *testing.T){
 for _,n:=range []int{-1,-2}{
  if err:=lib.Verify("closed",n);err==nil{t.Error("invalid")}
 }
}
func TestLiteral(t *testing.T){
 if err:=lib.Direct("{}");err==nil{t.Error("invalid")}
 if err:=lib.Sequential("{\"Count\":-1}");err==nil{t.Error("invalid")}
}
func TestSpecific(t *testing.T){
 req:=httptest.NewRequest("POST","/",strings.NewReader("{}"))
 for i:=0;i<2;i++{
  if _,err:=lib.Parse(req);err==nil{t.Error("empty")}
 }
 if err:=lib.Adjacent("{}");err==nil{t.Error("missing")}
 if err:=lib.Shifted("{\"x\":{\"tier\":\"open\",\"count\":1}}");err==nil{t.Error("wrong error")}
 if err:=lib.ManagedInput("{}");err==nil{t.Error("wrong error")}
 if err:=lib.Custom("{}");err==nil{t.Error("wrong error")}
 if err:=lib.Default("{}");err==nil{t.Error("wrong error")}
 if err:=lib.Direct("{}");err==nil||err.Error()!="missing tier"{t.Fatal("wrong error")}
 if err:=lib.Direct(` + "`" + `{"Tier":"open","Count":-1}` + "`" + `);err==nil{t.Fatal("invalid")}
 for _,n:=range []int{-1,-2}{
  if err:=lib.Verify("open",n);err==nil{t.Fatal("invalid")}
 }
}
`,
	}).analyze(t)

	var hits []string

	for _, i := range issues {
		if i.Kind == "masked_test_case" {
			hits = append(hits, i.Message)
		}
	}

	got := strings.Join(hits, "\n")
	if len(hits) != 4 || strings.Count(got, "the call to accept") != 3 ||
		!strings.Contains(got, "cannot reach the error return") ||
		!strings.Contains(got, "rows [1 2] without field Level") ||
		strings.Contains(got, "Specific") {
		t.Fatalf("masked checks %v", hits)
	}

	var decisions []string

	for _, r := range report.Requirements {
		if strings.HasSuffix(r.Test, ".TestJSON") {
			decisions = append(decisions, r.Baseline)
		}
	}

	if strings.Join(decisions, ",") != "passes,passes,unknown,unknown" {
		t.Fatalf("conditional results for the request rows %v", decisions)
	}
}
