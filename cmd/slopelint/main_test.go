package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	allPackages     = "./..."
	cacheDisabled   = "-cache=false"
	jsonFlag        = "-json"
	closedWorldFlag = "-closed-world"
)

func TestAnalysisDriverRequested(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "json", args: []string{jsonFlag, allPackages}, want: false},
		{name: "double dash json", args: []string{"--json", allPackages}, want: false},
		{name: "test value", args: []string{"-test=false", allPackages}, want: true},
		{name: "context", args: []string{"-c=2", allPackages}, want: true},
		{name: "fix", args: []string{"-fix", allPackages}, want: true},
		{name: "diff", args: []string{"-diff", allPackages}, want: true},
		{name: "legacy source", args: []string{"-source", allPackages}, want: true},
		{name: "legacy tags", args: []string{"-tags=integration", allPackages}, want: true},
		{name: "profile", args: []string{"-cpuprofile=cpu.out", allPackages}, want: true},
		{name: "debug", args: []string{"-debug=f", allPackages}, want: true},
		{name: "unitchecker config", args: []string{"vet.cfg"}, want: true},
		{name: "standalone", args: []string{closedWorldFlag, allPackages}, want: false},
		{name: "standalone cache", args: []string{cacheDisabled, allPackages}, want: false},
		{name: "standalone version", args: []string{"-version"}, want: false},
		{name: "after separator", args: []string{"--", jsonFlag}, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := analysisDriverRequested(test.args); got != test.want {
				t.Fatalf("analysisDriverRequested(%q) = %t, want %t", test.args, got, test.want)
			}
		})
	}
}

func TestRunStandaloneRejectsUsageErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no patterns", want: "usage: slopelint"},
		{
			name: "partial closed world",
			args: []string{closedWorldFlag, "./internal/..."},
			want: "-closed-world needs the whole module",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stderr strings.Builder

			if code := runStandalone(
				t.Context(),
				test.args,
				io.Discard,
				&stderr,
			); code != exitUsage {
				t.Fatalf("runStandalone exit = %d, want %d", code, exitUsage)
			}

			if !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), test.want)
			}
		})
	}
}

func TestRunStandalonePrintsVersionWithoutPackages(t *testing.T) {
	t.Parallel()

	var stdout strings.Builder

	if code := runStandalone(t.Context(), []string{"-version"}, &stdout, io.Discard); code != 0 {
		t.Fatalf("runStandalone exit = %d, want 0", code)
	}

	if !strings.HasPrefix(stdout.String(), "slopelint ") {
		t.Fatalf("version output = %q, want slopelint prefix", stdout.String())
	}
}

func TestRunStandaloneChecksCurrentPackage(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "off")

	var stderr strings.Builder

	if code := runStandalone(
		t.Context(),
		[]string{cacheDisabled, "."},
		io.Discard,
		&stderr,
	); code != 0 {
		t.Fatalf("runStandalone exit = %d, want 0:\n%s", code, stderr.String())
	}
}

func TestRunStandaloneWritesRepositoryJSON(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "off")

	var (
		stdout strings.Builder
		stderr strings.Builder
	)

	code := runStandalone(t.Context(), []string{cacheDisabled, jsonFlag, "."}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runStandalone exit = %d, want 0:\n%s", code, stderr.String())
	}

	var output struct {
		Issues []standaloneJSONIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &output); err != nil {
		t.Fatalf("decode JSON output: %v\n%s", err, stdout.String())
	}

	if output.Issues == nil {
		t.Fatal("JSON issues must encode as an array")
	}
}

