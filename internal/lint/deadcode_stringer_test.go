package lint

import (
	"path/filepath"
	"testing"
)

const (
	mainCallsLive = `_ = lib.Live()`
	deadStringer  = `exported method "String" is unreachable from repo entrypoints`
	stringerLib   = `package lib

import "fmt"

`
	digestType = `type Digest string

func (Digest) String() string { return "digest" }

`
	digestLib  = stringerLib + digestType
	digestPair = stringerLib + `type liveDigest string
func (liveDigest) String() string { return "live" }

type deadDigest string
func (deadDigest) String() string { return "dead" }

`
)

func requireOnlyDeadStringer(t *testing.T, entry, lib, receiver string) {
	t.Helper()

	dir := newTestModule(t)
	writeTestMain(t, dir, entry)
	writeFile(t, filepath.Join(dir, "lib", "lib.go"), lib)
	issues := lintInDir(t, dir)

	line := issueLineForMessage(t, issues, filepath.Join("lib", "lib.go"), deadStringer)
	if line != sourceLine(t, lib, "func ("+receiver+") String()") {
		t.Fatalf("only %s.String should be dead:\n%s", receiver, joinMessages(issues))
	}
}

func TestRepoDeadCodeKeepsFmtStringerMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, mainCallsLive)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), stringerLib+`type phase uint8

const phaseFetch phase = 1

func (p phase) String() string {
	return "fetch"
}

func (p phase) unusedPrivate() {}

func Live() string {
	return fmt.Sprintf("phase=%*s/%.*s", 8, phaseFetch, 3, phaseFetch)
}
`)

	requireDeadCode(t, tmp, []string{deadStringer}, []string{
		`private method "unusedPrivate" is never used by production code`,
	})
}

func TestRepoDeadCodeDoesNotKeepUnusedFmtStringers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, entry, lib, receiver string }{
		{"NonStringVerbs", `_ = lib.Live("x")`, stringerLib + `type digest uint8
type report struct{ Value digest }
type failure struct{ Value digest }
type message struct{ Value digest }

func (digest) String() string {
	return "digest"
}

func (failure) Error() string { return "failed" }
func (message) Format(fmt.State, rune) {}

func Live(value any) string {
	nested := []any{&report{1}}
	label := fmt.Sprintf("%d %v", []any{digest(6), value}...)
	return fmt.Sprintf("%v %v %v %v %v %x", label, fmt.Sprint([]any{nested}...),
		failure{2}, message{3}, struct{ hidden digest }{4}, []digest{5})
}
`, "digest"},
		{"DefaultOverwrite", mainCallsLive, digestLib + `func Live() string {
	var value any = Digest("x")
	switch {
	default:
		value = nil
	}

	return fmt.Sprint(value)
}
`, "Digest"},
		{"TupleSibling", mainCallsLive, digestPair + `func pair() (liveDigest, deadDigest) {
	return "live", "dead"
}

func Live() string {
	var live any
	var dead any
	live, dead = pair()
	_ = dead

	return fmt.Sprint(live)
}
`, "deadDigest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireOnlyDeadStringer(t, tc.entry, tc.lib, tc.receiver)
		})
	}
}

