package lint

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDetectsFieldLeakAndAllowsFieldHidingMethod(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "queue.go"), `package sample

import "context"

type ring struct {
	items []int
	head  int
	limit int
}

func NewRing(limit int) *ring {
	r := &ring{limit: limit}
	r.items = make([]int, 0, limit)
	return r
}

func (r *ring) full() bool {
	return len(r.items)-r.head >= r.limit
}

func (r *ring) rawItems() []int {
	return r.items
}

func (r *ring) setHead(head int) {
	r.head = head
}

// Functions that take *ring first are its methods in all but name, and a
// type that embeds *ring is part of it.
func drain(ctx context.Context, r *ring) {
	r.items = r.items[:0]
	r.head = 0
}

type guard struct{ *ring }

func (g guard) push(v int) {
	g.items = append(g.items, v)
	g.head++
}

// Types that only point at a ring, and functions that take it later, work on
// it from outside.
type producer struct{ r *ring }

func (p *producer) admit(v int) {
	p.r.items = append(p.r.items, v)
	p.r.setHead(1)
}

type reader struct{ r *ring }

func (c *reader) inspect() int {
	return c.r.rawItems()[0]
}

func rewire(n int, r *ring) {
	r.items = nil
	r.head = n
	r.items = append(r.items, 1)
}
`)

	// A data struct with no kept unexported fields (including exported-only DTOs) must not trigger field_leak.
	writeFile(t, filepath.Join(tmp, "dto.go"), `package sample

import (
	"sync"
	"time"
)

type dto struct {
	a int
	b int
}

func (d *dto) sum() int { return d.a + d.b }

func mutateDTO(d *dto) {
	d.a = 1
	d.b = 2
}

type ExportedDTO struct {
	Items []int
	Limit int
}

func (e *ExportedDTO) over() bool { return len(e.Items) > e.Limit }

func mutateExportedDTO(e *ExportedDTO) {
	e.Items = append(e.Items, 1)
}

// Exported fields on a hybrid struct with private state are public API by design.
type Hybrid struct {
	Header map[string]string
	secret int
}

func (h *Hybrid) next() int {
	h.secret++
	return h.secret
}

func UseHybrid(h *Hybrid) {
	h.Header["k"] = "v"
}

// Local initialization before first method use is construction, not a leak;
// mutating a field after a method call still leaks.
type builderTarget struct {
	items []int
	limit int
}

func (b *builderTarget) count() int { return len(b.items) + b.limit }

func BuildLocally() int {
	b := new(builderTarget)
	b.items = append(b.items, 1)
	return b.count()
}

// Reading exported sub-fields on a shared context pointer is allowed.
type SharedCtx struct {
	Tags map[string]string
}

type envHolder struct {
	ctx   *SharedCtx
	cache map[string]string
}

func (e *envHolder) lookup(k string) string { return e.cache[k] }

type consumer struct{ *envHolder }

func (c consumer) ReadTag(k string) string { return c.ctx.Tags[k] }

// A buffer struct whose only untouched unexported field is an anonymous embed
// used via promoted fields is not a guarded struct.
type embeddedCols struct {
	codes []int
}

type columnBatch struct {
	embeddedCols
	values []int
}

func (b *columnBatch) reset() {
	b.codes = b.codes[:0]
	b.values = b.values[:0]
}

func UseColumnBatch(b *columnBatch) int {
	b.reset()
	return b.codes[0] + b.values[0]
}

// A value-receiver method works on a copy, so calling it is a read; a
// pointer-receiver method such as Lock still works on the field.
type window struct {
	last time.Time
	mu   sync.Mutex
	hits int
}

func (w *window) hit() {
	w.mu.Lock()
	w.hits++
	w.mu.Unlock()
}

func Expired(cutoff time.Time, w *window) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last.Before(cutoff)
}

func Pause(reason string, w *window) func() {
	w.mu.Lock()
	return w.mu.Unlock
}

// One outside function working on a field is not reported: a method would
// only move that code.
type meter struct {
	total int
	spare int
}

func (m *meter) add(v int) { m.total += v + m.spare }

func resetMeter(m *meter) {
	m.total = 0
	m.total++
}
`)

	writeFile(t, filepath.Join(tmp, "insiders.go"), `package sample

import "strings"

// The one type that holds slot works on it from inside; cell has two holders.
type slot struct {
	hits  int
	spare int
}

func (s *slot) bump() { s.hits += s.spare }

type board struct{ slots []*slot }

func (b *board) mark(i int)  { b.slots[i].hits++ }
func (b *board) clear(i int) { b.slots[i].hits = 0 }

type cell struct {
	hits  int
	spare int
}

func (c *cell) bump() { c.hits += c.spare }

type row struct{ cells []*cell }

func (r *row) mark(i int) { r.cells[i].hits++ }

type column struct{ cells []*cell }

func (c *column) mark(i int) { c.cells[i].hits++ }

// Building a pair, in any result position, by a factory method or from a
// value copy, and writing to a local copy are construction; writing through
// a pointer, or returning a stored one, is not.
type pair struct {
	left  int
	right int
	spare int
}

func (p *pair) sum() int { return p.left + p.right + p.spare }

func parsePair(s string) (string, *pair, error) {
	p := &pair{}
	_ = p.sum()
	p.left = 1
	return s, p, nil
}

type pairFactory struct{}

func (pairFactory) make() *pair {
	p := &pair{}
	_ = p.sum()
	p.right = 2
	return p
}

func swapped(p pair) pair {
	p.left, p.right = p.right, p.left
	return p
}

func zeroed(pairs []*pair) int {
	total := 0
	for _, p := range pairs {
		c := *p
		c.left = 0
		total += c.sum()
	}
	return total
}

func shift(n int, p *pair) { p.left += n }
func widen(n int, p *pair) { p.left -= n }

type pairCache struct{ current *pair }

func (c *pairCache) take() *pair {
	c.current.left = 0
	return c.current
}

// Reading into fields nothing changes after construction is not work, and
// neither is calling another package's methods through a pointer.
type index struct {
	names map[string]int
	log   *strings.Builder
	cache int
}

func newIndex() *index {
	return &index{names: map[string]int{"a": 1}, log: &strings.Builder{}}
}

func (x *index) bump() { x.cache++ }

func lookup(k string, x *index) int {
	x.log.WriteString(k)
	return x.names[k]
}

func first(k string, x *index) string {
	x.log.WriteString(k)
	for name := range x.names {
		return name
	}
	return k
}

// Writing through a pointer field changes the struct pointed to, not the
// field.
type tally struct{ count int }

type tallyRef struct {
	tally *tally
	spare int
}

func newTallyRef() *tallyRef { return &tallyRef{tally: &tally{}} }

func (r *tallyRef) bump() { r.spare++ }

func addTally(n int, r *tallyRef) { r.tally.count += n }

func peekTally(n int, r *tallyRef) int { return r.tally.count + n }

// So does calling a method through a pointer field.
func (t *tally) add(n int) { t.count += n }

func growTally(n int, r *tallyRef) { r.tally.add(n) }

func shrinkTally(n int, r *tallyRef) { r.tally.add(-n) }

// A method or a func literal that takes *T first is a method of T in all
// but name.
type gauge struct{ level, spare int }

func (g *gauge) settle() { g.spare = g.level }

type panel struct{ name string }

func (p *panel) raise(g *gauge) { g.level++ }

func (p *panel) lower(g *gauge) { g.level-- }

type dial struct{ pos, spare int }

func (d *dial) settle() { d.spare = d.pos }

func each(ds []*dial, f func(*dial)) {
	for _, d := range ds {
		f(d)
	}
}

func spinAll(ds []*dial) { each(ds, func(d *dial) { d.pos++ }) }

func stopAll(ds []*dial) { each(ds, func(d *dial) { d.pos = 0 }) }
`)

	// An unexported method forwarding to a receiver field's method must not trigger trivial_wrapper.
	writeFile(t, filepath.Join(tmp, "encapsulated.go"), `package sample

type store struct {
	items []int
}

func (s *store) push(v int) {
	s.items = append(s.items, v)
}

type service struct {
	store store
	limit int
}

func (s *service) add(v int) {
	s.store.push(v)
}

func (s *service) over() bool {
	return len(s.store.items) > s.limit
}

func runService(s *service) {
	s.add(1)
	s.add(2)
}
`)

	issues := lintInDir(t, tmp)

	var got []string

	for _, issue := range issues {
		if issue.Kind == "field_leak" {
			got = append(got, issue.Message)
		}
	}

	want := []string{
		"fields of cell are worked on outside it in 2 places (fields: hits; functions: row.mark, column.mark)",
		"fields of pair are worked on outside it in 3 places (fields: left; functions: shift, widen, pairCache.take)",
		"fields of ring are worked on outside it in 6 places " +
			"(fields: items, items via rawItems, head via setHead (+1 more); functions: producer.admit, reader.inspect, rewire)",
		"fields of window are worked on outside it in 4 places (fields: mu; functions: Expired, Pause)",
	}

	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Fatalf(
			"field_leak findings:\n%s\nwant:\n%s",
			strings.Join(got, "\n"),
			strings.Join(want, "\n"),
		)
	}

	joined := joinMessages(issues)
	if strings.Contains(joined, `private helper "add" only forwards`) {
		t.Fatalf("unexpected trivial_wrapper in findings:\n%s", joined)
	}
}

