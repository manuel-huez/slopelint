package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectsBehaviorPreservingComplexityCluster(t *testing.T) {
	t.Parallel()

	tmp := newTestModule(t)
	writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

func f(dst []int, src []int, items []string, ok bool) []int {
	if len(src) > 0 {
		dst = append(dst, src...)
	}

	if len(items) > 0 {
		for _, item := range items {
			println(item)
		}
	}

	if ok {
		println("same")
	} else {
		println("same")
	}

	return dst
}
`)

	issues := lintInDir(t, tmp)
	joined := joinMessages(issues)

	if !strings.Contains(
		joined,
		`function has 3 behavior-preserving simplification points`,
	) {
		t.Fatalf("expected complexity simplification cluster finding, got:\n%s", joined)
	}

	if !hasIssueKind(issues, "complexity_simplification") {
		t.Fatalf("expected complexity_simplification kind, got %#v", issues)
	}
}
