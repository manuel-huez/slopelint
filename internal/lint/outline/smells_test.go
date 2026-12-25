package outline

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestParseSmells(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "merge.ts",
			src: `function f(a, b) {
  if (a) { g(); } else { g(); }
  if (a) { const x = 1; g(x); } else { const x = 1; g(x); }
  if (a) { return 1; } else if (b) return 1; else { h(); }
  if (a) g(); else if (b) h(); else h();
  if (a) { g(); } else { g(); /* why */ }
}
function s(v) {
  switch (v) {
    case 1: g(); break;
    case 2: g(); break;
    case 3: g();
    case 4: g();
    case 5:
    default: return 0;
  }
}
`,
			want: []string{
				"2 control_flow_merge if and else branches are identical",
				`4 control_flow_merge branch "b" has identical body as previous branch "a"`,
				`5 redundant_condition condition "a" is always false here; line 4 already decides it`,
				`6 redundant_condition condition "a" is always false here; line 4 already decides it`,
				`11 control_flow_merge switch case "2" has identical body as previous case "1"`,
			},
		},
		{
			name: "merge.py",
			src: `def f(a, b):
    if a:
        g()
    else:
        g()
    if a:
        return 1
    elif b:
        return 1
    elif a and b:
        return 2
    # c needs no work either
    elif c:
        return 2
    if a:
        g()
    else:
        # why
        g()
    if a:
        g("[%s] / %s\n")
    else:
        g("%s / [%s]\n")
`,
			want: []string{
				"2 control_flow_merge if and else branches are identical",
				`8 control_flow_merge branch "b" has identical body as previous branch "a"`,
				`10 redundant_subexpression condition "a" is always false here; line 6 already decides it`,
				`10 redundant_subexpression condition "b" is always false here; line 8 already decides it`,
				`15 redundant_condition condition "a" is always false here; line 6 already decides it`,
			},
		},
		{
			name: "normalize.rs",
			src: `fn f(a: &str, b: Option<&str>, mut c: String) -> String {
    if a.trim().is_empty() {
        return a.trim().to_owned();
    }
    match b {
        Some(b) => b.trim().to_owned(),
        None => {
            let d = c.trim().to_owned();
            c.push_str("x");
            d + c.trim()
        }
    }
}
fn g(a: Kind, b: &str) {
    match a {
        Kind::A => h(b.trim()),
        Kind::B => h(b.trim()),
    }
    let x = b.trim();
    let b = next();
    h(b.trim());
}
`,
			want: []string{`3 normalization_ceremony "a.trim()" is computed multiple times in this function`},
		},
		{
			name: "guards.ts",
			src: `function f(a, b, c) {
  if (a === 1) return null;
  if (!b || c == null) { return null; }
  return null;
}
function g(a) {
  if (a.length > 0) return null;
  return null;
}
function h(a) {
  if (a) return;
  return;
}
function k(a) {
  if (a == 2) return 1;
  if (a) return 2;
  return 2;
}
function t(a) {
  if (a === 1) return "x";
  return "x";
}
function s(a) {
  if (a === "x") return 0;
  if (a === ` + "`${a}`" + `) return 0;
  return 0;
}
function m(a) {
  if (a) return;
  // reason
  if (a < 3) return;
  return;
}
`,
			want: []string{
				`2 control_flow_merge 2 guard return(s) duplicate following return "return null"`,
				`11 control_flow_merge 1 guard return(s) duplicate following return "return"`,
				`16 control_flow_merge 1 guard return(s) duplicate following return "return 2"`,
				`20 control_flow_merge 1 guard return(s) duplicate following return "return \"x\""`,
			},
		},
		{
			name: "guards.py",
			src: `def f(a, b):
    if a is None or not b:
        return None
    if a == 1:
        return None
    return None


def h(a):
    if a == f"{a}":
        return None
    if a == " is ":
        return None
    return None


def g(a, b):
    if a in b:
        return None
    if a.x:
        return None
    if a > b:
        return None
    return None
`,
			want: []string{
				`2 control_flow_merge 2 guard return(s) duplicate following return "return None"`,
				`12 control_flow_merge 1 guard return(s) duplicate following return "return None"`,
			},
		},
		{
			name: "bools.ts",
			src: `function f(a, b) {
  if (a > b) { return true; } else { return false; }
}
function g(a) {
  if (a) return false;
  return true;
}
function h(a) {
  if (a.ok) return true;
  return false;
}
function k(a) {
  if (a) { x.y = true; } else { x.y = false; }
  if (a) { return true; } else { return true; }
  if (a) { f().y = true; } else { f().y = false; }
}
`,
			want: []string{
				`2 boolean_ceremony if returns boolean literals; replace with "return a > b"`,
				`5 boolean_ceremony if returns boolean literals; replace with "return !(a)"`,
				`9 boolean_ceremony if returns boolean literals; replace with "return Boolean(a.ok)"`,
				`13 boolean_ceremony if assigns boolean literals; replace with "x.y = Boolean(a)"`,
				"14 control_flow_merge if and else branches are identical",
				`15 redundant_condition condition "a" is always false here; line 14 already decides it`,
			},
		},
		{
			name: "bools.py",
			src: `def f(a, b):
    if a is None:
        return True
    else:
        return False


def g(a):
    if a == 1:
        return True
    return False


def h(a):
    if not a:
        return False
    return True


def k(a):
    if a:
        # why
        return True
    return False
`,
			want: []string{
				`2 boolean_ceremony if returns boolean literals; replace with "return a is None"`,
				`9 boolean_ceremony if returns boolean literals; replace with "return bool(a == 1)"`,
				`15 boolean_ceremony if returns boolean literals; replace with "return bool(a)"`,
			},
		},
		{
			name: "pyramid.ts",
			src: `function f(a, b) {
  g();
  if (a) {
    if (b) {
      h();
    }
  }
}
function r(a, b) {
  if (a) {
    if (b) {
      return 1;
    }
  }
  return 2;
}
const c = (a, b) => {
  if (a) { if (b) { h(); } else { g(); } }
};
`,
			want: []string{
				"3 control_flow_pyramid nested if pyramid has 2 levels at function end",
			},
		},
		{
			name: "pyramid.py",
			src: `def f(a, b):
    if a:
        if b:
            h()


def g(a, b):
    if a:
        if b:
            yield 1
`,
			want: []string{
				"2 control_flow_pyramid nested if pyramid has 2 levels at function end",
			},
		},
		{
			name: "facts.rs",
			src: `fn known(v: &[u32], o: Option<u32>, n: u32, x: f64) -> u32 {
    if v.is_empty() || o.is_none() { return 0; }
    if v.len() > 0 { log(1); }
    if n > 1 && o.is_some() { log(2); }
    if n >= 5 { return 1; }
    while n < 5 { step(); }
    if x < 0.0 { return 2; }
    if x >= 0.0 { log(3); }
    3
}
impl S {
    fn changed(&mut self, mut v: Vec<u32>) {
        if self.items.is_empty() || v.is_empty() { return; }
        self.items.pop();
        v.pop();
        if self.items.is_empty() || v.is_empty() { log(4); }
        if self.rx.is_empty() { return; }
        if self.rx.is_empty() { log(5); }
        let Some(n) = self.n else { return; };
        if self.n.is_none() { log(6); }
        self.reset();
        if self.n.is_none() { log(7); }
    }
}
struct S { items: Vec<u32>, rx: Receiver<u32>, n: Option<u32> }
`,
			want: []string{
				`20 redundant_condition condition "self.n.is_none()" is always false here; line 19 already decides it`,
				`3 redundant_condition condition "v.len() > 0" is always true here; line 2 already decides it`,
				`4 redundant_subexpression condition "o.is_some()" is always true here; line 2 already decides it`,
				`6 redundant_condition condition "n < 5" is always true here; line 5 already decides it`,
			},
		},
		{
			name: "branches.rs",
			src: `fn copy(v: &[u32]) -> Vec<u32> { if v.is_empty() { return Vec::new(); } v.iter().map(|x| x + 1).collect() }
fn any(v: &[u32]) -> bool { if v.is_empty() { return false; } v.iter().any(|x| *x > 1) }
fn all(v: &[u32]) -> bool { if v.is_empty() { return false; } v.iter().all(|x| *x > 1) }
fn same(n: u32) -> u32 { if n == 3 { return 3; } n }
fn map(v: Option<u32>) -> Option<u32> { if v.is_none() { return None; } v.map(|x| x + 1) }
fn then(v: Option<u32>) -> Option<u32> { if v.is_none() { return Some(1); } v.map(|x| x + 1) }
fn each(v: &[u32]) { if v.is_empty() { return; } for x in v { log(x); } }
fn mean(v: &[u32]) -> f64 { if v.is_empty() { return 0.0; } v.iter().sum::<f64>() / v.len() as f64 }
fn guard(a: bool) -> u32 { if a { return 4; } 4 }
fn add(a: &mut Vec<u32>, b: Vec<u32>) { if !b.is_empty() { a.extend(b); } log(a); }
`,
			want: []string{
				`1 redundant_branch when "v.is_empty()" holds, "v.iter().map(|x| x + 1).collect()" already gives Vec::new(), so this check changes nothing`,
				`10 append_ceremony the check before extend is redundant; it adds nothing when b is empty`,
				`2 redundant_branch when "v.is_empty()" holds, "v.iter().any(|x| *x > 1)" already gives false, so this check changes nothing`,
				`4 redundant_branch when "n == 3" holds, "n" already gives 3, so this check changes nothing`,
				`5 redundant_branch when "v.is_none()" holds, "v.map(|x| x + 1)" already gives None, so this check changes nothing`,
				`7 range_ceremony the return for an empty v is redundant; the loop does nothing then and ends the function`,
				`9 redundant_guard this check returns "4", and so does the code after it. Keep any effect of the condition`,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assertSmells(t, test.name, test.src, test.want)
		})
	}
}

