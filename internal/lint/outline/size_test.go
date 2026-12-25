package outline

import (
	"fmt"
	"reflect"
	"testing"
)

func TestFunctionSizeCountsSwitchesReusedDefsAndFindsMovableClosures(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		src        string
		statements int
		movable    []StatementBlock
	}{
		{
			name: "table.ts",
			src: `export function label(kind: number): string {
  switch (kind) {
    case 1:
      return 'one'
    case 2:
      return 'two'
    default:
      return 'many'
  }
}
`,
			// One switch, three cases, the longest case one statement.
			statements: 5,
		},
		{
			name: "gaze.ts",
			src: `export function track(target: Element) {
  let release = 0
  const pick = (node: Element | null) => {
    if (!node) return null
    return node.closest('a')
  }
  const look = () => {
    release = 1
  }
  look()
  return pick(target)
}
`,
			statements: 9,
			movable:    []StatementBlock{{Line: 3, Statements: 3}},
		},
		{
			name: "gaze.py",
			src: `def track(target):
    release = 0

    def pick(node):
        if node is None:
            return None
        return node.parent

    def look():
        return release

    return pick(target), look()
`,
			statements: 8,
			movable:    []StatementBlock{{Line: 4, Statements: 3}},
		},
		{
			// A def passed as a callback or called twice counts apart; one
			// called once still counts toward its function.
			name: "fill.py",
			src: `def fill(rows):
    def candidates(slot):
        found = slot.split()
        return found

    def label(row):
        name = row.name
        return name

    def tidy(row):
        text = row.text
        return text

    run(rows, candidates)
    return [label(rows[0]), label(rows[1]), tidy(rows[2])]
`,
			statements: 7,
			movable:    []StatementBlock{{Line: 10, Statements: 2}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			file, err := Parse(test.name, []byte(test.src))
			if err != nil {
				t.Fatal(err)
			}

			fn := file.Funcs[0]
			if fn.Statements != test.statements || !reflect.DeepEqual(fn.Movable, test.movable) {
				t.Fatalf("%s: statements = %d, movable = %v; want %d, %v",
					fn.Name, fn.Statements, fn.Movable, test.statements, test.movable)
			}
		})
	}
}

func TestParseRecordsSplitHelpers(t *testing.T) {
	t.Parallel()

	const crate = `pub fn run(x: u8, y: u8) -> u8 {
    let z = shared(x);
    step(x, z) + shared(y) + Self::tidy(y)
}
fn step(a: u8, b: u8) -> u8 { a + b }
fn shared(a: u8) -> u8 { a }
pub fn open(a: u8) -> u8 { a }
impl K {
    fn tidy(a: u8) -> u8 { a }
}
impl Trait for K {
    fn required(&self) {}
}
#[cfg(test)]
mod tests {
    fn fixture() -> u8 { 1 }
    #[test]
    fn works() { open(fixture()); }
}
`

	for _, test := range []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "steps.ts",
			src: `const tiny = (a) => a + 1;
function step(a, b) { return tiny(a) + b; }
function shared(a) { return a; }
export function run(x, y) {
  const z = shared(x)
  return step(x, z) + shared(y)
}
`,
			want: []string{"1 step passes 1", "2 run passes 2"},
		},
		{name: "lib.rs", src: crate, want: []string{"5 run passes 2", "9 run passes 1"}},
		// A child module in another file can call them too.
		{name: "parent.rs", src: "mod child;\n" + crate},
	} {
		file, err := Parse(test.name, []byte(test.src))
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, helper := range file.SplitHelpers {
			got = append(
				got,
				fmt.Sprintf("%d %s passes %d", helper.Pos.Line, helper.CallerName, helper.Passed),
			)
		}

		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: split helpers = %q, want %q", test.name, got, test.want)
		}
	}
}
