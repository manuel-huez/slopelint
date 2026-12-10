package lint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCodexRecordsShareThroughGitRef covers two clones of one remote and a
// worktree: records reach other clones through the remote ref, the same path
// written on both sides settles on one record, and disk-only records join the ref.
func TestCodexRecordsShareThroughGitRef(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	runGitForTest(t, base, "init", "--quiet", "--bare", remote)

	first := cloneForCodexRecordTest(t, base, remote, "first")
	second := cloneForCodexRecordTest(t, base, remote, "second")

	const (
		shared   = "reviews/aa/shared.json"
		fromA    = "reviews/bb/first.json"
		fromB    = "descriptions/signatures/cc/second.json"
		diskOnly = "reviews/dd/legacy.json"
	)

	a := openCodexRecordsForTest(t, first)
	storeCodexRecordForTest(t, a, shared, "first")
	storeCodexRecordForTest(t, a, fromA, "a")
	a.flush(t.Context())

	if _, err := os.Stat(a.diskPath(fromA)); !os.IsNotExist(err) {
		t.Fatalf("committed record kept its disk copy: %v", err)
	}

	// The second clone has not fetched: it writes its own shared record and
	// must merge with the first clone's push.
	b := openCodexRecordsForTest(t, second)
	writeFile(t, b.diskPath(diskOnly), "legacy")
	requireCodexRecordForTest(t, b, diskOnly, "legacy")
	storeCodexRecordForTest(t, b, shared, "second")
	storeCodexRecordForTest(t, b, fromB, "b")
	b.flush(t.Context())

	if _, err := os.Stat(b.diskPath(diskOnly)); err != nil {
		t.Fatalf("disk record from an older run was removed: %v", err)
	}

	runGitForTest(t, second, "-c", "user.name=t", "-c", "user.email=t@t",
		"commit", "--quiet", "--allow-empty", "-m", "init")

	worktree := filepath.Join(base, "worktree")
	runGitForTest(t, second, "worktree", "add", "--quiet", worktree)

	var settled string

	for _, dir := range []string{first, worktree} {
		records := openCodexRecordsForTest(t, dir)
		requireCodexRecordForTest(t, records, fromA, "a")
		requireCodexRecordForTest(t, records, fromB, "b")
		requireCodexRecordForTest(t, records, diskOnly, "legacy")

		data, ok := records.load(t.Context(), shared)
		if !ok || (settled != "" && string(data) != settled) {
			t.Fatalf("%s: shared record = %q, %t; want %q", dir, data, ok, settled)
		}

		settled = string(data)

		records.flush(t.Context())
	}

	local := strings.TrimSpace(runGitForTest(t, first, "rev-parse", "refs/slopelint/codex-v1"))
	pushed := strings.TrimSpace(runGitForTest(t, remote, "rev-parse", "refs/slopelint/codex-v1"))

	if local != pushed {
		t.Fatalf("remote ref %s, want the merged local ref %s", pushed, local)
	}
}

func cloneForCodexRecordTest(t *testing.T, base, remote, name string) string {
	t.Helper()

	dir := filepath.Join(base, name)
	runGitForTest(t, base, "clone", "--quiet", remote, dir)

	return dir
}

func openCodexRecordsForTest(t *testing.T, dir string) *codexRecords {
	t.Helper()

	records, err := openCodexRecords(t.Context(), dir, SimilarityOptions{
		CacheEnabled: true,
		cacheDir:     filepath.Join(dir, ".cache"),
	})
	if err != nil || records.ref == nil {
		t.Fatalf("open records in %s: ref=%v err=%v", dir, records.ref, err)
	}

	return records
}

func storeCodexRecordForTest(t *testing.T, records *codexRecords, path, data string) {
	t.Helper()

	if err := records.store(path, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func requireCodexRecordForTest(t *testing.T, records *codexRecords, path, want string) {
	t.Helper()

	if data, ok := records.load(t.Context(), path); !ok || string(data) != want {
		t.Fatalf("record %s = %q, %t; want %q", path, data, ok, want)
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