// TestScriptFacts covers calls and assignments that end what a condition
// proved, and checks of lists that can be None or undefined.
func TestScriptFacts(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "facts.ts",
			src: `function f(v: number[], x: string | null, o: Box) {
  if (v.length === 0) return 0;
  if (v.length > 0 && x) g();
  v.pop();
  if (v.length > 0) g();
  if (x == null) { return 1; }
  const y = x ?? "none";
  if (o.ready) return 2;
  g();
  if (o.ready) return y;
  if (o.kind === "a" || o.kind === "b") return o.kind === "c";
  let n = next();
  if (!n) return 3;
  each(() => { if (n) g(); });
  n = next();
  if (n) return x == null ? 1 : 2;
  return 5;
}
let stop = false;
export async function run(s: Signal) {
  if (stop || s.aborted) return;
  await g();
  if (stop || s.aborted) return;
  const text = s.name.trim();
  each((name) => name.trim() || s.name.trim());
  while (text) { if (text) g(); }
}
export const cancel = () => { stop = true; };
function same(v: number[], a: number[], k: string) {
  if (k === "x") { return "x"; }
  return k;
}
function empty(v: number[]) { if (!v.length) { return []; } return v.filter(Boolean).map(g); }
function maybe(v?: number[]) { if (!v?.length) { return []; } return v.map(g); }
function first(v: number[]) { if (v.length === 0) { return null; } return v[0]; }
function add(a: number[], b: number[]) { if (b.length) { a.push(...b); } g(a); }
function walk(b: number[]) { if (b.length === 0) return; for (const x of b) g(x); }
`,
			want: []string{
				`3 redundant_subexpression condition "v.length > 0" is always true here; line 2 already decides it`,
				`7 redundant_subexpression condition "x ?? \"none\"" is always false here; line 6 already decides it`,
				`16 redundant_condition condition "x == null" is always false here; line 6 already decides it`,
				`25 normalization_ceremony "s.name.trim()" is computed multiple times in this function`,
				`26 redundant_condition condition "text" is always true here; line 26 already decides it`,
				`30 redundant_branch when "k === \"x\"" holds, "k" already gives "x", so this check changes nothing`,
				`33 redundant_branch when "!v.length" holds, "v.filter(Boolean).map(g)" already gives [], so this check changes nothing`,
				`36 append_ceremony the check before push is redundant; it adds nothing when b is empty`,
				`37 range_ceremony the return for an empty b is redundant; the loop does nothing then and ends the function`,
			},
		},
		{
			name: "facts.py",
			src: `def f(v: list[int], x: str | None, box):
    if not v:
        return 0
    if len(v) > 0 and x is not None:
        g(x if x else 1)
    v.pop()
    if v:
        g()
    if x == "a":
        return x == "b"
    if box.item is None:
        box.load()
    if box.item is None:
        return 1
    if box.item is not None:
        return 2
    for x in v:
        if x:
            g()
    if 1 < x < 3:
        g()
    names = [n.strip() for n in x.split() if n.strip()]
    return names, [n.strip() for n in v]


def total(v: list[int]) -> int:
    if not v:
        return 0
    return sum(n * 2 for n in v)


def unsure(v: list[int] | None, w):
    if not v:
        return []
    return [n for n in v]


def loose(w):
    if not w:
        return []
    return [n for n in w]


def merge(a: list[int], b: list[int]):
    if b:
        a.extend(b)
    if len(b) > 0:
        for item in b:
            g(item)


def many():
    return 1, 2, 3, 4
`,
			want: []string{
				`4 redundant_subexpression condition "len(v) > 0" is always true here; line 2 already decides it`,
				`10 redundant_subexpression condition "x == \"b\"" is always false here; line 9 already decides it`,
				`15 redundant_condition condition "box.item is not None" is always true here; line 13 already decides it`,
				`22 normalization_ceremony "n.strip()" is computed multiple times in this function`,
				`27 redundant_branch when "not v" holds, "sum(n * 2 for n in v)" already gives 0, so this check changes nothing`,
				`45 append_ceremony the check before extend is redundant; it adds nothing when b is empty`,
				`47 range_ceremony the check before the loop over b is redundant; the loop does nothing when it is empty`,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assertSmells(t, test.name, test.src, test.want)
		})
	}
}

