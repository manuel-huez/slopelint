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
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			file, err := Parse(test.name, []byte(test.src))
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
			slices.Sort(test.want)

			if !slices.Equal(got, test.want) {
				t.Errorf("got:\n%s\nwant:\n%s", lines(got), lines(test.want))
			}
		})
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
