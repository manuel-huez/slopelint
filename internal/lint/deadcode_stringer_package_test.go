package lint

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoDeadCodeKeepsFmtStringerThroughPackageAny(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, entry, model, setter string }{
		{"Forwarded", mainCallsLive, `var Value any = Wrapped
var Wrapped any = Digest("x")`, ""},
		{"Init", mainCallsLive, `var Value any
func init() { Value = Digest("x") }`, ""},
		{"CrossPackageMutator", `lib.Set(); _ = lib.Live()`, "var Value any",
			`func Set() { model.Value = model.Digest("x") }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeTestMain(t, tmp, tc.entry)
			writeFile(
				t,
				filepath.Join(tmp, "model", "model.go"),
				"package model\n\n"+digestType+tc.model,
			)
			writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import (
	"fmt"
	"example.com/sample/model"
)

func Live() string { return fmt.Sprint(model.Value) }
`+tc.setter)
			requireDeadCode(t, tmp, []string{`method "String"`}, nil)
		})
	}
}

func TestRepoDeadCodeKeepsFmtStringerFromLivePackageMutator(t *testing.T) {
	t.Parallel()

	lib := digestLib + `type Alternate string

func (Alternate) String() string { return "alternate" }

type List []any
func (List) String() string { return "list" }

type Assigned []any
func (Assigned) String() string { return "assigned" }

type Erased string
func (Erased) String() string { return "erased" }

var Value any = Digest("x")
var stale any = []any{Erased("z")}

func Set() {
	Value = []any{Alternate("y")}
}

func Live(reset bool) string {
	if reset { Value = 1 }
	value := Value
	stale = 1
	var list any = List{1}
	var assigned Assigned = []any{2}
	return fmt.Sprint(value, list, assigned, stale)
}
`
	requireOnlyDeadStringer(t, `println(lib.Live(false))
	lib.Set()
	println(lib.Live(false))
	println(lib.Live(true))`, lib, "Erased")
}

func TestRepoDeadCodeDoesNotKeepFmtStringerFromDeadPackageMutator(t *testing.T) {
	t.Parallel()

	lib := digestPair + `var Value any = liveDigest("x")

func deadSet() {
	Value = deadDigest("x")
}

func Live() string {
	_ = deadDigest("")
	return fmt.Sprint(Value)
}
`
	requireOnlyDeadStringer(t, mainCallsLive, lib, "deadDigest")
}

func TestRepoDeadCodeDoesNotKeepFmtStringerFromDeadAnyCaller(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, mainCallsLive)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), digestPair+`func Log(value any) string {
	return fmt.Sprint(value)
}

func Live() string {
	return Log(liveDigest("x"))
}

func dead() string {
	return Log(deadDigest("x"))
}
`)

	requireDeadCode(t, tmp, []string{deadStringer}, []string{
		`private function "dead" is never used by production code. This group contains 2 functions`,
	})
}

func TestRepoDeadCodeKeepsFmtStringersWithSamePackageQualifiedName(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, mainCallsLive)

	for _, name := range []string{"a", "b"} {
		writeFile(t, filepath.Join(tmp, name, "model", "model.go"), fmt.Sprintf(`package model
type Digest string
func (Digest) String() string { return %[1]q }
func New() Digest { return Digest(%[1]q) }
`, name))
	}

	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import (
	"fmt"

	firstmodel "example.com/sample/a/model"
	secondmodel "example.com/sample/b/model"
)

func Live() string {
	values := []any{firstmodel.New(), secondmodel.New()}

	return fmt.Sprint(values...)
}
`)

	requireDeadCode(t, tmp, []string{`method "String"`}, nil)
}

func TestRepoDeadCodeTracksFmtStringerAssignments(t *testing.T) {
	t.Parallel()

	const receivers = stringerLib + `type A string
func (A) String() string { return "a" }

type B string
func (B) String() string { return "b" }

`

	for _, tc := range []struct{ name, source string }{
		{"SeparateFields", `type Box struct {
	Value any
}

func Live() string {
	var first Box
	var second Box

	first.Value = A("x")
	second.Value = B("x")

	return fmt.Sprint(first.Value)
}`},
		{"ParallelAssignment", `func Live() string {
	var left any = A("x")
	var right any = B("x")

	left, right = right, left

	return fmt.Sprint(right)
}`},
		{"ForwardedParallelAssignment", `func Log(left any, right any) string {
	left, right = right, left

	return fmt.Sprint(right)
}

func Live() string {
	return Log(A("x"), B("x"))
}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireOnlyDeadStringer(t, mainCallsLive, receivers+tc.source, "B")
		})
	}
}

func sourceLine(t *testing.T, source string, needle string) int {
	t.Helper()

	index := strings.Index(source, needle)
	if index < 0 {
		t.Fatalf("source missing %q", needle)
	}

	return strings.Count(source[:index], "\n") + 1
}

func issueLineForMessage(
	t *testing.T,
	issues []Issue,
	pathSuffix string,
	message string,
) int {
	t.Helper()

	lines := make([]int, 0, 1)

	for _, issue := range issues {
		if !strings.Contains(issue.Message, message) {
			continue
		}

		position := issue.fset.Position(issue.Pos)
		if strings.HasSuffix(position.Filename, pathSuffix) {
			lines = append(lines, position.Line)
		}
	}

	if len(lines) != 1 {
		t.Fatalf(
			"expected one %q issue in %s, got lines %v:\n%s",
			message,
			pathSuffix,
			lines,
			joinMessages(issues),
		)
	}

	return lines[0]
}
