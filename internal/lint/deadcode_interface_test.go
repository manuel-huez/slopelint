package lint

import (
	"path/filepath"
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