func TestRunStandaloneTestInputs(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "off")
	t.Chdir(t.TempDir())

	for name, content := range map[string]string{
		"go.mod": "module example.com/sample\n\ngo 1.22\n",
		"main.go": `package main
type config struct { manual, live, fixture, disabled bool }
type option struct { live, viaTest, unset, empty bool }

type report struct {
	name string
	empty bool
	flags map[string]bool
	done chan bool
	data []byte
}
var defaults = option{live:true}
var current = report{name:"active"}
func enabled(o option) bool { return o.unset || o.viaTest }
func visit(fn func(bool)) { fn(true) }

func choose(v bool, audit *bool, extra, rank int) int {
	switch rank {
	case 0: return 5
	}
	if v && extra > 0 { return 7 }
	if audit == nil { return 9 }
	if v { return 1 }
	return 0
}

func main() {
	v := config{live: true}
	println(choose(v.live, &v.live, 0, 1), choose(v.manual, new(bool), 0, 2))
	o := defaults
	var printable any = &o
	println(printable, v.manual, v.live, v.fixture, v.disabled, o.viaTest, o.live, o.empty, enabled(o))
	println(current.name, current.empty, len(current.flags), len(current.done), len(current.data))
	visit(func(x bool) { println(x) })
}
`,
		"main_test.go": `package main
import (
 "testing"
 "unsafe"
)

const disabled = false
var testCase = config{fixture: true, disabled: disabled}

func TestManual(t *testing.T) {
	t.Parallel()
	v := config{manual: true, live: true}
	o := option{viaTest: true}
	_ = defaults.unset
	_ = &defaults.unset
	var _ bool = defaults.unset
	_, _ = map[bool]int{}[defaults.unset]
	_ = option{unset:true}
	t.Log(defaults.unset, unsafe.Sizeof(defaults.unset), unsafe.Sizeof(enabled(option{unset:true})))
	if _, ok := current.flags["x"]; ok { t.Fatal("unexpected flag") }
	select { case _ = <-current.done: t.Fatal("early signal"); default: }
	dst := []byte{1}
	_ = copy(dst, current.data)
	if dst[0] != 1 { t.Fatal("unexpected data") }
	if choose(true, new(bool), 0, 1) < 0 || choose(false, new(bool), 0, 1) < 0 { t.Fatal("negative choice") }
	if choose(v.live, nil, 0, 1) != 9 || choose(v.live, &v.live, 2, 1) != 7 ||
	    choose(v.live, nil, 2, 0) != 5 || v.manual != testCase.fixture ||
	    defaults.empty || current.empty || !enabled(o) { t.Fatalf("%v %v", &v, o.viaTest) }
}
`,
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var output, stderr strings.Builder

	// The zero default is observed. The unset field and the missing
	// callback path both block until the second scenario checks them.
	if code := runStandalone(
		t.Context(),
		[]string{closedWorldFlag, allPackages},
		&output,
		&stderr,
	); code != exitIssues {
		t.Fatalf("missing input case exited %d: %s", code, stderr.String())
	}

	text := stderr.String()
	for _, want := range []string{"[error] unassigned_input", `field "option.unset"`,
		"[warning] test_only_input", "[error] untested_path", `production function "visit"`,
		"[error] unasserted_branch", "1 becomes 0", "errors=3 warnings=7"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}

	if strings.Contains(text, `field "option.empty"`) {
		t.Fatalf("reported the observed zero default:\n%s", text)
	}

	const scenario = `package main
import "testing"
func TestEnabled(t *testing.T) {
	t.Parallel()
	if !enabled(option{unset:true}) { t.Fatal("expected explicit activation") }
	if choose(true, new(bool), 0, 1) != 1 || choose(false, new(bool), 0, 1) != 0 { t.Fatal("wrong choice") }
	visit(func(got bool) { if !got { t.Fatal("expected callback to see activation") } })
}
`
	if err := os.WriteFile("enabled_test.go", []byte(scenario), 0o600); err != nil {
		t.Fatal(err)
	}

	output.Reset()
	stderr.Reset()

	args := []string{"-explain-branches", jsonFlag, allPackages}
	if code := runStandalone(t.Context(), args, &output, &stderr); code != 0 {
		t.Fatalf(
			"warnings changed the exit code to %d: %s %s",
			code,
			stderr.String(),
			output.String(),
		)
	}

	checkInputWarnings(t, output.String())
}

func checkInputWarnings(t *testing.T, data string) {
	t.Helper()

	var result struct {
		Issues   []standaloneJSONIssue `json:"issues"`
		Branches struct {
			Modeled int `json:"modeled"`
			Inputs  []struct {
				Field string `json:"field"`
			} `json:"inputs"`
		} `json:"branches"`
	}
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		t.Fatal(err)
	}

	if result.Branches.Modeled == 0 || len(result.Branches.Inputs) != 4 {
		t.Fatalf("missing comparisons or field evidence %+v", result.Branches)
	}

	got := map[string][]string{}

	for _, issue := range result.Issues {
		if issue.Severity != "warning" {
			t.Errorf("expected a warning: %+v", issue)
		}

		got[issue.Kind] = append(got[issue.Kind], issue.Message)
	}

	want := map[string][]string{
		"test_only_guard": {
			`"rank == 0" is false for production calls and true for a call in TestManual`,
			`"extra > 0" is false`,
			`"audit == nil" is false`,
		},
		"test_only_input": {
			"config.manual",
			"config.fixture",
			"option.viaTest",
			"option.unset",
		},
		"test_only_parameter": {`parameter "extra" of "choose" always receives 0 in production`},
	}
	for kind, checks := range want {
		messages := strings.Join(got[kind], "\n")
		if len(got[kind]) != len(checks) {
			t.Errorf("%s count = %d, want %d: %s", kind, len(got[kind]), len(checks), messages)
		}

		for _, expected := range checks {
			if !strings.Contains(messages, expected) {
				t.Errorf("missing %s %q in %s", kind, expected, messages)
			}
		}
	}
}

