package lint

import (
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

// TestScriptFilesLintAndReview runs the repository entrypoint on a module
// with TypeScript and Python files: tracked files outside hidden, dependency,
// and declaration paths get size findings and review, across a nested go.mod.
// writeScriptModule writes a Go main and fences web off as its own module,
// as a TypeScript project next to Go code is.
func writeScriptModule(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {}\n")
	writeFile(t, filepath.Join(dir, "web", "go.mod"), "module example.com/sample/web\n\ngo 1.22\n")
}

func TestScriptFilesLintAndReview(t *testing.T) {
	dir := newTestModule(t)
	longBody := "export function long(): number {\n  let total = 0\n" +
		strings.Repeat("  total += 1\n", 100) + "  return total\n}\n"

	writeScriptModule(t, dir)
	writeFile(
		t,
		filepath.Join(dir, "web", "app.ts"),
		longBody+"\nfunction sum(a: number, b: number): number {\n  // restates the sum\n  return a + b\n}\n"+
			"\nfunction parse(text: string): number {\n  try {\n    return JSON.parse(text)\n  } catch (lostErr) {\n    return 0\n  }\n}\n",
	)
	writeFile(t, filepath.Join(dir, "web", "__tests__", "app.ts"), longBody)
	writeFile(
		t,
		filepath.Join(dir, "web", "app.test.ts"),
		"describe('app', () => {\n  test.only('TestCountTrivial', async () => {\n    await sleep(10)\n  })\n})\n",
	)
	writeFile(t, filepath.Join(dir, "web", "types.d.ts"), longBody)
	// Valid TypeScript that tree-sitter cannot read: reported, never reviewed.
	writeFile(
		t,
		filepath.Join(dir, "web", "raw.ts"),
		"// restates the path\nexport const path = (;\n",
	)
	writeFile(
		t,
		filepath.Join(dir, "web", "total.py"),
		"def total(values):\n    result = 0\n"+strings.Repeat(
			"    result += values[0] * 2 + 1\n",
			8,
		)+"    return result\n\n\ndef enabled(flag):\n    if flag is None:\n        return False\n    return True\n",
	)
	writeFile(t, filepath.Join(dir, "node_modules", "dep", "index.ts"), longBody)
	writeFile(t, filepath.Join(dir, ".stx", "model.py"), "import os  # noqa: F401 excuse\n")
	writeFile(t, filepath.Join(dir, "pkg", "mod.py"), "import os  # noqa: F401 excuse\n\n\n"+
		"def load(path):\n    try:\n        return open(path).read()\n    except OSError as lostErr:\n        return ''\n"+
		"    except ValueError:\n        raise\n")
	initTestGitRepository(t, dir)
	writeFile(t, filepath.Join(dir, "web", "untracked.ts"), longBody)

	model := new(reviewTestModel)

	issues, err := lintWithReviewForTest(t, dir, t.TempDir(), model)
	if err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, issue := range issues {
		position := issuePosition(issue)
		if outline.LanguageFor(position.Filename) == "" {
			continue
		}

		if strings.Contains(issue.Message, "total.py") {
			t.Errorf("Python block paired with TypeScript: %s", issue.Message)
		}

		relative, _ := filepath.Rel(dir, position.Filename)
		got = append(got, filepath.ToSlash(relative)+":"+strconv.Itoa(position.Line)+" "+issue.Kind)
	}

	// Each caught error is judged in its function, apart from comments; an except clause that re-raises is
	// not judged. The copied long function is a duplicate across directories;
	// the fake embedder scores every pair alike, but Python never pairs with
	// TypeScript.
	want := []string{
		"pkg/mod.py:1 comment_excuse",
		"pkg/mod.py:7 swallowed_error",
		"web/__tests__/app.ts:1 semantic_duplicate",
		"web/app.test.ts:2 test_focused",
		"web/app.test.ts:3 test_sleep",
		"web/app.ts:1 long_function",
		"web/app.ts:106 untested_path",
		"web/app.ts:107 comment_noise",
		"web/app.ts:111 untested_path",
		"web/app.ts:114 swallowed_error",
		"web/raw.ts:2 parse_error",
		"web/total.py:15 boolean_ceremony",
	}
	if !slices.Equal(got, want) {
		t.Fatalf(
			"script findings:\n%s\nwant:\n%s",
			strings.Join(got, "\n"),
			strings.Join(want, "\n"),
		)
	}

	var languages []outline.Language
	for _, request := range model.requests {
		languages = append(languages, request.Language)
	}

	slices.Sort(languages)

	if want := []outline.Language{
		outline.Python,
		outline.Python,
		outline.TypeScript,
		outline.TypeScript,
	}; !slices.Equal(
		languages,
		want,
	) {
		t.Fatalf("review languages = %v, want %v", languages, want)
	}
}

// TestScriptOnlyRepositoryWithoutGoModule checks a repository with no
// go.mod: Go loading is skipped, and scripts are linted and reviewed.
func TestScriptOnlyRepositoryWithoutGoModule(t *testing.T) {
	dir := t.TempDir()
	source := "def load(path):\n    try:\n        return open(path).read()\n" +
		"    except OSError as lostErr:\n        return ''\n"
	writeFile(t, filepath.Join(dir, "tools", "mod.py"), source)
	initTestGitRepository(t, dir)

	model := new(reviewTestModel)

	issues, err := lintWithReviewForTest(t, dir, t.TempDir(), model)
	if err != nil {
		t.Fatal(err)
	}

	if len(issues) != 1 || issues[0].Kind != "swallowed_error" {
		t.Fatalf("issues = %v, want one swallowed_error", issues)
	}

	writeFile(
		t,
		filepath.Join(dir, "tools", "mod.py"),
		strings.Replace(source, "return ''", "raise", 1),
	)

	if issues, err = lintWithReviewForTest(
		t,
		dir,
		t.TempDir(),
		model,
	); err != nil ||
		len(issues) != 0 {
		t.Fatalf("issues = %v, err = %v, want none", issues, err)
	}
}

func TestScanFromOutsideTheRepository(t *testing.T) {
	t.Parallel()

	first, second := t.TempDir(), t.TempDir()
	for _, dir := range []string{first, second} {
		writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/m\n\ngo 1.26\n")
		writeFile(t, filepath.Join(dir, "a.go"), "package m\n\nfunc F(a bool) bool {\n"+
			"	if a {\n		return true\n	}\n\n	return false\n}\n")
		writeFile(t, filepath.Join(dir, "src", "lib.rs"), "fn f(\n")
		initTestGitRepository(t, dir)
	}

	for _, test := range []struct {
		dir      string
		patterns []string
	}{
		{first, []string{"./..."}},
		{first, []string{first + "/..."}},
		{second, []string{first + "/..."}},
		{second, []string{first, first + "/src"}},
		{filepath.Dir(first), []string{"./" + filepath.Base(first) + "/..."}},
	} {
		issues, err := LintRepository(t.Context(), test.patterns, test.dir, Options{}, nil)
		if err != nil {
			t.Fatalf("%v: %v", test.patterns, err)
		}

		var kinds []string
		for _, issue := range issues {
			kinds = append(kinds, issue.Kind)
		}

		if want := []string{"boolean_ceremony", "parse_error"}; !slices.Equal(kinds, want) {
			t.Errorf("%v in %s: findings = %v, want %v", test.patterns, test.dir, kinds, want)
		}
	}

	if _, err := LintRepository(
		t.Context(), []string{first, second}, t.TempDir(), Options{}, nil,
	); err == nil {
		t.Error("one scan of two repositories succeeded")
	}
}

// TestCodeReviewKeysFollowOwnFamily checks that each prompt family's version
// change selects new records only for that family's requests, so tuned
// verdicts of other languages and item kinds stay cached.
func TestCodeReviewKeysFollowOwnFamily(t *testing.T) {
	t.Parallel()

	comment := []codeReviewItem{{ID: "i1", Kind: codeReviewCommentItem, Lines: "1"}}
	group := []codeReviewItem{
		{ID: "i1", Kind: codeReviewTestGroupItem, Lines: "1-2", Tests: []string{"a", "b"}},
	}
	request := func(language outline.Language, kind string, items []codeReviewItem) codeReviewRequest {
		if kind != "" {
			items = []codeReviewItem{{ID: "i1", Kind: kind, Lines: "2"}}
		}

		return codeReviewRequest{Language: language, Source: "1| // note\n2| f()\n", Items: items}
	}

	requests := map[string]codeReviewRequest{
		"Go comment":            request(outline.Go, "", comment),
		"Go test group":         request(outline.Go, "", group),
		"TypeScript comment":    request(outline.TypeScript, "", comment),
		"TypeScript error":      request(outline.TypeScript, codeReviewErrorItem, nil),
		"TypeScript test group": request(outline.TypeScript, "", group),
		"Python error":          request(outline.Python, codeReviewErrorItem, nil),
		"Python test group":     request(outline.Python, "", group),
		"Rust comment":          request(outline.Rust, "", comment),
	}

	key := func(policy codeReviewPolicy, request codeReviewRequest) string {
		t.Helper()

		value, err := codeReviewKey(policy, request)
		if err != nil {
			t.Fatal(err)
		}

		return value
	}

	for _, test := range []struct {
		change  func(*codeReviewPolicy)
		changes []string
	}{
		{func(policy *codeReviewPolicy) { policy.Go++ }, []string{"Go comment"}},
		{func(policy *codeReviewPolicy) { policy.TypeScript++ }, []string{"TypeScript comment", "TypeScript error"}},
		{func(policy *codeReviewPolicy) { policy.Python++ }, []string{"Python error"}},
		{func(policy *codeReviewPolicy) { policy.Rust++ }, []string{"Rust comment"}},
		{func(policy *codeReviewPolicy) { policy.GoTestGroups++ }, []string{"Go test group"}},
		{
			func(policy *codeReviewPolicy) { policy.ScriptTestGroups++ },
			[]string{"TypeScript test group", "Python test group"},
		},
		{func(policy *codeReviewPolicy) { policy.Model += "-next" }, slices.Collect(maps.Keys(requests))},
	} {
		policy := codeReviewCurrentPolicy
		test.change(&policy)

		for name, each := range requests {
			moved := key(policy, each) != key(codeReviewCurrentPolicy, each)
			if moved != slices.Contains(test.changes, name) {
				t.Errorf("version change for %v: %s key changed=%v", test.changes, name, moved)
			}
		}
	}
}

// A folder fenced off with its own go.mod holds no Go package of the module,
// so linting only it must not need the Go code to compile.
func TestScriptOnlyPatternSkipsGoPackages(t *testing.T) {
	t.Parallel()

	dir := newTestModule(t)
	writeFile(
		t,
		filepath.Join(dir, "broken", "broken.go"),
		"package broken\n\nfunc broken() { undefined() }\n",
	)
	writeScriptModule(t, dir)
	writeFile(
		t,
		filepath.Join(dir, "web", "app.ts"),
		"export function long(): number {\n  let total = 0\n"+
			strings.Repeat("  total += 1\n", 41)+"  return total\n}\n",
	)
	initTestGitRepository(t, dir)

	issues, err := LintRepository(
		t.Context(),
		[]string{"./web/..."},
		dir,
		Options{MaxStates: 32},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !hasIssueKind(issues, "long_function") {
		t.Fatalf("script-only scan missed long_function:\n%s", joinMessages(issues))
	}
}

// TestCopiedFunctions covers what semantic_duplicate leaves out: short copies
// anywhere and long copies in distant folders, under any name.
func TestCopiedFunctions(t *testing.T) {
	t.Parallel()

	short := "(day: i64) -> Result<Date> {\n    Ok(Date::new(1970, 1, 1).add(day.days())?)\n}\n"
	long := "(a: &mut i64) {\n" + strings.Repeat("    *a += step(*a, 1);\n", 8) + "}\n"
	sources := map[string]string{
		"a/one.rs":    "fn date" + short + "fn tiny(a: i64) -> i64 {\n    a\n}\n",
		"a/two.rs":    "pub fn day_of" + short + "fn small(a: i64) -> i64 {\n    a\n}\n",
		"b/near.rs":   "fn near" + long + "impl A {\n    fn date" + short + "}\n",
		"b/nearer.rs": "fn nearer" + long,
		"c/set.rs": "fn add(a: &Set, b: u8) {\n    a.lock().unwrap().entry(b).add(b, 1);\n}\n" +
			"fn remove(a: &Set, b: u8) {\n    a.lock().unwrap().entry(b).remove(b, 1);\n}\n",
		"c/far.rs":     "fn far(b: u8) {\n" + strings.Repeat("    go(b, 2);\n", 9) + "}\n",
		"f/one.ts":     "function send(to: string, text: string): void {\n  post(to, text, { retry: true, wait: 5 });\n}\n",
		"g/two.ts":     "export function send(\n  to: string,\n  text: string,\n): void {\n  post(to, text, {\n    retry: true,\n    wait: 5,\n  });\n}\n",
		"d/e/f/far.rs": "fn far(b: u8) {\n" + strings.Repeat("    go(b, 2);\n", 9) + "}\n",
	}

	assertScriptMessages(t, checkCopiedFunctions, sources, []string{
		"date has the same code as day_of at a/two.rs:1",
		"far has the same code as far at d/e/f/far.rs:1",
		"send has the same code as send at g/two.ts:1",
	})
}

func assertScriptMessages(
	t *testing.T,
	check func([]string, map[string]outline.File, string) ([]Issue, error),
	sources map[string]string,
	want []string,
) {
	t.Helper()

	dir := t.TempDir()

	var files []string

	for _, name := range slices.Sorted(maps.Keys(sources)) {
		path := filepath.Join(dir, name)
		writeFile(t, path, sources[name])

		if outline.LanguageFor(name) != "" {
			files = append(files, path)
		}
	}

	outlines, err := parseScripts(files)
	if err != nil {
		t.Fatal(err)
	}

	issues, err := check(files, outlines, dir)
	if err != nil {
		t.Fatal(err)
	}

	got := make([]string, len(issues))
	for index, issue := range issues {
		got[index] = issue.Message
	}

	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestCopiedBlocks covers copies with other comments and line breaks inside
// different functions, and what stays silent: equal functions and tests.
func TestCopiedBlocks(t *testing.T) {
	t.Parallel()

	steps := strings.Repeat("    total = combine(total, item, 1)\n", 6)
	noted := strings.Replace(steps, "\n", "  # note\n\n", 1)

	assertScriptMessages(t, checkCopiedBlocks, map[string]string{
		"a.py":      "def one(item):\n    total = 0\n" + steps + "    return total\n",
		"b.py":      "def two(item, total):\n" + noted + "    total += 1\n    return total\n",
		"c.py":      "def same(item):\n    x = 1\n" + strings.ReplaceAll(steps, "1", "2"),
		"d.py":      "def equal(item):\n    x = 1\n" + strings.ReplaceAll(steps, "1", "2"),
		"test_a.py": "def test_one(item, total):\n" + steps,
	}, []string{"lines 3-8 of one are the same as in two in b.py:2"})
}

// TestUnusedRustFunctions covers names that only look used, such as a method
// that shares its name with a function, and callers that syntax cannot see.
func TestUnusedRustFunctions(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		cargoManifest:          "[workspace.package]\npublish = false\n",
		"private/Cargo.toml":   "[package]\npublish.workspace = true\n",
		"published/Cargo.toml": "[package]\nname = \"published\"\n",
		"published/lib.rs":     "pub fn open_to_all() {}\n",
		"private/lib.rs": "impl Entry {\n" +
			"    pub fn expired(&self) -> bool { self.expired }\n" +
			"    pub fn chained(&self) {}\n    pub fn by_path(&self) {}\n    pub fn in_macro(&self) {}\n}\n" +
			"#[no_mangle]\npub fn exported() {}\npub fn parse_day() {}\npub fn passed() {}\n" +
			"pub fn idle() { idle_helper() }\npub(crate) fn idle_helper() {}\n",
		"private/main.rs": "#[serde(deserialize_with = \"parse_day\")]\nstruct A;\n" +
			"fn expired() {}\nfn main() {\n    expired();\n    entry.chained::<u8>();\n" +
			"    each(Entry::by_path);\n    each(passed);\n    println!(\"idle {}\", entry.in_macro());\n}\n",
	}, []string{
		`public function "expired" is never used`,
		`public function "idle" is never used`,
	})
}

const (
	cargoManifest   = "Cargo.toml"
	privateManifest = "[package]\npublish = false\n"
)

// TestRustSignatures covers calls that syntax can misread: a name with two
// meanings, a function passed as a value, a library method of the same name, test modules in their own file,
// equal constant names in two files, and a file the parser cannot read.
func TestRustSignatures(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		cargoManifest: privateManifest,
		"lib.rs": "#[cfg(test)]\nmod helpers;\n" +
			"fn fixed(kind: Kind, text: &str) {}\nfn retry(limit: u32) {}\n" +
			"fn draw(loud: bool, tall_only: bool) {}\nfn per_file(size: usize) {}\n" +
			"fn passed(limit: u32) {}\nfn unread(limit: u32) {}\n" +
			"impl C { fn count(&self) -> Result<u32, Error> { Ok(1) } }\nfn flush() -> u32 { 1 }\nfn stored() -> u32 { 1 }\n" +
			"fn alias() -> io::Result<()> { Ok(()) }\nfn built(&mut self) -> &mut Self { self }\n" +
			"impl A { fn twice(&self, n: u32) {} }\nimpl B { fn twice(&self, n: u32) {} }\n" +
			"impl Show for A { fn shown(&self, n: u32) {} }\n",
		"main.rs": "fn main() {\n    fixed(Kind::A, name);\n    fixed(Kind::A, \"b\");\n    retry(3);\n" +
			"    draw(true, true);\n    assert!(draw(false, false));\n    per_file(SIZE);\n" +
			"    passed(1);\n    passed(1);\n    each(passed);\n    unread(1);\n    unread(1);\n" +
			"    a.count()?;\n    let _ = A::count(&a).unwrap();\n    stored();\n    alias()?;\n    b.built();\n    out.flush();\n" +
			"    a.twice(1);\n    b.twice(1);\n    a.shown(1);\n    a.shown(1);\n}\n",
		"other.rs":   "fn main() { per_file(SIZE) }\n",
		"helpers.rs": "fn check() { retry(9); assert_eq!(stored(), 1); }\nfn helper(n: u32) {}\nfn b() { helper(1); helper(1) }\n",
		"broken.rs":  "fn x() { unread(2) \n",
	}, []string{
		`parameter "kind" of "fixed" always receives Kind::A across production and test calls. ` +
			`Simplify the signature and its callers including main.rs:2`,
		`parameter "limit" of "retry" always receives 3 in production. A test passes 9. ` +
			`Check whether the option belongs in the production API`,
		`function "draw" has bool mode parameter "loud" called with boolean literals`,
		`result of "count" is never read by production or test callers. Discarded in main.rs:13`,
		`result of "stored" is used by a test but no production caller reads it. Discarded in main.rs:15`,
	})
}