func TestDetectsTypeTangleOnlyAboveSevenTypes(t *testing.T) {
	t.Parallel()

	makeRing := func(count int) string {
		var b strings.Builder

		b.WriteString("package sample\n\n")

		for i := range count {
			next := (i + 1) % count
			fmt.Fprintf(&b, "type t%d struct { next *t%d }\n", i, next)
		}

		// Free functions taking *t0 first (such as entrypoints or helpers) must not create false cycles.
		for i := range 8 {
			fmt.Fprintf(&b, "type consumer%d struct { root *t0 }\n", i)
			fmt.Fprintf(
				&b,
				"func helper%d(x *t0) consumer%d { return consumer%d{root: x} }\n",
				i,
				i,
				i,
			)
		}

		return b.String()
	}

	small := newTestModule(t)
	writeFile(t, filepath.Join(small, "ring.go"), makeRing(7))

	if hasIssueKind(lintInDir(t, small), "type_tangle") {
		t.Fatalf("unexpected type_tangle for 7-type cycle")
	}

	large := newTestModule(t)
	writeFile(t, filepath.Join(large, "ring.go"), makeRing(8))

	joined := joinMessages(lintInDir(t, large))
	if !strings.Contains(joined, "8 types form a dependency cycle:") {
		t.Fatalf("expected type_tangle for 8-type cycle, got:\n%s", joined)
	}
}

