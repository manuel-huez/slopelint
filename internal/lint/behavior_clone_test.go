package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

const wantSecondCloneOfFirst = `function "Second" has same supported behavior as "First"`
const wantConditionalSecond = `compare "Second" with "First"`

func TestBehaviorCloneNormalizesEquivalentFunctionTransformations(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func expanded(input int) int {
	next := input
	next++
	if next > 10 {
		return next * 2
	}
	return next
}

func compact(value int) int {
	next := value + 1
	if next > 10 {
		return next * 2
	}
	return next
}

func changed(value int) int {
	next := value + 2
	if next > 10 {
		return next * 2
	}
	return next
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `function "compact" has same supported behavior as "expanded"`) {
		t.Fatalf("expected normalized function clone, got:\n%s", joined)
	}

	if strings.Contains(joined, `function "changed" has same supported behavior`) {
		t.Fatalf("unexpected clone after constant changed, got:\n%s", joined)
	}
}

func TestBehaviorCloneFindsSharedBlockWhenFunctionsDiffer(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "errors"

var errBad = errors.New("bad")

type request struct {
	name, kind, owner, region string
	size, count               int
}

func create(value request) error {
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.owner == "" {
		return errBad
	}
	if value.region == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	if value.count == 0 {
		return errBad
	}
	println("create")
	return nil
}

func update(req request) error {
	if req.name == "" {
		return errBad
	}
	if req.kind == "" {
		return errBad
	}
	if req.owner == "" {
		return errBad
	}
	if req.region == "" {
		return errBad
	}
	if req.size == 0 {
		return errBad
	}
	if req.count == 0 {
		return errBad
	}
	println("update")
	return errBad
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`behavior block in "update" duplicates block in "create" at sample.go:`,
	) || !strings.Contains(joined, `(effects: none)`) {
		t.Fatalf("expected shared validation block, got:\n%s", joined)
	}

	if strings.Contains(joined, `function "update" has same supported behavior`) {
		t.Fatalf("unexpected whole-function clone, got:\n%s", joined)
	}
}

func TestBehaviorCloneDoesNotTreatOrdinaryCommentsAsSuppressions(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

var errBad error

type request struct { name, kind, owner, region string; size, count int }

func create(value request) error {
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.owner == "" {
		return errBad
	}
	if value.region == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	if value.count == 0 {
		return errBad
	}
	println("create")
	return nil
}

func update(value request) error {
	// Keep validation local because update accepts partially migrated records.
	if value.name == "" {
		return errBad
	}
	if value.kind == "" {
		return errBad
	}
	if value.owner == "" {
		return errBad
	}
	if value.region == "" {
		return errBad
	}
	if value.size == 0 {
		return errBad
	}
	if value.count == 0 {
		return errBad
	}
	println("update")
	return errBad
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `behavior block in "update" duplicates block in "create"`) {
		t.Fatalf("ordinary comment suppressed behavior clone, got:\n%s", joined)
	}
}

