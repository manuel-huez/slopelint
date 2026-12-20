package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

const wantUnusedPrivateMethod = `private method "unusedPrivate" is never used by production code`

func TestDetectsDeadPrivateDecls(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

const unusedLimit = 3

type unusedState struct {
	Name string
}

var unusedName = "x"

func unusedHelper() {
	println(unusedLimit, unusedName)
	_ = unusedState{}
}

func Live() {}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	want := `private function "unusedHelper" is never used by production code`
	if !strings.Contains(joined, want) {
		t.Fatalf("expected dead-code subgraph root finding %q, got:\n%s", want, joined)
	}

	for _, cascade := range []string{"unusedLimit", "unusedState", "unusedName"} {
		if strings.Contains(joined, cascade) {
			t.Fatalf("unexpected dead-code subgraph cascade %q, got:\n%s", cascade, joined)
		}
	}

	if !hasIssueKind(issues, "dead_code") {
		t.Fatalf("expected dead_code kind, got %#v", issues)
	}
}

func TestDeadPrivateDeclsFollowProductionRoots(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

const liveLimit = 3

type liveState struct {
	Name string
}

var liveName = "x"

func liveHelper() liveState {
	println(liveLimit, liveName)
	return liveState{}
}

func Live() {
	liveHelper()
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, `is never used by production code`) {
		t.Fatalf("unexpected dead-code finding for rooted declarations, got:\n%s", joined)
	}
}

func TestDeadPrivateDeclsIgnoreTestOnlyUses(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func helperOnlyUsedByTest() {}
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func TestHelper(t *testing.T) {
	helperOnlyUsedByTest()
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`private function "helperOnlyUsedByTest" is never used by production code`,
	) {
		t.Fatalf("expected test-only use to remain dead production code, got:\n%s", joined)
	}
}

func TestRepoDeadCodeReportsInternalTestOnlySubgraphRoot(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type testOnlyState struct {
	value int
}

func testOnlyEntry() int {
	return testOnlyLeaf(testOnlyState{value: 1})
}

func testOnlyLeaf(state testOnlyState) int {
	return shared(state.value)
}

func shared(n int) int { return n }
func otherRoot() int { return shared(2) }

type plan struct { reads []int; enabled bool; ids [2]int }

func cost(p plan) int {
	if len(p.reads) == 0 { return 0 }
	return price(p.reads[0]) + fee()
}

func price(n int) int { return n * 2 }
func fee() int { return 1 }

func Live() { println(cost(plan{}), auditCost(), fee()); inspect(plan{}, false) }

func inspect(p plan,debug bool) {
    if p.enabled || debug {
        println("debug or enabled")
        println(p.ids[0])
        println(p.reads)
    }
    if p.enabled { println("enabled") }
    if debug && p.enabled {
        println("enabled debug")
        println(p.ids[1])
    }
    if len(p.ids)>0 { println(p.ids[0]) }
    type plan struct{enabled bool}
    var unrelated plan=struct{enabled bool}{true}
    if unrelated.enabled {
        println("unrelated")
        println("local")
        println("type")
    }
    if debug { goto report }
    if !p.enabled { return }
    println("enabled only")
report:
    println("debug or enabled")
}

func auditedPlan() plan {
	println("audit")
	return plan{}
}

func auditCost() int {
	if len(auditedPlan().reads) == 0 { return 0 }
	return fee()
}
`)
	writeFile(t, filepath.Join(tmp, "lib", "lib_test.go"), `package lib

import "testing"

func TestCost(t *testing.T) {
	t.Parallel()
	p := plan{reads: []int{1},enabled:true,ids:[2]int{1,2}}
    inspect(p,true)
	if price(p.reads[0]) != 2 { t.Fatal("wrong price") }
}

func TestTestOnlyEntry(t *testing.T) {
	if got := testOnlyEntry(); got != 1 {
		t.Fatalf("testOnlyEntry() = %d, want 1", got)
	}
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`private function "testOnlyEntry" is never used by production code`,
	) {
		t.Fatalf("expected internal-test-only subgraph root finding, got:\n%s", joined)
	}

	if !strings.Contains(
		joined,
		"2 functions or methods spanning 6 lines. Test code references testOnlyEntry in TestTestOnlyEntry",
	) {
		t.Fatalf("chain should exclude the helper shared with otherRoot:\n%s", joined)
	}

	if !strings.Contains(
		joined,
		"branch body at lib.go:38-39 cannot run if the field is always zero in production",
	) {
		t.Fatalf("missed the enabled guard:\n%s", joined)
	}

	_, reads, _ := strings.Cut(joined, `field "plan.reads"`)

	reads, _, _ = strings.Cut(reads, "\n")
	for _, want := range []string{
		"code at lib.go:22 cannot run if the field is always zero in production",
		"Test assignments in TestCost",
		"review 2 source lines",
		`3 including test dependencies such as "price"`,
	} {
		if !strings.Contains(reads, want) {
			t.Fatalf("missing conditional cost group without shared fee %q:\n%s", want, joined)
		}
	}

	for _, cascade := range []string{
		"branch body at lib.go:41",
		`private type "testOnlyState"`,
		`private field "testOnlyState.value"`,
		`private function "testOnlyLeaf"`,
	} {
		if strings.Contains(joined, cascade) {
			t.Fatalf("unexpected internal-test-only subgraph cascade %q, got:\n%s", cascade, joined)
		}
	}
}

