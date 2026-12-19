package lint

import (
	"fmt"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRepoDeadCodeKeepsOptionalIOMethods(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "go.mod"), `module example.com/sample

go 1.22

require github.com/ulikunitz/xz v0.0.0

replace github.com/ulikunitz/xz => ./xz
`)
	writeTestMain(t, tmp, `	_ = lib.Live()`)
	writeFile(t, filepath.Join(tmp, "xz", "go.mod"), "module github.com/ulikunitz/xz\n\ngo 1.22\n")
	writeFile(t, filepath.Join(tmp, "xz", "lzma", "reader.go"), `package lzma

import "io"

type ReaderConfig struct{}

func (ReaderConfig) NewReader(io.Reader) error {
	return nil
}
`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import (
	"io"

	"github.com/ulikunitz/xz/lzma"
)

type headerReader struct{}

func (*headerReader) Read([]byte) (int, error) { return 0, io.EOF }
func (*headerReader) ReadByte() (byte, error) { return 0, io.EOF }
func (*headerReader) WriteTo(io.Writer) (int64, error) { return 0, nil }
type destination struct{}
func (*destination) Write(p []byte) (int,error){return len(p),nil}
func (*destination) ReadFrom(io.Reader)(int64,error){return 0,nil}
func (*headerReader) unusedPrivate() {}

func Live() error {
	_, _ = io.Copy(io.Discard,&headerReader{})
	_, _ = io.CopyBuffer(&destination{},io.LimitReader(&headerReader{},3),nil)
	return lzma.ReaderConfig{}.NewReader(&headerReader{})
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, unexpected := range []string{
		`method "Read"`,
		`method "ReadByte"`,
		`method "WriteTo"`,
		`method "ReadFrom"`,
	} {
		if strings.Contains(joined, unexpected) {
			t.Fatalf(
				"optional IO method reported dead for %q, got:\n%s",
				unexpected,
				joined,
			)
		}
	}

	if !strings.Contains(
		joined,
		`private method "unusedPrivate" is never used by production code`,
	) {
		t.Fatalf("expected unused private method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsMethodsOfTupleReturnedInterface(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	sink, _ := lib.Open()
	sink.Write()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type Sink interface{ Write() }

type fileSink struct{}

func newFileSink() (*fileSink, error) { return &fileSink{}, nil }

func (*fileSink) Write() {}

func Open() (Sink, error) {
	return newFileSink()
}
`)

	if joined := joinMessages(lintInDir(t, tmp)); strings.Contains(joined, `"Write"`) {
		t.Fatalf("tuple-returned interface method reported dead:\n%s", joined)
	}
}

func TestClosedWorldSimulatesRemovals(t *testing.T) {
	t.Parallel()
	dir := newTestModule(t)
	writeTestMain(t, dir, `for _,n:=range []int{-3,4}{println(lib.Cost(n),lib.Shared(n))}`)

	const (
		branch = `if n<0 {
   _,_,_=outer{},seal{},sealedAlias{}
   _=SolelyCompiled{}.Close();_=sent{}.Close()
   println(other(n),also(n),UsedByTest(n),Mark{}.String(),Mark{}.Lookup())
   return hidden(n,nil)
 }`
		source = `package lib
import "io"
type marker interface{Mark() int}
type inner int
type outer struct{F inner}
type sealed interface{ seal() }
type seal struct{}
func(seal) seal(){}
type anotherSeal struct{}
type sealedAlias = anotherSeal
func(sealedAlias)seal(){}
type SolelyCompiled struct{}
func(SolelyCompiled) Close()error{return nil}
type sent struct{}
func(sent) Close()error{return nil}
type Mark struct{}
func(Mark) Lookup()int{return found()}
func found()int{return 5}
func(Mark) String()string{return "ok"}
func Cost(n int) int {
 if n<0{return 0}
 %s
 ch:=make(chan io.Closer,1)
 ch<-sent{}
 return other(n)
}
func hidden(n int,_ marker)int{return a(n)+Shared(n)+pinned(n)}
func a(n int)int{if n==0{return 1};return b(n-1)}
func b(n int)int{return a(n)}
func other(n int)int{return n+2}
func also(n int)int{return n+3}
func UsedByTest(n int)int{return usedBelow(n)}
func usedBelow(n int)int{return n-9}
func Shared(n int)int{return n+4}
func pinned(n int)int{return n*2}
var seen=pinned(5)
`
	)

	path := filepath.Join(dir, "lib", "lib.go")
	writeFile(t, path, fmt.Sprintf(source, branch))
	writeFile(t, filepath.Join(dir, "lib", "lib_test.go"), `package lib_test
import("testing";"fmt";"reflect";"example.com/sample/lib";"io";"unsafe")
const size=unsafe.Sizeof(io.Closer(lib.SolelyCompiled{}))
func TestCost(t *testing.T){
 if reflect.ValueOf(lib.Mark{}).MethodByName("Lookup").Call(nil)[0].Int()!=5{t.Fatal("lookup")}
 if lib.Cost(1)!=3 || fmt.Sprint(lib.Mark{})!="ok" || lib.UsedByTest(2)!=-7{t.Fatal("cost")}}
`)

	report := new(observe.Report)
	opts := Options{
		ClosedWorld:  true,
		CacheEnabled: true,
		cacheDir:     t.TempDir(),
		BranchReport: report,
	}

	issues, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) == 0 {
		t.Fatalf("no removal. issues %+v", issues)
	}

	r := report.Removals[0]

	names := func(spans []observe.Span) []string {
		var out []string
		for _, span := range spans {
			out = append(out, span.Name)
		}

		return out
	}

	got := fmt.Sprint(names(r.Unused), names(r.TestOnly), r.Lines, r.Statements.Lines)
	if got != "[marker inner outer hidden a b also] [SolelyCompiled Close Mark Lookup found String UsedByTest usedBelow] 11 4" {
		t.Fatalf("unexpected removal: %s", got)
	}

	if !slices.ContainsFunc(issues, func(i Issue) bool {
		return i.Kind == "redundant_condition" && strings.Contains(i.Message, "7 declarations")
	}) {
		t.Fatalf("missing cascade in issues: %+v", issues)
	}
	// Check the prediction against a fresh analysis after the same edit.
	writeFile(t, path, fmt.Sprintf(source, ""))

	after, err := LintRepository(t.Context(), nil, dir, opts, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Removals) != 0 || !slices.ContainsFunc(after, func(i Issue) bool {
		return strings.Contains(i.Message, `"hidden"`) && strings.Contains(i.Message, "3 functions")
	}) {
		t.Fatalf("simulation disagrees with reanalysis: %+v, %+v", report.Removals, after)
	}
}