func TestBehaviorCloneDistinguishesClosureBehavior(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func add(values []int) int {
	total := 0
	apply := func(value int) { total += value }
	for _, value := range values {
		apply(value)
	}
	return total
}

func subtract(values []int) int {
	total := 0
	apply := func(value int) { total -= value }
	for _, value := range values {
		apply(value)
	}
	return total
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if strings.Contains(joined, `function "subtract" has same supported behavior`) ||
		strings.Contains(joined, `behavior block in "subtract" duplicates block in "add"`) {
		t.Fatalf("unexpected clone for different closure behavior, got:\n%s", joined)
	}
}

func TestBehaviorCloneIncludesWritesAndConcurrency(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type counter struct { value int }

func consume(ch chan int) { ch <- 1 }

func first(c *counter, ch chan int) int {
	go consume(ch)
	c.value += <-ch
	if c.value > 10 {
		return c.value
	}
	return 0
}

func second(target *counter, values chan int) int {
	go consume(values)
	target.value += <-values
	if target.value > 10 {
		return target.value
	}
	return 0
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `function "second" has same supported behavior as "first"`) {
		t.Fatalf("expected concurrent function clone, got:\n%s", joined)
	}

	if !strings.Contains(joined, "writes") || !strings.Contains(joined, "concurrent") {
		t.Fatalf("expected write and concurrency effects, got:\n%s", joined)
	}
}

func TestBehaviorCloneDistinguishesWrittenFields(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type counter struct { left, right int }

func updateLeft(c *counter, value int) int {
	c.left += value
	if c.left > 10 { return c.left }
	return 0
}

func updateRight(c *counter, value int) int {
	c.right += value
	if c.right > 10 { return c.right }
	return 0
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if strings.Contains(joined, `function "updateRight" has same supported behavior`) {
		t.Fatalf("unexpected clone for different field writes, got:\n%s", joined)
	}
}

func TestBehaviorCloneKeepsReceiverIdentity(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type counter struct { value int }
type otherCounter struct { value int }

func (c *counter) first(delta int) int {
	c.value += delta
	if c.value > 10 { return c.value }
	return 0
}

func (target *counter) second(delta int) int {
	target.value += delta
	if target.value > 10 { return target.value }
	return 0
}

func (target *otherCounter) third(delta int) int {
	target.value += delta
	if target.value > 10 { return target.value }
	return 0
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`function "(*counter).second" has same supported behavior as "(*counter).first"`,
	) {
		t.Fatalf("expected same-receiver method clone, got:\n%s", joined)
	}

	if strings.Contains(joined, `function "(*otherCounter).third" has same supported behavior`) {
		t.Fatalf("unexpected clone across receiver types, got:\n%s", joined)
	}
}

func TestBehaviorCloneMatchesFunctionsAcrossPackages(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "first", "first.go"), `package first

func Expanded(input int) int {
	next := input + 1
	if next > 10 { return next * 2 }
	return next
}
`)
	writeFile(t, filepath.Join(tmp, "second", "second.go"), `package second

func Compact(value int) int {
	next := value + 1
	if next > 10 { return next * 2 }
	return next
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`function "Compact" has same supported behavior as "Expanded" in package "example.com/sample/first" at first.go:3`,
	) {
		t.Fatalf("expected cross-package function clone, got:\n%s", joined)
	}
}

func TestBehaviorCloneMatchesBlocksAcrossImportAliases(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "first", "first.go"), `package first

import text "strings"

func Create(name string) string {
	name = text.TrimSpace(name)
	name = text.ToLower(name)
	name = text.TrimSuffix(name, "/")
	name = text.TrimPrefix(name, "/")
	name = text.ReplaceAll(name, " ", "-")
	name = text.TrimLeft(name, "-")
	name = text.TrimRight(name, "-")
	name = text.Repeat(name, 2)
	name = text.ToUpper(name)
	name = text.TrimSuffix(name, ".")
	name = text.TrimPrefix(name, ".")
	println("create")
	return name
}
`)
	writeFile(t, filepath.Join(tmp, "second", "second.go"), `package second

import stringsAlias "strings"

func Update(value string) string {
	value = stringsAlias.TrimSpace(value)
	value = stringsAlias.ToLower(value)
	value = stringsAlias.TrimSuffix(value, "/")
	value = stringsAlias.TrimPrefix(value, "/")
	value = stringsAlias.ReplaceAll(value, " ", "-")
	value = stringsAlias.TrimLeft(value, "-")
	value = stringsAlias.TrimRight(value, "-")
	value = stringsAlias.Repeat(value, 2)
	value = stringsAlias.ToUpper(value)
	value = stringsAlias.TrimSuffix(value, ".")
	value = stringsAlias.TrimPrefix(value, ".")
	println(len(value))
	return value
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`behavior block in "Update" duplicates block in "Create" in package "example.com/sample/first" at first.go:6`,
	) {
		t.Fatalf("expected cross-package block clone across aliases, got:\n%s", joined)
	}
}

type behaviorCloneMatchesLocalCallShapesCase struct {
	name, source, want, failure string
}

func runBehaviorCloneMatchesLocalCallShapes(
	t *testing.T,
	cases []behaviorCloneMatchesLocalCallShapesCase,
) {
	t.Helper()

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), test.source)

			joined := joinMessages(lintInDir(t, tmp))
			if !strings.Contains(joined, test.want) {
				t.Fatalf(test.failure, joined)
			}
		})
	}
}