func TestRustConditions(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		cargoManifest: privateManifest,
		"main.rs": "fn main() { outer(q); pick(Some(3), 5); pick(Some(q), 7); deep(Some(1)); log(code(q)); }\n" +
			"fn outer(q: &[u32]) { if !q.is_empty() { inner(q); inner(&q); } }\n" +
			"fn inner(q: &[u32]) { if q.is_empty() { return; } log(1); }\n" +
			"fn pick(limit: Option<u32>, size: u32) {\n    if limit.is_none() && ready() { log(1); }\n" +
			"    if size > 0 { log(2); }\n    if size > 6 { log(3); }\n}\n" +
			"fn deep(a: Option<u32>) { if a.is_some() { log(1); } }\n" +
			"fn code(a: u32) -> u32 { log(a); if a > 2 { return 7; } 7 }\n",
		"tests/all.rs": "#[test]\nfn all() { main(); deep(None); }\n",
	}, []string{
		`condition "q.is_empty()" is always false here; every caller of "inner" guarantees it, such as main.rs:2`,
		`condition "limit.is_none()" is always false here; every caller of "pick" guarantees it, such as main.rs:1`,
		`condition "size > 0" is always true here; every caller of "pick" guarantees it, such as main.rs:1`,
		`condition "a.is_some()" in "deep" is true for production calls and false for a test at tests/all.rs:2`,
		`result of "code" is always 7 on normal return. Preserve the work and simplify callers including main.rs:1`,
	})
}