func TestRepoDeadCodeKeepsFmtStringerThroughAny(t *testing.T) {
	t.Parallel()

	const (
		passDigest = `_ = lib.Live(lib.Digest("x"))`
		logValue   = digestLib + `func Log(value any) string { return fmt.Sprint(value) }
`
		logSlice = digestLib + `func Log(values ...any) string { return fmt.Sprint(values...) }
`
	)

	for _, tc := range []struct{ name, entry, lib string }{
		{"Argument", passDigest, digestLib + `func Live(value any) string { return fmt.Sprintf("%v", value) }`},
		{"ForwardedArgument", passDigest, logValue + `func Live(value any) string { return Log(value) }`},
		{"Variadic", `_ = lib.Log(lib.Digest("x"))`, logSlice},
		{"Conversion", mainCallsLive, digestLib + `func Live() string { return fmt.Sprint(any(Digest("x"))) }`},
		{"AssignedStruct", mainCallsLive, stringerLib + `type Digest struct{ value string }
func (d Digest) String() string { return d.value }
func Live() string {
	raw := struct{ value string }{"x"}
	var digest Digest = raw
	var value any = digest
	return fmt.Sprint(value)
}`},
		{"SliceArgument", passDigest, digestLib + `func Live(value any) string {
	values := []any{value}
	return fmt.Sprint(values...)
}`},
		{"AppendedArgument", passDigest, digestLib + `func Live(value any) string {
	values := []any{}
	values = append(values, value)
	return fmt.Sprint(values...)
}`},
		{"Slice", mainCallsLive, digestLib + `func Live() string {
	values := []any{Digest("x")}
	return fmt.Sprint(values...)
}`},
		{"KeyedSlice", mainCallsLive, digestLib + `func Live() string {
	values := []any{0: Digest("x")}
	return fmt.Sprint(values...)
}`},
		{"Conditional", `_ = lib.Log(lib.Digest("x"), false)`, digestLib + `func Log(value any, drop bool) string {
	forwarded := value
	if drop { forwarded = nil }
	return fmt.Sprint(forwarded)
}`},
		{"LocalToWrapper", mainCallsLive, logValue + `func Live() string {
	var value any = Digest("x")
	return Log(value)
}`},
		{"SliceToWrapper", mainCallsLive, logSlice + `func Live() string {
	values := []any{Digest("x")}
	return Log(values...)
}`},
		{"KeyedSliceToWrapper", mainCallsLive, logSlice + `func Live() string {
	values := []any{0: Digest("x")}
	return Log(values...)
}`},
		{"NonVariadicWrapper", mainCallsLive, digestLib + `func Log(values []any) string { return fmt.Sprint(values...) }
func Live() string { return Log([]any{Digest("x")}) }`},
		{"Switch", `_ = lib.Live(1)`, digestLib + `func Live(mode int) string {
	var value any
	switch mode {
	case 1: value = Digest("x")
	default: value = nil
	}
	return fmt.Sprint(value)
}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeTestMain(t, tmp, tc.entry)
			writeFile(t, filepath.Join(tmp, "lib", "lib.go"), tc.lib)
			requireDeadCode(t, tmp, []string{deadStringer}, nil)
		})
	}
}

func TestRepoDeadCodeKeepsFmtStringerThroughTupleForwarder(t *testing.T) {
	t.Parallel()

	lib := digestLib + `type Unprinted int
func (Unprinted) String() string { return "unused" }
type Status int
func (Status) String() string { return "ok" }
type Source string
func (Source) String() string { return "source" }

func label(n, status any) string { return fmt.Sprintf("%%v %d %v", []any{n, status}...) }

func unpack[T any](value T) (T, bool) {
	return value, true
}

func afterStatus[T any](value T) (int, T) {
	return 200, value
}

func Live[T any](value T) string {
	next, _ := unpack(value)
	status, result := afterStatus(next)

	return fmt.Sprint(result, label(Unprinted(status), Status(status)), []fmt.Stringer{Source("id")})
}
`
	requireOnlyDeadStringer(t, `println(lib.Live(lib.Digest("x")))`, lib, "Unprinted")
}

func TestRepoDeadCodeKeepsFmtStringerThroughRange(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, mainCallsLive)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), digestLib+`type Label struct{}
func (Label) String() string { return "label" }

type Status int
func (Status) String() string { return "status" }

type Header []any
func (Header) String() string { return "header" }
func lookup() (Header, bool) { return nil, false }

type detail struct{ ByName map[string][]Status }
type Report struct {
	detail
	Children []Report
}

func labels(values ...any) string {
	var out string
	for _, v := range values { out += fmt.Sprintf("%v", v) }
	return out
}

func Live() string {
	var out string
	for _, value := range []any{Digest("x")} {
		out = fmt.Sprint(value)
	}

	var tag Label
	for _, tag = range append([]struct{}(nil), struct{}{}) {
		out += labels("tag", tag)
	}

	report := &Report{detail: detail{ByName: map[string][]Status{"done": {1}}}}
	header, _ := lookup()
	args := []any{out, report, header}
	return fmt.Sprint(args...)
}
`)

	requireDeadCode(t, tmp, []string{deadStringer, `field "Report.Children" is unreachable`}, nil)
}
