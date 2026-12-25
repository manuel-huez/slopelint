package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

// Since Go 1.27 a struct literal can name promoted fields, so it can hold
// more elements than the struct has fields.
func TestAcceptsPromotedFieldsInStructLiterals(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "go.mod"), "module example.com/sample\n\ngo 1.27\n")
	writeTestMain(t, tmp, `println(lib.Run("a", 2), lib.Run("b", 3))`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type sink interface{ Put(string) int }
type loud struct{}

func (loud) Put(s string) int { return len(s) }

type inner struct {
	name string
	size int
	out  sink
}
type outer struct {
	inner
	id int
}

func build(name string, n int) outer {
	return outer{name: name, size: n, out: loud{}, id: n + 1}
}
func area(o outer) int { return o.size * o.id }
func Run(name string, n int) int {
	o := build(name, n)
	return area(outer{name: name, size: n, out: loud{}, id: 7}) + o.out.Put(o.name) + o.id
}
`)

	issues := lintInDirWithOptions(t, tmp, Options{ClosedWorld: true})
	if hasIssueKind(issues, "dead_code") || strings.Contains(joinMessages(issues), "never set") {
		t.Fatalf("promoted field reported as unused:\n%s", joinMessages(issues))
	}
}