func TestDetectsScriptModuleCycles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(
		t,
		filepath.Join(dir, "web", "a.ts"),
		"import { b } from './b.js'\nexport const a = () => b()\n",
	)
	writeFile(
		t,
		filepath.Join(dir, "web", "b.ts"),
		"import { a } from './a'\nexport const b = () => a()\n",
	)
	writeFile(
		t,
		filepath.Join(dir, "web", "ok.ts"),
		"import { a } from './a'\nexport const ok = () => a()\n",
	)
	// TypeScript import type back-edge must not trigger a cycle.
	writeFile(
		t,
		filepath.Join(dir, "web", "ta.ts"),
		"import type { TB } from './tb'\nexport type TA = { b?: TB }\nexport const ta = 1\n",
	)
	writeFile(
		t,
		filepath.Join(dir, "web", "tb.ts"),
		"import { ta } from './ta'\nexport type TB = { a: number }\nexport const tb = () => ta\n",
	)
	writeFile(t, filepath.Join(dir, "py", "x.py"), "from .y import y\n\ndef x():\n    return y()\n")
	writeFile(t, filepath.Join(dir, "py", "y.py"), "from .x import x\n\ndef y():\n    return x()\n")
	// TYPE_CHECKING-only back-edge must not trigger a cycle.
	writeFile(
		t,
		filepath.Join(dir, "py", "p.py"),
		"from typing import TYPE_CHECKING\nif TYPE_CHECKING:\n    from .q import q\n\ndef p():\n    return 1\n",
	)
	writeFile(t, filepath.Join(dir, "py", "q.py"), "from .p import p\n\ndef q():\n    return p()\n")
	initTestGitRepository(t, dir)

	issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	joined := joinMessages(issues)
	for _, want := range []string{
		"2 modules form an import cycle: web/a.ts -> web/b.ts -> web/a.ts",
		"2 modules form an import cycle: py/x.py -> py/y.py -> py/x.py",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q, got:\n%s", want, joined)
		}
	}

	for _, unwanted := range []string{"py/p.py", "web/ta.ts"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("unexpected module_cycle for type-only import %q:\n%s", unwanted, joined)
		}
	}
}

func TestDetectsWideDirectoryCountingOnlyProductionFiles(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	for i := range 25 {
		writeFile(
			t,
			filepath.Join(dir, "pkg", fmt.Sprintf("f%02d.go", i)),
			fmt.Sprintf("package pkg\n\nfunc F%02d() int { return %d }\n", i, i),
		)
		writeFile(
			t,
			filepath.Join(dir, "pkg", fmt.Sprintf("f%02d_test.go", i)),
			fmt.Sprintf(
				"package pkg\n\nimport \"testing\"\n\nfunc TestF%02d(t *testing.T) { t.Parallel(); if F%02d() != %d { t.Fatal() } }\n",
				i,
				i,
				i,
			),
		)
	}

	for i := range 5 {
		writeFile(
			t,
			filepath.Join(dir, "pkg", fmt.Sprintf("sub%d", i), "sub.go"),
			fmt.Sprintf("package sub%d\n\nfunc S() int { return %d }\n", i, i),
		)
	}

	issues, err := LintRepository(t.Context(), []string{allPackagesPattern}, dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if hasIssueKind(issues, wideDirectoryRule) {
		t.Fatalf(
			"unexpected wide_directory at 25 prod files (+ 25 tests, 5 subdirectories):\n%s",
			joinMessages(issues),
		)
	}

	writeFile(
		t,
		filepath.Join(dir, "pkg", "f25.go"),
		"package pkg\n\nfunc F25() int { return 25 }\n",
	)

	issues, err = LintRepository(t.Context(), []string{allPackagesPattern}, dir, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	joined := joinMessages(issues)
	if !strings.Contains(joined, `directory "pkg" has 26 production files (limit 25)`) {
		t.Fatalf("expected wide_directory at 26 prod files, got:\n%s", joined)
	}
}
