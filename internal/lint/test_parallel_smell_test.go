package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

const testNotParallelKind = "test_not_parallel"

func TestReportsSerialMarkersAndTestSleeps(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

import "time"

const defaultLimit = 10

func Pause() { time.Sleep(time.Millisecond) }

func ClampLimit(value int) int { return min(value, defaultLimit) }
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import (
	"testing"
	"time"
)

func checkLimit(t *testing.T, got int) {
	if got != defaultLimit {
		t.Fatalf("limit = %d, want %d", got, defaultLimit)
	}
}

func TestClampAfterSleep(t *testing.T) {
	time.Sleep(time.Millisecond)
	go func() { time.Sleep(time.Millisecond) }()
	checkLimit(t, ClampLimit(defaultLimit))
}
`)
	writeFile(t, filepath.Join(tmp, "serial_test.go"), `package sample

import "testing"

func parallelHelper(t *testing.T) {
	t.Parallel()
}

func useEnv(t *testing.T) {
	t.Setenv("SAMPLE", "1")
}

func TestParallelDirect(t *testing.T) {
	checkLimit(t, ClampLimit(defaultLimit))
	t.Parallel()
}

func TestParallelHelper(t *testing.T) {
	parallelHelper(t)
	checkLimit(t, ClampLimit(defaultLimit))
}

func TestParallelOnlySubtest(t *testing.T) {
	t.Run("sub", func(t *testing.T) {
		t.Parallel()
		checkLimit(t, ClampLimit(defaultLimit))
	})
}

func TestSerialSubtestSetenv(t *testing.T) {
	t.Run("sub", func(t *testing.T) {
		t.Parallel()

		t.Setenv("SAMPLE", "1")
		checkLimit(t, ClampLimit(defaultLimit))
	})
}

func TestSerialHelperSetenv(t *testing.T) {
	useEnv(t)
	checkLimit(t, ClampLimit(defaultLimit))
}

//slopelint:serial SetMutableBanner writes the package-level banner
func TestSerialMarked(t *testing.T) {
	checkLimit(t, ClampLimit(defaultLimit))
}

//slopelint:serial
func TestSerialBare(t *testing.T) {
	checkLimit(t, ClampLimit(defaultLimit))
}

//slopelint:serial shared banner
func TestSerialStale(t *testing.T) {
	t.Parallel()
	checkLimit(t, ClampLimit(defaultLimit))
}

//slopelint:serial shared environment
func TestSerialStaleSetenv(t *testing.T) {
	t.Setenv("SAMPLE", "1")
	checkLimit(t, ClampLimit(defaultLimit))
}
`)

	issues := lintInDir(t, tmp)
	messages := make(map[string][]string)

	for _, issue := range issues {
		// The parallel cases live in serial_test.go; the other tests are all serial.
		if issue.Kind != testNotParallelKind ||
			filepath.Base(issuePosition(issue).Filename) == "serial_test.go" {
			messages[issue.Kind] = append(messages[issue.Kind], issue.Message)
		}
	}

	// test_sleep must skip the production Pause helper.
	want := map[string][]string{
		"test_sleep": {"time.Sleep in test code", "time.Sleep in test code"},
		testNotParallelKind: {
			`test "TestParallelOnlySubtest" does not call t.Parallel()`,
			`test "TestSerialBare" has //slopelint:serial without a reason`,
			`test "TestSerialStale" calls t.Parallel(), so its //slopelint:serial marker is stale`,
			`test "TestSerialStaleSetenv" uses t.Setenv or t.Chdir`,
		},
	}

	for kind, fragments := range want {
		got := strings.Join(messages[kind], "\n")
		if len(messages[kind]) != len(fragments) {
			t.Fatalf(
				"%s findings = %d, want %d; got:\n%s",
				kind,
				len(messages[kind]),
				len(fragments),
				got,
			)
		}

		for _, fragment := range fragments {
			if !strings.Contains(got, fragment) {
				t.Fatalf("%s findings miss %q; got:\n%s", kind, fragment, got)
			}
		}
	}
}

// Only table subtests that share nothing are reported: ordered steps,
// subtests that write their parent's variables, and t.Setenv users stay.
func TestNotParallelReportsTableSubtests(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(
		t,
		filepath.Join(tmp, "sample.go"),
		"package sample\n\nfunc Clamp(v int) int { return min(v, 10) }\n",
	)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import "testing"

func useEnv(t *testing.T) { t.Setenv("SAMPLE", "1") }

func check(t *testing.T, v int) {
	if Clamp(v) > 10 {
		t.Fatal("over")
	}
}

func TestTableSubtests(t *testing.T) {
	t.Parallel()

	var seen int

	for _, limit := range []int{1, 2} {
		t.Run("serial", func(t *testing.T) {
			check(t, (limit))
		})
		t.Run("parallel", func(t *testing.T) {
			t.Parallel()
			check(t, (limit))
		})
		t.Run("shared", func(t *testing.T) {
			seen++
			check(t, (limit))
		})
		t.Run("env", func(t *testing.T) {
			useEnv(t)
			check(t, (limit))
		})
	}

	t.Run("step", func(t *testing.T) {
		check(t, (seen))
	})
}
`)

	var got []string

	for _, issue := range lintInDir(t, tmp) {
		if issue.Kind == testNotParallelKind {
			got = append(got, issue.Message)
		}
	}

	if len(got) != 1 ||
		!strings.Contains(got[0], `subtests of "TestTableSubtests" do not call t.Parallel()`) {
		t.Fatalf("test_not_parallel findings = %q, want one for the plain table subtest", got)
	}
}

// A helper in another package that calls t.Parallel() makes its caller
// parallel, and reaching t.Parallel() twice is reported.
func TestNotParallelFollowsImportedHelpers(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "harness", "harness.go"), `package harness

import "testing"

func RunParallel(t *testing.T) {
	t.Parallel()
}
`)
	writeFile(t, filepath.Join(tmp, "sample_test.go"), `package sample

import (
	"testing"

	"example.com/sample/harness"
)

func TestImportedHelper(t *testing.T) {
	harness.RunParallel(t)

	if testing.Short() {
		t.Fatal("short")
	}
}

func TestThroughLocalHelpers(t *testing.T) {
	outerHelper(t)

	if testing.Short() {
		t.Fatal("short")
	}
}

func outerHelper(t *testing.T) { innerHelper(t) }

func innerHelper(t *testing.T) { harness.RunParallel(t) }

func TestTwice(t *testing.T) {
	t.Parallel()
	harness.RunParallel(t)

	if testing.Short() {
		t.Fatal("short")
	}
}
`)

	var got []string

	for _, issue := range lintInDir(t, tmp) {
		if issue.Kind == testNotParallelKind {
			got = append(got, issue.Message)
		}
	}

	if len(got) != 1 ||
		!strings.Contains(got[0], `test "TestTwice" calls t.Parallel() more than once`) {
		t.Fatalf("test_not_parallel findings = %q, want one for TestTwice", got)
	}
}