func TestSimilarityModeAutoDetectsCI(t *testing.T) {
	tests := []struct {
		name     string
		variable string
		value    string
	}{
		{name: "generic", variable: "CI", value: "true"},
		{name: "Cloudflare Workers Builds", variable: "WORKERS_CI", value: "1"},
		{name: "Cloudflare Pages", variable: "CF_PAGES", value: "1"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SLOPELINT_SIMILARITY", "")
			t.Setenv("CI", "")
			t.Setenv("WORKERS_CI", "")
			t.Setenv("CF_PAGES", "")
			t.Setenv(test.variable, test.value)

			mode, err := similarityModeFromEnv()
			if err != nil {
				t.Fatal(err)
			}

			if mode != similarityCI {
				t.Fatalf("similarity mode = %d, want CI", mode)
			}
		})
	}
}

func TestSimilarityModeIgnoresFalseCIMarkers(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "")
	t.Setenv("CI", "false")
	t.Setenv("WORKERS_CI", "0")
	t.Setenv("CF_PAGES", "off")

	mode, err := similarityModeFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	if mode != similarityLocal {
		t.Fatalf("similarity mode = %d, want local", mode)
	}
}

func TestSimilarityModeExplicitLocalOverridesCI(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "local")
	t.Setenv("WORKERS_CI", "1")

	mode, err := similarityModeFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	if mode != similarityLocal {
		t.Fatalf("similarity mode = %d, want local", mode)
	}
}

func TestSimilarityOptionsReadModelAndThreshold(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "local")
	t.Setenv("SLOPELINT_EMBEDDING_MODEL", " custom-model ")
	t.Setenv("SLOPELINT_SIMILARITY_THRESHOLD", "0.95")

	options, err := similarityOptionsFromEnv(false)
	if err != nil || options.EmbeddingModel != "custom-model" || options.Threshold != 0.95 {
		t.Fatalf("options = %+v, err = %v", options, err)
	}

	for _, value := range []string{"high", "0", "1", "NaN"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("SLOPELINT_SIMILARITY_THRESHOLD", value)

			var stderr strings.Builder

			code := runStandalone(t.Context(), []string{cacheDisabled, "."}, io.Discard, &stderr)
			if code != exitFailure ||
				!strings.Contains(stderr.String(), "SLOPELINT_SIMILARITY_THRESHOLD must be") {
				t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
			}
		})
	}
}

// TestRunStandaloneGroupsFindingsByRule checks that a rule's guide prints
// once above its findings, in text and JSON output.
func TestRunStandaloneGroupsFindingsByRule(t *testing.T) {
	t.Setenv("SLOPELINT_SIMILARITY", "off")

	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.com/sample\n\ngo 1.22\n",
		"sample.go": `package sample

func First(a, b, c, d, e, f, g int) int { return a + b + c + d + e + f + g }

func Second(a, b, c, d, e, f, g int) int { return a * b * c * d * e * f * g }
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Chdir(dir)

	var stdout, stderr strings.Builder

	if code := runStandalone(
		t.Context(),
		[]string{cacheDisabled, "./..."},
		&stdout,
		&stderr,
	); code != exitIssues {
		t.Fatalf("exit = %d, want %d:\n%s", code, exitIssues, stderr.String())
	}

	text := stderr.String()

	header := "[error] long_param_list: Functions with over 6 parameters, " +
		"not counting Python parameters with defaults (2)\n  Fix: "
	if strings.Count(text, header) != 1 ||
		!strings.Contains(text, `sample.go:3:6: function "First" has 7 parameters`) ||
		!strings.Contains(text, `sample.go:5:6: function "Second" has 7 parameters`) {
		t.Fatalf("grouped output:\n%s", text)
	}

	stdout.Reset()
	_ = runStandalone(t.Context(), []string{cacheDisabled, jsonFlag, "./..."}, &stdout, io.Discard)

	var output struct {
		Issues []standaloneJSONIssue         `json:"issues"`
		Rules  map[string]standaloneJSONRule `json:"rules"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &output); err != nil ||
		len(output.Issues) == 0 || output.Rules["long_param_list"].Fix == "" {
		t.Fatalf("JSON rules = %v, err = %v", output.Rules, err)
	}

	for _, issue := range output.Issues {
		if issue.Severity != "error" {
			t.Errorf("expected an error: %+v", issue)
		}
	}
}