func TestBehaviorCloneMatchesLocalCallsAndClosures(t *testing.T) {
	t.Parallel()

	runBehaviorCloneMatchesLocalCallShapes(t, []behaviorCloneMatchesLocalCallShapesCase{
		{
			name: "BehaviorClonePropagatesThroughDeepLocalCalls",
			source: `package sample

func Left(value int) int {
	next := left1(value)
	if next > 10 { return next * 2 }
	return next
}
func left1(value int) int { return left2(value) + 1 }
func left2(value int) int { return left3(value) + 1 }
func left3(value int) int { return left4(value) + 1 }
func left4(value int) int { return left5(value) + 1 }
func left5(value int) int { return value + 1 }

func Right(value int) int {
	next := right1(value)
	if next > 10 { return next * 2 }
	return next
}
func right1(value int) int { return right2(value) + 1 }
func right2(value int) int { return right3(value) + 1 }
func right3(value int) int { return right4(value) + 1 }
func right4(value int) int { return right5(value) + 1 }
func right5(value int) int { return value + 1 }
`,
			want:    `function "Right" has same supported behavior as "Left"`,
			failure: "expected clone through more than four local calls, got:\n%s",
		},
		{
			name: "BehaviorCloneMatchesStaticLocalClosures",
			source: `package sample

func First(values []int) int {
	total := 0
	apply := func(value int) { total += value }
	for _, value := range values { apply(value) }
	if total > 10 { return total * 2 }
	return total
}

func Second(items []int) int {
	sum := 0
	add := func(item int) { sum += item }
	for _, item := range items { add(item) }
	if sum > 10 { return sum * 2 }
	return sum
}
`,
			want:    wantSecondCloneOfFirst,
			failure: "expected static closure clone, got:\n%s",
		},
		{
			name: "BehaviorCloneMatchesDynamicFunctionParameters",
			source: `package sample

func First(apply func(int) int, value int) int {
	result := apply(value)
	if result > 10 { return result * 2 }
	return result
}

func Second(transform func(int) int, input int) int {
	result := transform(input)
	if result > 10 { return result * 2 }
	return result
}
`,
			want:    wantConditionalSecond,
			failure: "expected conditional function-parameter match, got:\n%s",
		},
	})
}

func TestBehaviorCloneMatchesReflectionAndUnsafeOperations(t *testing.T) {
	t.Parallel()

	runBehaviorCloneMatchesLocalCallShapes(t, []behaviorCloneMatchesLocalCallShapesCase{
		{
			name: "BehaviorCloneMatchesReflectionAndUnsafeOperations",
			source: `package sample

import (
	"reflect"
	"unsafe"
)

func First(value *int) uintptr {
	reflected := reflect.ValueOf(value)
	if reflected.IsNil() { return 0 }
	return uintptr(unsafe.Pointer(value))
}

func Second(input *int) uintptr {
	reflected := reflect.ValueOf(input)
	if reflected.IsNil() { return 0 }
	return uintptr(unsafe.Pointer(input))
}
`,
			want:    wantConditionalSecond,
			failure: "expected conditional reflection and unsafe match, got:\n%s",
		},
	})
}

func TestBehaviorCloneHandlesRecursiveFunctions(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func Left(value int) int {
	if value <= 0 { return 0 }
	return value + Left(value-1)
}

func Right(value int) int {
	if value <= 0 { return 0 }
	return value + Right(value-1)
}

func Changed(value int) int {
	if value <= 0 { return 1 }
	return value + Changed(value-1)
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `function "Right" has same supported behavior as "Left"`) {
		t.Fatalf("expected recursive function clone, got:\n%s", joined)
	}

	if strings.Contains(joined, `function "Changed" has same supported behavior`) {
		t.Fatalf("unexpected recursive clone with changed base case, got:\n%s", joined)
	}
}

