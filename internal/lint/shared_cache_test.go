package lint

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestSharedCacheThroughGitRefs covers two clones of one remote and a
// worktree. Similarity files reach other clones, one path written on both
// sides settles on one file, and disk-only files join the ref. The analysis
// ref holds only what the last full run used.
func TestSharedCacheThroughGitRefs(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	runGitForTest(t, base, "init", "--quiet", "--bare", remote)

	first := cloneForSharedCacheTest(t, base, remote, "first")
	second := cloneForSharedCacheTest(t, base, remote, "second")

	const (
		shared   = "reviews/aa/shared.json"
		fromA    = "reviews/bb/first.json"
		fromB    = "vectors/cc/second.bin"
		diskOnly = "reviews/dd/legacy.json"
	)

	// The second clone fetches before the first pushes, so its push must merge.
	b := openSharedCacheForTest(t, second)
	requireNoSharedFileForTest(t, b, b.similarityRoot, fromA)

	a := openSharedCacheForTest(t, first)
	storeSharedFileForTest(t, a, a.similarityRoot, shared, "first")
	storeSharedFileForTest(t, a, a.similarityRoot, fromA, "a")
	a.flush(t.Context(), true, true)

	if _, err := os.Stat(filepath.Join(a.similarityRoot, fromA)); !os.IsNotExist(err) {
		t.Fatalf("committed similarity file kept its disk copy: %v", err)
	}

	writeFile(t, filepath.Join(b.similarityRoot, diskOnly), "legacy")
	requireSharedFileForTest(t, b, b.similarityRoot, diskOnly, "legacy")
	storeSharedFileForTest(t, b, b.similarityRoot, shared, "second")
	storeSharedFileForTest(t, b, b.similarityRoot, fromB, "b")
	b.flush(t.Context(), true, true)

	runGitForTest(t, second, "-c", "user.name=t", "-c", "user.email=t@t",
		"commit", "--quiet", "--allow-empty", "-m", "init")

	worktree := filepath.Join(base, "worktree")
	runGitForTest(t, second, "worktree", "add", "--quiet", worktree)

	var settled string

	for _, dir := range []string{first, worktree} {
		cache := openSharedCacheForTest(t, dir)
		requireSharedFileForTest(t, cache, cache.similarityRoot, fromA, "a")
		requireSharedFileForTest(t, cache, cache.similarityRoot, fromB, "b")
		requireSharedFileForTest(t, cache, cache.similarityRoot, diskOnly, "legacy")

		data, ok := cache.load(filepath.Join(cache.similarityRoot, shared))
		if !ok || (settled != "" && string(data) != settled) {
			t.Fatalf("%s: shared file = %q, %t; want %q", dir, data, ok, settled)
		}

		settled = string(data)

		cache.flush(t.Context(), true, true)
	}

	requireSameRefForTest(t, first, remote, "refs/slopelint/"+filepath.Base(a.similarityRoot))

	const packageX, repoY, repoZ, repoW = "packages/x", "repo/y", "repo/z", "repo/w"

	// Each full run replaces the analysis ref with the files it used; a partial
	// run leaves it alone.
	analysisRef := fmt.Sprintf("refs/slopelint/analysis-v%d", analysisCacheSchema)
	analysis := filepath.Join(filepath.Dir(a.similarityRoot), filepath.Base(analysisRef))

	for _, run := range []struct {
		used, stored []string
		full         bool
		want         []string
	}{
		{stored: []string{packageX}, full: true, want: []string{packageX}},
		{
			used: []string{packageX}, stored: []string{repoY}, full: true,
			want: []string{packageX, repoY},
		},
		{stored: []string{repoZ}, full: true, want: []string{repoZ}},
		{stored: []string{repoW}, want: []string{repoZ}},
	} {
		cache := openSharedCacheForTest(t, first)
		for _, path := range run.used {
			requireSharedFileForTest(t, cache, analysis, path, path)
		}

		for _, path := range run.stored {
			storeSharedFileForTest(t, cache, analysis, path, path)
		}

		cache.flush(t.Context(), run.full, true)

		got := strings.Fields(runGitForTest(t, remote, "ls-tree", "-r", "--name-only", analysisRef))
		if !slices.Equal(got, run.want) {
			t.Fatalf("analysis ref after storing %v = %v, want %v", run.stored, got, run.want)
		}
	}

	requireSameRefForTest(t, first, remote, analysisRef)

	// A replayed run pushes the model results an offline run kept.
	runGitForTest(t, first, "remote", "set-url", "origin", filepath.Join(base, "offline.git"))

	offline := openSharedCacheForTest(t, first)
	storeSharedFileForTest(t, offline, offline.similarityRoot, "reviews/ee/offline.json", "e")
	offline.flush(t.Context(), false, true)
	runGitForTest(t, first, "remote", "set-url", "origin", remote)
	pushUnsharedCache(t.Context(), first, Options{cacheDir: filepath.Join(first, ".cache")})
	requireSameRefForTest(t, first, remote, "refs/slopelint/"+filepath.Base(a.similarityRoot))

	// Clones in different folders share one similarity snapshot.
	left, right := a.similarityScanRef(first, true), b.similarityScanRef(second, true)
	if left.store == nil || left.path != right.path {
		t.Fatalf("similarity snapshot refs differ: %+v, %+v", left, right)
	}
}

