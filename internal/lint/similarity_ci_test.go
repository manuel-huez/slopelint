package lint

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSimilarityCIUsesSharedResults(t *testing.T) {
	t.Setenv(codexEnv, offText)

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeSimilarityTestSource(t, tmp)

	embedder := &similarityTestEmbedder{vector: func(input string) []float32 {
		if strings.Contains(input, "func first") {
			return []float32{1, 0}
		}

		return []float32{0, 1}
	}}
	local := SimilarityOptions{CacheEnabled: true, cacheDir: cacheDir, embedder: embedder}
	ci := SimilarityOptions{CI: true, CacheEnabled: true, cacheDir: cacheDir}

	check := func(opts SimilarityOptions) error {
		issues, err := checkSemanticCode(
			t.Context(),
			loadPackagesForTest(t, tmp),
			nil,
			opts,
			nil,
			nil,
		)
		if err == nil && len(issues) != 0 {
			t.Fatalf("issues: %v", issues)
		}

		return err
	}

	if err := check(local); err != nil {
		t.Fatalf("local check: %v", err)
	}

	if err := check(ci); err != nil {
		t.Fatalf("CI check: %v", err)
	}

	writeFile(
		t,
		filepath.Join(tmp, similarityTestFilename),
		strings.Replace(similarityTestSource, "result := 1", "result := 2", 1),
	)

	if err := check(ci); err == nil || !strings.Contains(err.Error(), "shared cache lacks") {
		t.Fatalf("CI check of unshared code: %v", err)
	}

	if err := check(local); err != nil {
		t.Fatalf("local check of changed code: %v", err)
	}

	if err := check(ci); err != nil {
		t.Fatalf("CI check after local run: %v", err)
	}
}