func TestBehaviorCloneKeepsNamedTypeIdentityAcrossPackages(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "first", "first.go"), `package first

type Record struct { Value int }

func Transform(input Record) int {
	if input.Value > 10 { return input.Value * 2 }
	return input.Value
}
`)
	writeFile(t, filepath.Join(tmp, "second", "second.go"), `package second

type Record struct { Value int }

func Transform(input Record) int {
	if input.Value > 10 { return input.Value * 2 }
	return input.Value
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if strings.Contains(joined, `in package "example.com/sample/first"`) {
		t.Fatalf("unexpected clone across distinct named types, got:\n%s", joined)
	}
}

func TestBehaviorCloneKeepsGlobalIdentityAcrossPackages(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "first", "shared.go"), `package shared

var State int

func Read(value int) int {
	next := State + value
	if next > 10 { return next * 2 }
	return next
}
`)
	writeFile(t, filepath.Join(tmp, "second", "shared.go"), `package shared

var State int

func Read(value int) int {
	next := State + value
	if next > 10 { return next * 2 }
	return next
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if strings.Contains(joined, `in package "example.com/sample/first"`) {
		t.Fatalf("unexpected clone across distinct package globals, got:\n%s", joined)
	}
}

func TestBehaviorCloneHandlesMutualRecursion(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func LeftEven(value int) bool {
	if value == 0 { return true }
	return LeftOdd(value - 1)
}
func LeftOdd(value int) bool {
	if value == 0 { return false }
	return LeftEven(value - 1)
}

func RightEven(value int) bool {
	if value == 0 { return true }
	return RightOdd(value - 1)
}
func RightOdd(value int) bool {
	if value == 0 { return false }
	return RightEven(value - 1)
}
func ChangedEven(value int) bool {
	if value == 0 { return true }
	return ChangedOdd(value - 1)
}
func ChangedOdd(value int) bool {
	if value == 0 { return false }
	return ChangedEven(value - 2)
}
func Caller(value int) int { if LeftEven(value) { return value }; return -value }
func Different(value int) int { if ChangedEven(value) { return value }; return -value }
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(joined, `function "RightEven" has same supported behavior as "LeftEven"`) {
		t.Fatalf("expected mutual-recursion clone, got:\n%s", joined)
	}

	if strings.Contains(joined, `function "ChangedEven" has same supported behavior`) ||
		strings.Contains(joined, `function "Different" has same supported behavior`) {
		t.Fatalf("the other function in the cycle has a different recursive step:\n%s", joined)
	}
}

func TestParametricCloneReportsFunctionsThatDifferInOneValue(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "strings"

func countErrors(lines []string) int {
	if lines == nil {
		return -1
	}
	total := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "ERROR") && len(line) > 10 {
			total += len(line)
		}
	}
	return total
}

func countWarnings(lines []string) int {
	if lines == nil {
		return -1
	}
	total := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "WARN") && len(line) > 10 {
			total += len(line)
		}
	}
	return total
}

func countLong(lines []string) int {
	if lines == nil {
		return -1
	}
	total := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "WARN") && len(line) > 99 {
			total += len(line)
		}
	}
	return total
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	for _, want := range []string{
		`function "countWarnings" repeats "countErrors" at sample.go:5 except it uses "WARN" where "countErrors" uses "ERROR"`,
		`function "countLong" repeats "countErrors" at sample.go:5 except it uses "WARN", 99 where "countErrors" uses "ERROR", 10`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q, got:\n%s", want, joined)
		}
	}
}

func TestBehaviorCloneMatchesReorderedBlocksAcrossFunctions(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type span struct {
	first, last, seen, weeks int
	name                     string
}

func record(s *span, day int, name string) {
	println("record")
	if day < s.first {
		s.first = day
	}
	if day > s.last {
		s.last = day
	}
	s.seen++
	s.name = name
	if day%7 == 0 {
		s.weeks++
	}
}

func merge(target *span, value int, label string) {
	if value%7 == 0 {
		target.weeks++
	}
	if value > target.last {
		target.last = value
	}
	note := "merge"
	target.name = label
	if value < target.first {
		target.first = value
	}
	target.seen++
	println(note)
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`behavior block in "merge" duplicates block in "record" at sample.go:10`,
	) {
		t.Fatalf("expected reordered block clone, got:\n%s", joined)
	}
}