func assertSmells(t *testing.T, name, src string, want []string) {
	t.Helper()

	file, err := Parse(name, []byte(src))
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, smell := range file.Smells {
		got = append(
			got,
			fmt.Sprintf("%d %s %s", smell.Pos.Line, smell.Kind, smell.Message),
		)
	}

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", lines(got), lines(want))
	}
}

func lines(items []string) string {
	return "  " + strings.Join(items, "\n  ") + "\n"
}

// TestParseKeepsMergesThatLoseMeaning checks that switch cases with their
// own comments stay apart and that the last of a run of guards is not folded
// into the return.
func TestParseKeepsMergesThatLoseMeaning(t *testing.T) {
	t.Parallel()

	for name, src := range map[string]string{
		"guards.ts": `function ok(v) {
  switch (v) {
    case 1: return false; // too small
    case 2: return false; // too big
    default: return true;
  }
}
function valid(a, b) {
  if (a) { return false; }
  if (b) { return false; }
  return true;
}
`,
		"guards.py": `def valid(a, b):
    if a:
        return False
    if b:
        return False
    return True
`,
	} {
		file, err := Parse(name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}

		for _, smell := range file.Smells {
			if smell.Kind == "control_flow_merge" || smell.Kind == "boolean_ceremony" {
				t.Errorf("%s: unexpected %s: %s", name, smell.Kind, smell.Message)
			}
		}
	}
}
