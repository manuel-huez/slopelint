package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBehaviorCloneReportsBlocksOnlyWhenMergingSavesStatements(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, source, want, absent string
	}{{
		name: "two copies of three statements",
		source: "package sample\n\n" + `func reportA(a, b int) {
	println("a")
	sum := a + b
	diff := a - b
	println(sum, diff, sum*diff)
}

func reportB(a, b int) {
	println("b")
	sum := a + b
	diff := a - b
	println(sum, diff, sum*diff)
}
`,
		absent: "behavior block in",
	}, {
		name: "four short copies",
		source: "package sample\n\n" + `func trainArgs(start, end string) []string {
	args := []string{"train"}
	if start != "" {
		args = append(args, "--start", start)
	}
	if end != "" {
		args = append(args, "--end", end)
	}
	return args
}

func backtestArgs(start, end string) []string {
	args := []string{"backtest", "--fast"}
	if start != "" {
		args = append(args, "--start", start)
	}
	if end != "" {
		args = append(args, "--end", end)
	}
	return args
}

func sweepArgs(start, end string) []string {
	args := make([]string, 0, 4)
	if start != "" {
		args = append(args, "--start", start)
	}
	if end != "" {
		args = append(args, "--end", end)
	}
	return args
}

func plainArgs(start, end string) []string {
	var args []string
	if start != "" {
		args = append(args, "--start", start)
	}
	if end != "" {
		args = append(args, "--end", end)
	}
	return args
}
`,
		want: `behavior block in "plainArgs" duplicates block in "trainArgs"`,
	}, {
		name: "break inside a loop of the block",
		source: `package sample

func sumA(values []int) {
	println("a")
	total := 0
	for _, v := range values {
		if v < 0 {
			break
		}
		total += v
	}
	count := len(values)
	limit := count * 2
	println(total, count, limit)
}

func sumB(values []int) {
	if len(values) == 0 {
		return
	}
	total := 0
	for _, v := range values {
		if v < 0 {
			break
		}
		total += v
	}
	count := len(values)
	limit := count * 2
	println(total, count, limit)
}
`,
		want: `behavior block in "sumB" duplicates block in "sumA"`,
	}, {
		name: "error checked after the block",
		source: "package sample\n\nimport \"fmt\"\n\n" + `func parse(x int) (int, error) {
	if x < 0 {
		return 0, fmt.Errorf("negative %d", x)
	}
	return x, nil
}

func loadA(x int) (int, error) {
	a, err := parse(x)
	if err != nil {
		return 0, err
	}
	b, err := parse(a * 2)
	if err != nil {
		return 0, fmt.Errorf("load a: %w", err)
	}
	return b, nil
}

func loadB(x int) (int, error) {
	a, err := parse(x)
	if err != nil {
		return 0, err
	}
	b, err := parse(a * 2)
	if err != nil {
		return 0, fmt.Errorf("load b: %w", err)
	}
	return b + 1, nil
}

func loadC(x int) (int, error) {
	a, err := parse(x)
	if err != nil {
		return 0, err
	}
	b, err := parse(a * 2)
	if err != nil {
		return 0, fmt.Errorf("load c: %w", err)
	}
	return b + 2, nil
}
`,
		want: `behavior block in "loadB" duplicates block in "loadA"`,
	}, {
		name: "slice of a local array",
		source: `package sample

import "sort"

func keysA(m map[string]string) {
	var inline [8]string
	keys := inline[:0]
	if len(m) > len(inline) {
		keys = make([]string, 0, len(m))
	}
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	println(len(keys))
}

func keysB(m map[string]string) {
	var inline [8]string
	keys := inline[:0]
	if len(m) > len(inline) {
		keys = make([]string, 0, len(m))
	}
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	println(keys[0])
}

func keysC(m map[string]string) {
	var inline [8]string
	keys := inline[:0]
	if len(m) > len(inline) {
		keys = make([]string, 0, len(m))
	}
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		println(key)
	}
}
`,
		want: `duplicates block in "keysA" at sample.go:8`,
	}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tmp := newTestModule(t)
			writeFile(t, filepath.Join(tmp, "sample.go"), test.source)

			joined := joinMessages(lintInDir(t, tmp))
			if !strings.Contains(joined, test.want) ||
				test.absent != "" && strings.Contains(joined, test.absent) {
				t.Fatalf("want %q and not %q, got:\n%s", test.want, test.absent, joined)
			}
		})
	}
}