func TestRustFields(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		cargoManifest: privateManifest,
		"types.rs": "struct Opt { limit: Option<u32>, tested: bool, used: u32, lock: Mutex<u32> }\n" +
			"fn make() -> Opt { Opt { limit: None, tested: false, used: 3, lock: Mutex::default() } }\n" +
			"fn read(o: &Opt) { log(o.limit, o.tested, o.used, o.lock); }\n" +
			"struct Queue { items: Vec<u32>, kept: u32 }\n" +
			"impl Queue { fn add(&mut self) { self.kept += 1; self.items.push(2); } }\n" +
			"fn push(q: &mut Queue) { q.items.push(1); }\nfn clear(q: &mut Queue) { q.items = vec![]; }\n" +
			"fn main() { read(&make()); push(q); clear(q); }\n",
		"tests/all.rs": "#[test]\nfn all() { let o = Opt { tested: true, ..make() }; read(&o); push(q); q.add(); }\n",
	}, []string{
		`field "Opt.limit" always has the zero value in production. Remove the field and the code that reads it`,
		`field "Opt.tested" always has the zero value in production. Only tests give it another value`,
		`fields of Queue are changed outside it (fields: items; functions: clear, push)`,
	})
}

// TestScriptCallers covers calls that syntax can misread: a function passed
// on, objects and components as arguments, and names that tests alone load.
func TestScriptCallers(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		"package.json":      "{\"private\": true}",
		"open/package.json": "{\"version\": \"1.0.0\"}",
		"open/api.ts":       "export function open(kind: string) { log(kind); }\nopen('a');\nopen('a');\n",
		"lib.tsx": "interface Opts { limit?: number; hook?: string; given?: string; parsed?: string }\n" +
			"export function start(id: string, { limit, given }: Opts, now = Date.now()) { log(limit, given, now); }\n" +
			"export function read(o: Opts) { log(o.limit, o.hook, o.given, o.parsed); }\n" +
			"function draw(loud: boolean, size?: number) { if (size === undefined) log(loud); }\n" +
			"export const Row = ({ label, wide = false }) => <p title={label}>{wide}</p>;\n" +
			"export function each(v: string) { log(v); }\nexport function bound(v: string) { log(v); }\n" +
			"function save(v: string) { log(v); return v + 1; }\nfunction send(v: string) { log(v); return post(v); }\n" +
			"export function code(v: number[]) { log(v); if (v.length > 2) return 7; return 7; }\n",
		"main.tsx": "import * as lib from './lib';\nlib.start(a, { limit: 1, given: b });\nlib.start(b, { limit: 2, given: b });\n" +
			"lib.read({ limit: 3, given: b, parsed: c });\ndraw(true);\ndraw(false);\n" +
			"const rows = [<Row label=\"x\" />, <Row label={y} />];\nlist.map(each);\neach('a');\neach('a');\n" +
			"bound('a');\nbound('a');\nbound.call(null, x);\nsave(x);\nsave(y);\nvoid send(x);\nsend(y);\nlog(code(v));\n",
		"tests/run.ts": "import { read } from '../lib';\nread({ hook: 'x' });\n",
	}, []string{
		`parameter "now" of "start" always receives Date.now() across production and test calls. ` +
			`Simplify the signature and its callers including main.tsx:2`,
		`function "draw" has bool mode parameter "loud" called with boolean literals`,
		`parameter "size" of "draw" always receives undefined across production and test calls. ` +
			`Simplify the signature and its callers including main.tsx:5`,
		`parameter "wide" of "Row" always receives false across production and test calls. ` +
			`Simplify the signature and its callers including main.tsx:7`,
		`result of "save" is never read by production or test callers. Discarded in main.tsx:14`,
		`result of "code" is always 7 on normal return. Preserve the work and simplify callers including main.tsx:18`,
		`field "Opts.hook" always has the zero value in production. Only tests give it another value`,
	})
}