func TestRepoDeadCodeReportsExternalTestOnlySubgraphRoot(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

func TestOnlyEntry() int {
	return testOnlyLeaf()
}

func testOnlyLeaf() int {
	return 1
}

func Live() {}
`)
	writeFile(t, filepath.Join(tmp, "lib", "lib_test.go"), `package lib_test

import (
	"testing"

	"example.com/sample/lib"
)

func TestTestOnlyEntry(t *testing.T) {
	if got := lib.TestOnlyEntry(); got != 1 {
		t.Fatalf("TestOnlyEntry() = %d, want 1", got)
	}
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`exported function "TestOnlyEntry" is unreachable from repo entrypoints`,
	) {
		t.Fatalf("expected external-test-only subgraph root finding, got:\n%s", joined)
	}

	if !strings.Contains(joined, "Test code references TestOnlyEntry in TestTestOnlyEntry") {
		t.Fatalf("missing external test reference:\n%s", joined)
	}

	if strings.Contains(joined, `private function "testOnlyLeaf"`) {
		t.Fatalf("unexpected external-test-only subgraph cascade, got:\n%s", joined)
	}
}

func TestRepoDeadCodeReportsActiveBuildTaggedTestOnlySubgraphRoot(t *testing.T) {
	t.Setenv("GOFLAGS", "-tags=deadcode_fixture")

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

func Live() {}
`)
	writeFile(t, filepath.Join(tmp, "lib", "tagged.go"), `//go:build deadcode_fixture

package lib

func taggedTestOnlyEntry() int {
	return taggedTestOnlyLeaf()
}

func taggedTestOnlyLeaf() int {
	return 1
}
`)
	writeFile(t, filepath.Join(tmp, "lib", "tagged_test.go"), `//go:build deadcode_fixture

package lib

import "testing"

func TestTaggedTestOnlyEntry(t *testing.T) {
	if got := taggedTestOnlyEntry(); got != 1 {
		t.Fatalf("taggedTestOnlyEntry() = %d, want 1", got)
	}
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`private function "taggedTestOnlyEntry" is never used by production code`,
	) {
		t.Fatalf("expected active tagged test-only subgraph root finding, got:\n%s", joined)
	}

	if strings.Contains(joined, `private function "taggedTestOnlyLeaf"`) {
		t.Fatalf("unexpected active tagged test-only subgraph cascade, got:\n%s", joined)
	}
}