// TestSharedCacheDuringRun shares model results before the run ends, and the
// run can still read them.
func TestSharedCacheDuringRun(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	runGitForTest(t, base, "init", "--quiet", "--bare", remote)

	const path = "reviews/aa/first.json"

	cache := openSharedCacheForTest(t, cloneForSharedCacheTest(t, base, remote, "clone"))
	storeSharedFileForTest(t, cache, cache.similarityRoot, path, "a")

	ticks := make(chan time.Time)
	go cache.shareEvery(t.Context(), ticks)

	// The second tick is taken only after the first one shared.
	for range 2 {
		ticks <- time.Time{}
	}

	ref := "refs/slopelint/" + filepath.Base(cache.similarityRoot)
	if got := runGitForTest(
		t,
		remote,
		"ls-tree",
		"-r",
		"--name-only",
		ref,
	); !strings.Contains(
		got,
		path,
	) {
		t.Fatalf("remote cache during the run = %q, want %s", got, path)
	}

	if err := os.Remove(filepath.Join(cache.similarityRoot, path)); err != nil {
		t.Fatal(err)
	}

	requireSharedFileForTest(t, cache, cache.similarityRoot, path, "a")
	cache.flush(t.Context(), true, true)
}

// TestCodeReviewKeepsFirstVotesOfStoppedRun stops a run before its second
// votes; the next run asks only for those.
func TestCodeReviewKeepsFirstVotesOfStoppedRun(t *testing.T) {
	tmp, _ := newReviewTestModule(t)
	cacheDir := t.TempDir()

	complete := new(reviewTestModel)

	want, err := lintWithReviewForTest(t, tmp, t.TempDir(), complete)
	if err != nil {
		t.Fatal(err)
	}

	stopped := &reviewTestModel{rounds: 1}
	if _, err := lintWithReviewForTest(t, tmp, cacheDir, stopped); err == nil {
		t.Fatal("the stopped run succeeded")
	}

	resumed := new(reviewTestModel)

	got, err := lintWithReviewForTest(t, tmp, cacheDir, resumed)
	if err != nil {
		t.Fatal(err)
	}

	if stopped.asked+resumed.asked != complete.asked {
		t.Fatalf("asked %d then %d, want %d in all", stopped.asked, resumed.asked, complete.asked)
	}

	if !slices.Equal(reviewIssueSummary(got), reviewIssueSummary(want)) {
		t.Fatalf("findings = %v, want %v", reviewIssueSummary(got), reviewIssueSummary(want))
	}
}

func cloneForSharedCacheTest(t *testing.T, base, remote, name string) string {
	t.Helper()

	dir := filepath.Join(base, name)
	runGitForTest(t, base, "clone", "--quiet", remote, dir)

	return dir
}

func openSharedCacheForTest(t *testing.T, dir string) *sharedCache {
	t.Helper()

	cache := openSharedCache(t.Context(), dir, Options{
		CacheEnabled: true,
		cacheDir:     filepath.Join(dir, ".cache"),
	})
	if cache == nil || len(cache.refs) != 2 {
		t.Fatalf("open shared cache in %s: %+v", dir, cache)
	}

	return cache
}

func storeSharedFileForTest(t *testing.T, cache *sharedCache, root, path, data string) {
	t.Helper()

	if err := cache.store(filepath.Join(root, path), []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func requireSharedFileForTest(t *testing.T, cache *sharedCache, root, path, want string) {
	t.Helper()

	if data, ok := cache.load(filepath.Join(root, path)); !ok || string(data) != want {
		t.Fatalf("file %s = %q, %t; want %q", path, data, ok, want)
	}
}

func requireNoSharedFileForTest(t *testing.T, cache *sharedCache, root, path string) {
	t.Helper()

	if data, ok := cache.load(filepath.Join(root, path)); ok {
		t.Fatalf("file %s = %q before any push", path, data)
	}
}

func requireSameRefForTest(t *testing.T, clone, remote, ref string) {
	t.Helper()

	local := strings.TrimSpace(runGitForTest(t, clone, "rev-parse", ref))
	pushed := strings.TrimSpace(runGitForTest(t, remote, "rev-parse", ref))

	if local != pushed {
		t.Fatalf("remote %s = %s, want the local %s", ref, pushed, local)
	}
}

func runGitForTest(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = dir

	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}

	return string(output)
}
