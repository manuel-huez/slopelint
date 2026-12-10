package lint

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPruneCachesKeepsBlockDataAndExpiresRebuildableData(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	now := time.Date(2026, time.August, 25, 12, 0, 0, 0, time.UTC)
	mature := now.Add(-2 * time.Hour)
	staleUnknown := now.Add(-2 * cacheUnknownRetention)
	expired := now.Add(-2 * cacheUnusedRetention)

	obsoleteAnalysis := filepath.Join(
		root,
		fmt.Sprintf("analysis-v%d", analysisCacheSchema-1),
		"old.json",
	)
	obsoleteSimilarity := filepath.Join(root, "similarity-v0", "old.bin")
	futureAnalysis := filepath.Join(
		root,
		fmt.Sprintf("analysis-v%d", analysisCacheSchema+1),
		"future.json",
	)
	futureSimilarity := filepath.Join(root, "similarity-v2", "future.bin")

	analysisRoot, err := analysisCacheRoot(root)
	if err != nil {
		t.Fatal(err)
	}

	similarityRoot, err := similarityVectorCacheRoot(root)
	if err != nil {
		t.Fatal(err)
	}

	snapshotDir := filepath.Join(similarityRoot, "repos", "aa", "repo")
	expiredAnalysis := filepath.Join(analysisRoot, "packages", "aa", "expired.json")
	currentAnalysis := filepath.Join(analysisRoot, "packages", "bb", "current.json")
	expiredSnapshot := filepath.Join(snapshotDir, "expired"+similarityScanCacheExt)
	currentSnapshot := filepath.Join(snapshotDir, "current"+similarityScanCacheExt)
	legacySnapshot := filepath.Join(snapshotDir, "legacy.json")
	legacyManifest := filepath.Join(snapshotDir, "legacy.json.refs")
	recentUnknown := filepath.Join(snapshotDir, "writing.json.refs")
	vectorKey := strings.Repeat("e", sha256.Size*2)
	expiredVector := similarityVectorPath(similarityRoot, vectorKey)
	expiredDescription := filepath.Join(
		similarityRoot,
		filepath.FromSlash(similarityDescriptionPath(
			strings.Repeat("f", sha256.Size*2),
			similarityDescriptionSignatures,
		)),
	)
	expiredReview := filepath.Join(
		similarityRoot,
		filepath.FromSlash(codeReviewRecordPath(strings.Repeat("d", sha256.Size*2))),
	)

	for path, modified := range map[string]time.Time{
		obsoleteAnalysis:   mature,
		obsoleteSimilarity: mature,
		futureAnalysis:     expired,
		futureSimilarity:   expired,
		expiredAnalysis:    expired,
		currentAnalysis:    mature,
		expiredSnapshot:    expired,
		currentSnapshot:    mature,
		legacySnapshot:     staleUnknown,
		legacyManifest:     staleUnknown,
		recentUnknown:      mature,
		expiredVector:      expired,
		expiredDescription: expired,
		expiredReview:      expired,
	} {
		writeFile(t, path, "{}")
		setCacheTestModTime(t, path, modified)
	}

	if err := pruneCaches(root, now, defaultCachePrunePolicy); err != nil {
		t.Fatalf("prune caches: %v", err)
	}

	requireCacheTestPaths(t,
		futureAnalysis,
		futureSimilarity,
		currentAnalysis,
		currentSnapshot,
		recentUnknown,
		expiredVector,
		expiredDescription,
		expiredReview,
	)
	requireCacheTestPathsRemoved(t,
		obsoleteAnalysis,
		obsoleteSimilarity,
		expiredAnalysis,
		expiredSnapshot,
		legacySnapshot,
		legacyManifest,
	)
}

func requireCacheTestPaths(t *testing.T, paths ...string) {
	t.Helper()

	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("retained cache %s: %v", path, err)
		}
	}
}

func requireCacheTestPathsRemoved(t *testing.T, paths ...string) {
	t.Helper()

	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("stale cache %s still exists: %v", path, err)
		}
	}
}

func setCacheTestModTime(t *testing.T, path string, modified time.Time) {
	t.Helper()

	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatalf("set modtime %s: %v", path, err)
	}
}