func TestDeadPrivateDeclsSkipSideEffectVarInitializers(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

var unusedValue = build()

func build() string {
	return "x"
}

func Live() {}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, `private var "unusedValue" is never used`) {
		t.Fatalf("unexpected dead-code finding for side-effect var initializer, got:\n%s", joined)
	}

	if strings.Contains(joined, `private function "build" is never used`) {
		t.Fatalf("initializer call should root build, got:\n%s", joined)
	}
}

func TestDeadPrivateDeclsIgnoreLocalShadows(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

var unusedValue = "pkg"

func Live() {
	unusedValue := "local"
	println(unusedValue)
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`private var "unusedValue" is never used by production code`,
	) {
		t.Fatalf("expected package var shadowed by local var to stay dead, got:\n%s", joined)
	}
}

func TestRepoDeadCodeFollowsMainEntrypoint(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

func Live() {
	usedPrivate()
}

func UnusedExported() {
	deadPrivate()
}

func usedPrivate() {}

func deadPrivate() {}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	want := `exported function "UnusedExported" is unreachable from repo entrypoints`
	if !strings.Contains(joined, want) {
		t.Fatalf("expected repo dead-code subgraph root finding %q, got:\n%s", want, joined)
	}

	if strings.Contains(joined, `private function "deadPrivate"`) {
		t.Fatalf("unexpected repo dead-code subgraph cascade, got:\n%s", joined)
	}

	if strings.Contains(joined, `private function "usedPrivate" is never used`) {
		t.Fatalf("live private function reported dead, got:\n%s", joined)
	}
}

func TestDeadCodeSkipsGeneratedDeclsAndKeepsTheirUses(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

func Live() {}

func handHelper() {}

func HandExported() {}

func deadPrivate() {}
`)
	writeFile(
		t,
		filepath.Join(tmp, "lib", "lib_easyjson.go"),
		`// Code generated by easyjson for marshaling/unmarshaling. DO NOT EDIT.

package lib

func easyjsonDecodeLib() {
	handHelper()
}

func EasyjsonExported() {
	HandExported()
}
`,
	)

	joined := joinMessages(lintInDir(t, tmp))

	for _, name := range []string{"easyjsonDecodeLib", "EasyjsonExported", "handHelper", "HandExported"} {
		if strings.Contains(joined, `"`+name+`"`) {
			t.Fatalf("generated decl or its use %q reported, got:\n%s", name, joined)
		}
	}

	want := `private function "deadPrivate" is never used by production code`
	if !strings.Contains(joined, want) {
		t.Fatalf("expected hand-written finding %q, got:\n%s", want, joined)
	}
}

func TestRepoDeadCodeDetectsUnusedMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type Service struct{}

func Live() {
	Service{}.used()
}

func (Service) used() {}

func (Service) UnusedExported() {}

func (Service) unusedPrivate() {}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, want := range []string{
		`exported method "UnusedExported" is unreachable from repo entrypoints`,
		wantUnusedPrivateMethod,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected method dead-code finding %q, got:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, `private method "used" is never used`) {
		t.Fatalf("live method reported dead, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsInterfaceMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Facts()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import "io"

type posted struct{}
func(posted) Close()error{return nil}
type mapped struct{}
func(mapped) Close()error{return nil}
type indexed struct{}
func(indexed) Close()error{return nil}
type compared struct{}
func(compared) Close()error{return nil}
type selected struct{}
func(selected) Close()error{return nil}

func post[C ~chan io.Closer|~chan<- io.Closer](ch C){ch<-posted{}}

type Fact interface {
	AFact()
}

type callSummaryFact struct{}

func (*callSummaryFact) AFact() {}

func (*callSummaryFact) unusedPrivate() {}

func Facts() []Fact {
 post(make(chan io.Closer,1))
 seen:=map[io.Closer]int{mapped{}:1}
 _=seen[indexed{}]
 var item io.Closer
 _=item==compared{}
 switch item{case selected{}:}
	return []Fact{new(callSummaryFact)}
}
`)

	requireDeadCode(t, tmp, []string{
		`method "AFact"`, `method "Close"`,
	}, []string{
		wantUnusedPrivateMethod,
	})
}

