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
type option struct { live, viaTest, unset bool }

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
	o := option{live: true}
	var printable any = &o
	println(printable, v.manual, v.live, v.fixture, v.disabled, o.viaTest, o.live, o.unset)
}
`,
		"main_test.go": `package main
import "testing"

const disabled = false
var testCase = config{fixture: true, disabled: disabled}

func TestManual(t *testing.T) {
	t.Parallel()
	v := config{manual: true, live: true}
	o := option{viaTest: true}
	if choose(v.live, nil, 0, 1) != 9 || choose(v.live, &v.live, 2, 1) != 7 ||
	    choose(v.live, nil, 2, 0) != 5 || v.manual != testCase.fixture { t.Fatalf("%v %v", &v, o.viaTest) }
}
`,
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var output, stderr strings.Builder

	args := []string{closedWorldFlag, jsonFlag, allPackages}
	if code := runStandalone(t.Context(), args, &output, &stderr); code != 0 {
		t.Fatalf(
			"advisories changed the exit code to %d: %s %s",
			code,
			stderr.String(),
			output.String(),
		)
	}

	var result struct {
		Issues []standaloneJSONIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(output.String()), &result); err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}

	for _, issue := range result.Issues {
		if !issue.Advisory {
			t.Errorf("missing advisory marker: %+v", issue)
		}

		got[issue.Kind] = append(got[issue.Kind], issue.Message)
	}

	want := map[string][]string{
		"test_only_guard": {
			`"rank == 0" is false for production calls and true for a call in TestManual`,
			`"extra > 0" is false`,
			`"audit == nil" is false`,
		},
		"test_only_input":  {"config.manual", "config.fixture", "option.viaTest"},
		"unassigned_input": {"option.unset"},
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

	header := "long_param_list: Functions with over 6 parameters, " +
		"not counting Python parameters with defaults (2)\n  Fix: "
	if strings.Count(text, header) != 1 ||
		!strings.Contains(text, `sample.go:3:6: function "First" has 7 parameters`) ||
		!strings.Contains(text, `sample.go:5:6: function "Second" has 7 parameters`) {
		t.Fatalf("grouped output:\n%s", text)
	}

	stdout.Reset()
	_ = runStandalone(t.Context(), []string{cacheDisabled, jsonFlag, "./..."}, &stdout, io.Discard)

	var output struct {
		Rules map[string]standaloneJSONRule `json:"rules"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &output); err != nil ||
		output.Rules["long_param_list"].Fix == "" {
		t.Fatalf("JSON rules = %v, err = %v", output.Rules, err)
	}
}