func TestParametricCloneReportsBlockFamilies(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

type row struct {
	name string
	size int
}

func fillA(rows []row, out map[string]int) {
	println(len(rows))
	for _, r := range rows {
		if r.size > 0 && r.name != "alpha" {
			out[r.name] += r.size
		}
	}
	total := len(out)
	println(total)
}

func fillB(rows []row, out map[string]int) {
	if len(rows) == 0 {
		return
	}
	for _, r := range rows {
		if r.size > 0 && r.name != "beta" {
			out[r.name] += r.size
		}
	}
	total := len(out)
	println(total)
}

func fillC(rows []row, out map[string]int) {
	rows = append(rows, row{})
	for _, r := range rows {
		if r.size > 0 && r.name != "gamma" {
			out[r.name] += r.size
		}
	}
	total := len(out)
	println(total)
}
`)

	joined := joinMessages(lintInDir(t, tmp))
	if !strings.Contains(
		joined,
		`blocks in "fillA" at sample.go:10, "fillB" at sample.go:23, "fillC" at sample.go:34 differ only in one value: "alpha", "beta", "gamma"`,
	) {
		t.Fatalf("expected block family, got:\n%s", joined)
	}
}

func TestBehaviorCloneKeepsOrderOfStatementsThatShareMemory(t *testing.T) {
	t.Parallel()

	const decls = `type counter struct{ count, n int }

func (c *counter) bump(by int) { c.count += by }

func reset(c *counter) { c.count = 0 }

func setFirst(s []int, v int) {
	undo := func() { s = nil }
	_ = undo
	s[0] = v
}
`

	cases := []struct {
		name, params, same, swapped string
	}{
		{
			name:    "map length",
			params:  "m map[string]int, k string, v int",
			same:    "m[k] = v\n n := len(m)\n println(n)",
			swapped: "n := len(m)\n m[k] = v\n println(n)",
		},
		{
			name:    "range over slice",
			params:  "s []int, v int",
			same:    "total := 0\n s[0] = v\n for _, e := range s { total += e }\n println(total)",
			swapped: "total := 0\n for _, e := range s { total += e }\n s[0] = v\n println(total)",
		},
		{
			name:    "append spread",
			params:  "dst, src []int, v int",
			same:    "src[0] = v\n dst = append(dst, src...)\n println(len(dst))",
			swapped: "dst = append(dst, src...)\n src[0] = v\n println(len(dst))",
		},
		{
			name:    "conversion",
			params:  "bs []byte, v byte",
			same:    "bs[0] = v\n text := string(bs)\n println(text)",
			swapped: "text := string(bs)\n bs[0] = v\n println(text)",
		},
		{
			name:    "iterator",
			params:  "c *counter, seq func(func(int) bool), v int",
			same:    "total := 0\n c.n = v\n for e := range seq { total += e }\n println(total)",
			swapped: "total := 0\n for e := range seq { total += e }\n c.n = v\n println(total)",
		},
		{
			name:    "channel",
			params:  "c *counter, ch chan int, v int",
			same:    "total := 0\n c.n = v\n for e := range ch { total += e }\n println(total)",
			swapped: "total := 0\n for e := range ch { total += e }\n c.n = v\n println(total)",
		},
		{
			name:    "slice of array",
			params:  "arr [4]int, v int",
			same:    "s := arr[:]\n s[0] = v\n first := arr[0]\n println(first)",
			swapped: "s := arr[:]\n first := arr[0]\n s[0] = v\n println(first)",
		},
		{
			name:    "method on field root",
			params:  "row, other *counter, v int",
			same:    "before := row.count * 2\n row.bump(v + 1)\n after := row.count * 2\n println(before, after)",
			swapped: "before := row.count * 2\n other.bump(v + 1)\n after := row.count * 2\n println(before, after)",
		},
		{
			name:    "address of field root",
			params:  "row, other counter",
			same:    "before := row.count * 2\n reset(&row)\n after := row.count * 2\n println(before, after, other.n)",
			swapped: "before := row.count * 2\n reset(&other)\n after := row.count * 2\n println(before, after, other.n)",
		},
		{
			name:    "write through captured parameter",
			params:  "s []int, v int",
			same:    "setFirst(s, v)\n first := s[0]\n println(first)",
			swapped: "first := s[0]\n setFirst(s, v)\n println(first)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// One statement that holds two more makes the block worth a
			// function without making a block of its own.
			pad := func(body string) string {
				return "func() {\n println(3*5 + 7*9)\n println(11*13 - 17*19)\n }()\n " + body
			}

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), "package sample\n\n"+decls+
				"\nfunc a("+tc.params+") {\n println(\"a\")\n "+pad(tc.same)+"\n}\n"+
				"\nfunc b("+tc.params+") {\n defer println()\n "+pad(tc.same)+"\n}\n"+
				"\nfunc c("+tc.params+") {\n for range 2 { println() }\n "+pad(tc.swapped)+"\n}\n")

			joined := joinMessages(lintInDir(t, tmp))
			if !strings.Contains(joined, `behavior block in "b" duplicates block in "a"`) ||
				strings.Contains(joined, `block in "c"`) {
				t.Fatalf("want only b reported as a copy of a, got:\n%s", joined)
			}
		})
	}
}