func TestRepoDeadCodeKeepsStructFieldInterfaceMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	_ = lib.Response()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import (
	"io"
	"net/http"
)

type body struct{}

func (*body) Read([]byte) (int, error) { return 0, io.EOF }
func (*body) Close() error { return nil }
func (*body) unusedPrivate() {}

func Response() *http.Response {
	return &http.Response{Body: &body{}}
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, unexpected := range []string{
		`method "Read"`,
		`method "Close"`,
	} {
		if strings.Contains(joined, unexpected) {
			t.Fatalf("interface method reported dead for %q, got:\n%s", unexpected, joined)
		}
	}

	if !strings.Contains(
		joined,
		wantUnusedPrivateMethod,
	) {
		t.Fatalf("expected unused private method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsGenericConstraintMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type rowMarker interface {
	markRow()
}

type row struct{}

func (row) markRow() {}
func (row) unusedPrivate() {}

func emit[T rowMarker](value T) {}

func Live() {
	emit(row{})
}
`)

	requireDeadCode(t, tmp, []string{
		`method "markRow"`,
	}, []string{
		wantUnusedPrivateMethod,
	})
}

func TestRepoDeadCodeKeepsCrossPackageGenericConstraintMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "cmd", "app", "main.go"), `package main

import "example.com/sample/source"

func main() {
	source.Live()
}
`)
	writeFile(t, filepath.Join(tmp, "contract", "contract.go"), `package contract

type Row interface {
	processRow()
}

type DailyBar struct{}

func (DailyBar) processRow() {}
func (DailyBar) unusedPrivate() {}
`)
	writeFile(t, filepath.Join(tmp, "source", "source.go"), `package source

import "example.com/sample/contract"

func emit[T contract.Row](value T) {}

func Live() {
	emit(contract.DailyBar{})
}
`)

	requireDeadCode(t, tmp, []string{
		`method "processRow"`,
	}, []string{
		wantUnusedPrivateMethod,
	})
}

func TestDeadCodeKeepsPrivateMarkerMethodsWithoutLocalUse(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "contract", "contract.go"), `package contract

type ProcessRow interface {
	processRow()
}

type DailyBar struct{}

func (DailyBar) processRow() {}
func (DailyBar) unusedPrivate() {}
`)

	requireDeadCode(t, tmp, []string{
		`method "processRow"`,
	}, []string{
		wantUnusedPrivateMethod,
	})
}

func TestDeadCodeKeepsPrivateMarkerMethodsOnSealedInterfaces(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "contract", "contract.go"), `package contract

type NamedRow interface {
	Name() string
}

type ProcessRow interface {
	NamedRow
	processRow()
	Shard() string
}

type DailyBar struct{}

func (DailyBar) Name() string { return "daily" }
func (DailyBar) Shard() string { return "default" }
func (DailyBar) processRow() {}
func (DailyBar) unusedPrivate() {}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if strings.Contains(joined, `method "processRow"`) {
		t.Fatalf("sealed interface marker method reported dead, got:\n%s", joined)
	}

	if !strings.Contains(
		joined,
		wantUnusedPrivateMethod,
	) {
		t.Fatalf("expected unused private method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsErrorProtocolMethods(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

import "errors"

var errSentinel = errors.New("sentinel")

type wrappedError struct {
	err error
}

func (err wrappedError) Error() string {
	return err.err.Error()
}

func (err wrappedError) Unwrap() error {
	return err.err
}

func (err wrappedError) Is(target error) bool {
	return target == errSentinel
}

func (err wrappedError) As(target any) bool {
	return false
}

func (err wrappedError) unusedPrivate() {}

func Live() {
	err := wrappedError{err: errSentinel}
	_ = errors.Is(err, errSentinel)

	var target wrappedError
	_ = errors.As(err, &target)
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	for _, unexpected := range []string{
		`method "Unwrap"`,
		`method "Is"`,
		`method "As"`,
	} {
		if strings.Contains(joined, unexpected) {
			t.Fatalf("error protocol method reported dead for %q, got:\n%s", unexpected, joined)
		}
	}

	if !strings.Contains(
		joined,
		wantUnusedPrivateMethod,
	) {
		t.Fatalf("expected unused private method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeReportsErrorProtocolNamesOnNonErrors(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(t, tmp, `	lib.Live()`)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type matcher struct{}

func (matcher) Is(target error) bool {
	return false
}

func Live() {
	_ = matcher{}
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`exported method "Is" is unreachable from repo entrypoints`,
	) {
		t.Fatalf("expected non-error Is method finding, got:\n%s", joined)
	}
}

func TestRepoDeadCodeKeepsMethodsCalledThroughTypeParamConstraint(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeTestMain(
		t,
		tmp,
		`	_ = lib.Dedup([]string{"a", "a"}, func(v string) string { return v })`,
	)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type deduper[D, K any] interface {
	*D
	contains(key K) bool
	record(key K) bool
}

type stringDeduper struct {
	seen map[string]struct{}
}

func (d *stringDeduper) contains(key string) bool {
	_, ok := d.seen[key]

	return ok
}

func (d *stringDeduper) record(key string) bool {
	if d.seen == nil {
		d.seen = make(map[string]struct{})
	}

	if _, ok := d.seen[key]; ok {
		return false
	}

	d.seen[key] = struct{}{}

	return true
}

func (d *stringDeduper) unusedPrivate() int {
	return len(d.seen)
}

func dedupWith[T, K, D any, PD deduper[D, K]](rows []T, key func(T) K) []T {
	var seen D

	var out []T

	for _, row := range rows {
		if PD(&seen).contains(key(row)) || !PD(&seen).record(key(row)) {
			continue
		}

		out = append(out, row)
	}

	return out
}

func Dedup(rows []string, key func(string) string) []string {
	return dedupWith[string, string, stringDeduper](rows, key)
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, method := range []string{`"contains"`, `"record"`} {
		if strings.Contains(joined, method) {
			t.Fatalf(
				"method %s called through a type parameter constraint reported dead:\n%s",
				method,
				joined,
			)
		}
	}

	if !strings.Contains(joined, wantUnusedPrivateMethod) {
		t.Fatalf("expected the method outside the constraint reported dead, got:\n%s", joined)
	}
}

// Checked alone, as go vet does, a package cannot see the callers in other
// packages that instantiate its exported generic function.
func TestPackageDeadCodeKeepsMethodsAnExportedConstraintNeeds(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "lib", "lib.go"), `package lib

type deduper[D, K any] interface {
	*D
	contains(key K) bool
}

type StringDeduper struct {
	seen map[string]struct{}
}

func (d *StringDeduper) contains(key string) bool {
	_, ok := d.seen[key]

	return ok
}

func (d *StringDeduper) unusedPrivate() int {
	return len(d.seen)
}

func Dedup[K, D any, PD deduper[D, K]](seen PD, keys []K) int {
	count := 0

	for _, key := range keys {
		if !seen.contains(key) {
			count++
		}
	}

	return count
}
`)

	joined := joinMessages(lintLoadedPackages(loadPackagesForTest(t, tmp), Options{MaxStates: 32}))
	if strings.Contains(joined, `"contains"`) {
		t.Fatalf("method an exported generic constraint needs reported dead:\n%s", joined)
	}

	if !strings.Contains(joined, wantUnusedPrivateMethod) {
		t.Fatalf("expected the method outside the constraint reported dead, got:\n%s", joined)
	}
}
