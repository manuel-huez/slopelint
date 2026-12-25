package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

const (
	oversizedOwnerFixtureLines = 1000
)

func TestDetectsDuplicateValidationLadder(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type req struct {
	name string
	kind string
	size int
}

func create(value req) error {
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	return nil
}

func update(value req) error {
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	return nil
}

var errBad error
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`function "update" has same supported behavior as "create" (effects: reads)`,
	) {
		t.Fatalf("expected behavior clone finding, got:\n%s", joined)
	}

	if !hasIssueKind(issues, "behavior_clone") {
		t.Fatalf("expected behavior_clone kind, got %#v", issues)
	}
}

func TestDetectsOptionsOverkill(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type config struct { name string }
type option func(*config)

func withName(name string) option {
	return func(cfg *config) { cfg.name = name }
}

func newThing(opts ...option) int {
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}
	return len(cfg.name)
}

func run() int {
	return newThing(withName("x"))
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`private API "newThing" uses functional options for 1 production uses`,
	) {
		t.Fatalf("expected options-overkill finding, got:\n%s", joined)
	}
}

func TestSkipsNamedLargeTableTest(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		name string
		input string
		want string
	}{
		{name: "a", input: "a", want: "a"},
		{name: "b", input: "b", want: "b"},
		{name: "c", input: "c", want: "c"},
		{name: "d", input: "d", want: "d"},
		{name: "e", input: "e", want: "e"},
		{name: "f", input: "f", want: "f"},
		{name: "g", input: "g", want: "g"},
		{name: "h", input: "h", want: "h"},
		{name: "i", input: "i", want: "i"},
		{name: "j", input: "j", want: "j"},
		{name: "k", input: "k", want: "k"},
	}
	_ = cases
}
`)

	issues := lintInDir(t, tmp)
	if hasIssueKind(issues, "table_test_grouping") {
		t.Fatalf("unexpected table-test-grouping finding, got:\n%s", joinMessages(issues))
	}
}

func TestDetectsUnnamedLargeTableTest(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		input string
		want string
	}{
		{input: "a", want: "a"},
		{input: "b", want: "b"},
		{input: "c", want: "c"},
		{input: "d", want: "d"},
		{input: "e", want: "e"},
		{input: "f", want: "f"},
		{input: "g", want: "g"},
		{input: "h", want: "h"},
		{input: "i", want: "i"},
		{input: "j", want: "j"},
		{input: "k", want: "k"},
	}
	_ = cases
}

func fixtures() []string {
	var out []string

	for _, row := range []struct{ symbol, ticker string }{
		{"A", "a"}, {"B", "b"}, {"C", "c"}, {"D", "d"}, {"E", "e"}, {"F", "f"},
		{"G", "g"}, {"H", "h"}, {"I", "i"}, {"J", "j"}, {"K", "k"}, {"L", "l"},
	} {
		out = append(out, row.symbol+row.ticker)
	}

	return out
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`table test has 11 cases without name/desc field`,
	) {
		t.Fatalf("expected table-test-grouping finding, got:\n%s", joined)
	}

	if !hasIssueKind(issues, "table_test_grouping") {
		t.Fatalf("expected table_test_grouping kind, got %#v", issues)
	}

	if strings.Contains(joined, "table test has 12 cases") {
		t.Fatalf("unexpected table_test_grouping finding for a fixture helper, got:\n%s", joined)
	}
}

func TestSkipsOptionsOverkillWhenPrefixIsNotConstructorWord(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type config struct { name string }
type option func(*config)

func withName(name string) option {
	return func(cfg *config) { cfg.name = name }
}

func newsThing(opts ...option) int {
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}
	return len(cfg.name)
}

func run() int {
	return newsThing(withName("x"))
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, `private API "newsThing" uses functional options`) {
		t.Fatalf(
			"non-constructor prefix should not trigger options-overkill finding, got:\n%s",
			joined,
		)
	}
}

func TestDetectsRepeatedTestFixtureContent(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func writeFile(*testing.T, string, string) {}

func TestOne(t *testing.T) { writeFile(t, "go.mod", "module example.com/repeated\n\ngo 1.22\n") }
func TestTwo(t *testing.T) { writeFile(t, "go.mod", "module example.com/repeated\n\ngo 1.22\n") }
func TestThree(t *testing.T) { writeFile(t, "go.mod", "module example.com/repeated\n\ngo 1.22\n") }
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `test fixture content is repeated 3 times`) {
		t.Fatalf("expected repeated-test-fixture finding, got:\n%s", joined)
	}
}

func TestDetectsPanicAfterTestingFatal(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func mustValue(t *testing.T) *int {
	t.Helper()
	t.Fatalf("missing value")
	panic("unreachable")
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, "panic after testing fatal call is unreachable test ceremony") {
		t.Fatalf("expected test-fatal-panic finding, got:\n%s", joined)
	}
}