func TestPythonCallers(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		"app/core.py": "@dataclass\nclass Opts:\n    size: int\n    hook: str | None = None\n    never: int = 0\n" +
			"    late: int = 0\n    items: list[int] = field(default_factory=list)\n\n" +
			"def run(o: Opts):\n    o.late = 3\n    inner(o, loud=True)\n    inner(o, loud=False)\n\n" +
			"def inner(o, loud: bool):\n    log(o, loud)\n\n@route('/x')\ndef page(kind):\n    log(kind)\n\n" +
			"def limit(n: int, kind=None):\n    if n > 5:\n        return 1\n    if kind is None:\n        return 2\n    return n\n\n" +
			"def setup(a) -> bool:\n    log(a)\n    return bool(a)\n",
		"app/cli.py": "from app.core import Opts, limit, page, run\n\nclass Screen(Base):\n    def draw(self):\n        self.setup()\n\ndef unreached():\n    helper()\n\ndef helper():\n    log(1)\n\n" +
			"run(Opts(a))\nrun(Opts(b))\npage('a')\npage('a')\nlog(limit(1), limit(2))\n" +
			"if __name__ == '__main__':\n    unreached()\n",
		"tests/test_core.py": "from app.core import Opts, limit, run\n\ndef test_run():\n    run(Opts(1, hook='x'))\n    assert limit(9) == 1\n    screen.setup()\n",
	}, []string{
		`production function "unreached" has no path from a test. This group contains 2 functions. ` +
			`Add a test that requires the behavior or remove the unsupported path`,
		`field "Opts.hook" always has its default None in production. Only tests give it another value`,
		`field "Opts.never" always has its default 0 in production. Remove the field and the code that reads it`,
		`parameter "kind" of "limit" always receives None across production and test calls. ` +
			`Simplify the signature and its callers including app/cli.py:17`,
		`condition "n > 5" in "limit" is false for production calls and true for a test at tests/test_core.py:5`,
	})
}

