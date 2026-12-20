package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoDeadCodeKeepsGenericSliceHooksThroughLocalDecoder(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	_, _ = lib.LoadLegs("[]")
	_, _ = lib.LoadEvidence("[]")`)

	const lib = `package lib

import (
	"bytes"
	"encoding/json"
)

type Leg struct{}
type Evidence struct{}
type Unused struct{}

func (*Leg) UnmarshalJSON([]byte) error { return nil }
func (*Evidence) UnmarshalJSON([]byte) error { return nil }
func (*Unused) UnmarshalJSON([]byte) error { return nil }

func LoadLegs(s string) ([]Leg, error) { return sharedDecode[Leg, Unused](s) }
func LoadEvidence(s string) ([]Evidence, error) { return sharedDecode[Evidence, Unused](s) }

func sharedDecode[T, U any](s string) ([]T, error) {
	var xs []T
	if err := decodeStrictJSON([]byte(s), &xs); err != nil {
		return nil, err
	}

	ignore(func() error {
		var unused []U
		return decodeStrictJSON([]byte(s), &unused)
	})
	return xs, nil
}

func ignore(func() error) {}

func decodeStrictJSON(body []byte, out any) error {
	return json.NewDecoder(bytes.NewReader(body)).Decode(out)
}
`
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), lib)

	issues := lintInDir(t, tmp)

	line := issueLineForMessage(t, issues, "lib.go", wantMethodUnmarshalJSON)
	if line != sourceLine(t, lib, "func (*Unused) UnmarshalJSON") {
		t.Fatalf("expected only the unused callback's hook to be dead, got line %d", line)
	}
}

func TestRepoDeadCodeKeepsCyclicLocalWrapperFields(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	_, _ = lib.Save()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import "encoding/json"

type Payload struct {
	Name string `+"`json:\"name\"`"+`
}

type dummy struct {
	Other string `+"`json:\"other\"`"+`
}

var warm = func() any {
	_, _ = encodeA(dummy{})
	return nil
}()

func encodeA(value any) ([]byte, error) {
	_, _ = encodeB(value)
	return json.Marshal(value)
}

func encodeB(value any) ([]byte, error) {
	return encodeA(value)
}

func Save() ([]byte, error) {
	return encodeB(Payload{})
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, wantFieldPayloadName) {
		t.Fatalf("cyclic local wrapper field reported dead, got:\n%s", joined)
	}
}
