package lint

import (
	"strings"
	"testing"
)

func TestClosedWorldMaskedErrors(t *testing.T) {
	t.Parallel()
	issues, _ := (branchFixture{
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
}