func TestScriptModulePaths(t *testing.T) {
	t.Parallel()

	assertScriptMessages(t, checkAcrossFiles, map[string]string{
		"run.test.ts": `import { kinds } from "./(lib)/index.ts";
import { render } from "./render";
render(kinds);`,
		"(lib)/index.ts": `function register() { return makeKind(); }
export const kinds = register();`,
		"other/index.ts": `function unrelated() { log(1); }
unrelated();`,
		"render.ts": `const root = new URL("./app/", import.meta.url);
const assets = new URL("./assets/", import.meta.url);
const one = require(fileURLToPath(new URL("only.tsx", assets)));
const list = new Bun.Glob("**/*.tsx").scanSync(fileURLToPath(assets));
const load = (file: string) => require(fileURLToPath(new URL(file, root)));
const files = new Bun.Glob("**/*.tsx").scanSync(fileURLToPath(root));
export function render() { Array.from(files, load); }`,
		"app/chat/[id].tsx": `export default function Screen() { return <Notice />; }`,
		"src/notice.tsx":    `export function Notice() { return <p />; }`,
		"assets/view.tsx": `function asset() { log(2); }
asset();`,
		"app/skip.ts": `function skipped() { log(3); }
skipped();`,
	}, []string{
		`production function "asset" has no path from a test. Add a test that requires the behavior or remove the unsupported path`,
		`production function "skipped" has no path from a test. Add a test that requires the behavior or remove the unsupported path`,
		`production function "unrelated" has no path from a test. Add a test that requires the behavior or remove the unsupported path`,
	})
}
