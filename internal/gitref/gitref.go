// Package gitref keeps files on a hidden Git ref. Git shares refs between the
// worktrees of a clone, and the store fetches and pushes the ref so clones on
// other machines share the files too. Branches and diffs never show it.
package gitref

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git SHA-1 object IDs are content identities, not security proofs.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	refPrefix        = "refs/slopelint/"
	fetchedRefPrefix = "refs/slopelint/fetched/"
	// `git config slopelint.shareCache false` keeps the ref local: no fetch or push.
	shareConfig    = "slopelint.shareCache"
	networkTimeout = time.Minute
	attempts       = 3
	fileMode       = "100644"
)

// Mode says how Commit writes the ref.
type Mode uint8

const (
	// Append keeps every file. When two clones hold different files at one
	// path, the smaller object ID wins, so every clone settles on the same one.
	Append Mode = iota
	// Replace writes only the files this run loaded or added, so files no run
	// uses drop off. The last clone to push wins.
	Replace
)

// Store reads and writes the files of one ref.
type Store struct {
	sync.Mutex

	dir        string
	ref        string
	fetchedRef string
	mode       Mode
	remote     string

	fetchStarted bool
	fetchDone    chan struct{}

	localCommit   string
	fetchedCommit string
	local         map[string]string
	entries       map[string]string
	pending       map[string][]byte
	used          map[string]bool

	reader *blobReader
}

// Open reads the ref refs/slopelint/<name> of the repository at dir. ctx
// bounds the life of the process that reads files.
func Open(ctx context.Context, dir, name string, mode Mode) (*Store, error) {
	store := &Store{
		dir:        dir,
		ref:        refPrefix + name,
		fetchedRef: fetchedRefPrefix + name,
		mode:       mode,
		pending:    make(map[string][]byte),
		used:       make(map[string]bool),
	}

	if err := store.readLocal(ctx); err != nil {
		return nil, err
	}

	store.remote = store.shareRemote(ctx)

	reader, err := startBlobReader(ctx, dir)
	if err != nil {
		return nil, err
	}

	store.reader = reader

	return store, nil
}

// StartFetch fetches the remote ref in the background. A Load that misses
// waits for it and looks again. failed receives a fetch error.
func (store *Store) StartFetch(ctx context.Context, failed func(error)) {
	store.Lock()
	defer store.Unlock()

	if store.fetchStarted || store.remote == "" {
		return
	}

	store.fetchStarted = true
	store.fetchDone = make(chan struct{})

	go func() {
		defer close(store.fetchDone)

		store.Lock()
		defer store.Unlock()

		if err := store.fetch(ctx); err != nil {
			failed(err)
		}
	}()
}

// Load returns the file at path.
func (store *Store) Load(path string) ([]byte, bool) {
	if data, ok := store.loadNow(path); ok {
		return data, true
	}

	store.Lock()
	done := store.fetchDone
	store.Unlock()

	if done == nil {
		return nil, false
	}

	<-done

	return store.loadNow(path)
}

func (store *Store) loadNow(path string) ([]byte, bool) {
	store.Lock()
	defer store.Unlock()

	if data, ok := store.pending[path]; ok {
		return data, true
	}

	id := store.entries[path]
	if id == "" || store.reader == nil {
		return nil, false
	}

	data, err := store.reader.read(id)
	if err != nil {
		return nil, false
	}

	store.used[path] = true

	return data, true
}

// Add queues a file for Commit. In Append mode a file already at path stays.
func (store *Store) Add(path string, data []byte) {
	store.Lock()
	defer store.Unlock()

	id := store.entries[path]

	switch {
	case id == "":
		store.pending[path] = data
	case store.mode == Replace && id == blobID(data, id):
		store.used[path] = true
	case store.mode == Replace:
		store.pending[path] = data
	}
}

// Close ends the process that reads files. Load then finds only added files.
func (store *Store) Close() {
	store.Lock()
	defer store.Unlock()

	store.reader.close()
	store.reader = nil
}

// Commit writes the files to the local ref. It runs even after ctx is
// canceled, so an interrupted run keeps its files.
func (store *Store) Commit(ctx context.Context) error {
	store.waitFetch()

	store.Lock()
	defer store.Unlock()

	ctx = context.WithoutCancel(ctx)

	if store.mode == Replace {
		return store.replace(ctx)
	}

	var err error

	// Git refuses the update when another process moved the ref: reload and retry.
	for range attempts {
		if err = store.commitOnce(ctx); err == nil {
			return nil
		}

		if loadErr := store.readLocal(ctx); loadErr != nil {
			return errors.Join(err, loadErr)
		}
	}

	return err
}

// Push sends the local ref to the remote. In Append mode, when another clone
// pushed first, it fetches, merges and tries again. It runs even after ctx is
// canceled.
func (store *Store) Push(ctx context.Context) error {
	store.Lock()
	defer store.Unlock()

	ctx = context.WithoutCancel(ctx)

	if store.mode == Replace {
		if !store.needsPush() {
			return nil
		}

		lease := "--force-with-lease=" + store.ref + ":" + store.fetchedCommit

		err := store.network(ctx, "push", "--quiet", "--no-verify", lease,
			store.remote, store.ref+":"+store.ref)
		if err != nil {
			return err
		}

		return store.pushed(ctx)
	}

	var err error

	for range attempts {
		if !store.needsPush() {
			return nil
		}

		err = store.network(
			ctx,
			"push",
			"--quiet",
			"--no-verify",
			store.remote,
			store.ref+":"+store.ref,
		)
		if err == nil {
			return store.pushed(ctx)
		}

		if fetchErr := store.fetch(ctx); fetchErr != nil {
			return errors.Join(err, fetchErr)
		}

		if commitErr := store.commitOnce(ctx); commitErr != nil {
			return errors.Join(err, commitErr)
		}
	}

	return err
}

// PushUnshared pushes the Append ref when it holds commits the remote is not
// known to have. It reads no files, so a run without other work stays fast.
func PushUnshared(ctx context.Context, dir, name string) error {
	store := &Store{
		dir:        dir,
		ref:        refPrefix + name,
		fetchedRef: fetchedRefPrefix + name,
		mode:       Append,
	}

	var err error
	if store.localCommit, err = store.resolve(ctx, store.ref); err != nil {
		return err
	}

	if store.fetchedCommit, err = store.resolve(ctx, store.fetchedRef); err != nil {
		return err
	}

	if store.localCommit == store.fetchedCommit {
		return nil
	}

	store.remote = store.shareRemote(ctx)

	if err := store.readLocal(ctx); err != nil {
		return err
	}

	return store.Push(ctx)
}

func (store *Store) needsPush() bool {
	return store.remote != "" && store.localCommit != "" && store.localCommit != store.fetchedCommit
}

// pushed records that the remote now holds the local ref.
func (store *Store) pushed(ctx context.Context) error {
	if _, err := store.git(
		ctx,
		nil,
		"update-ref",
		store.fetchedRef,
		store.localCommit,
	); err != nil {
		return err
	}

	store.fetchedCommit = store.localCommit

	return nil
}

func (store *Store) waitFetch() {
	store.Lock()
	done := store.fetchDone
	store.Unlock()

	if done != nil {
		<-done
	}
}

func (store *Store) readLocal(ctx context.Context) error {
	var err error

	store.localCommit, err = store.resolve(ctx, store.ref)
	if err != nil {
		return err
	}

	store.local, err = store.tree(ctx, store.localCommit)
	if err != nil {
		return err
	}

	store.entries = maps.Clone(store.local)

	return store.mergeFetched(ctx)
}

func (store *Store) mergeFetched(ctx context.Context) error {
	var err error

	store.fetchedCommit, err = store.resolve(ctx, store.fetchedRef)
	if err != nil {
		return err
	}

	fetched, err := store.tree(ctx, store.fetchedCommit)
	if err != nil {
		return err
	}

	for path, id := range fetched {
		if current := store.entries[path]; current == "" || id < current {
			store.entries[path] = id
		}
	}

	if store.mode == Replace {
		return nil
	}

	for path := range store.pending {
		if store.entries[path] != "" {
			delete(store.pending, path)
		}
	}

	return nil
}

// shareRemote returns the remote of the current branch, else origin, or ""
// when sharing is off.
func (store *Store) shareRemote(ctx context.Context) string {
	share, err := store.git(ctx, nil, "config", "--type=bool", "--get", shareConfig)
	if err == nil && strings.TrimSpace(share) == "false" {
		return ""
	}

	remotes, err := store.git(ctx, nil, "remote")
	if err != nil {
		return ""
	}

	known := strings.Fields(remotes)

	if branch, err := store.git(
		ctx,
		nil,
		"symbolic-ref",
		"--quiet",
		"--short",
		"HEAD",
	); err == nil {
		remote, _ := store.git(
			ctx,
			nil,
			"config",
			"--get",
			"branch."+strings.TrimSpace(branch)+".remote",
		)
		if remote = strings.TrimSpace(remote); remote != "" && slices.Contains(known, remote) {
			return remote
		}
	}

	if slices.Contains(known, "origin") {
		return "origin"
	}

	return ""
}

func (store *Store) fetch(ctx context.Context) error {
	err := store.network(
		ctx,
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", store.remote,
		"+"+store.ref+":"+store.fetchedRef,
	)
	if err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return nil
		}

		return err
	}

	return store.mergeFetched(ctx)
}

func (store *Store) commitOnce(ctx context.Context) error {
	changed := make([]string, 0)

	for path, id := range store.entries {
		if store.local[path] != id {
			changed = append(changed, path)
		}
	}

	if len(changed) == 0 && len(store.pending) == 0 {
		return nil
	}

	// The fetched ref holds every file: move the local ref to it.
	if len(store.pending) == 0 && store.fetchedCommit != "" &&
		(store.localCommit == "" || store.isAncestor(ctx, store.localCommit, store.fetchedCommit)) {
		_, err := store.git(
			ctx,
			nil,
			"update-ref",
			store.ref,
			store.fetchedCommit,
			store.localCommit,
		)
		if err != nil {
			return err
		}

		return store.readLocal(ctx)
	}

	kept := make(map[string]string, len(changed))
	for _, path := range changed {
		kept[path] = store.entries[path]
	}

	// fast-import refuses to move the ref when another process moved it first.
	return store.importCommit(ctx, store.parents(ctx), kept)
}

func (store *Store) parents(ctx context.Context) []string {
	var parents []string

	if store.localCommit != "" {
		parents = append(parents, store.localCommit)
	}

	if store.fetchedCommit != "" && store.fetchedCommit != store.localCommit &&
		(store.localCommit == "" || !store.isAncestor(ctx, store.fetchedCommit, store.localCommit)) {
		parents = append(parents, store.fetchedCommit)
	}

	return parents
}

// replace writes a commit without parents that holds the files this run
// used, unless the ref already holds exactly those.
func (store *Store) replace(ctx context.Context) error {
	kept := make(map[string]string, len(store.used))
	same := len(store.pending) == 0

	for path := range store.used {
		if _, added := store.pending[path]; !added {
			kept[path] = store.entries[path]
			same = same && store.local[path] == kept[path]
		}
	}

	if len(kept)+len(store.pending) == 0 || (same && len(kept) == len(store.local)) {
		return nil
	}

	return store.importCommit(ctx, nil, kept)
}

func (store *Store) importCommit(
	ctx context.Context,
	parents []string,
	kept map[string]string,
) error {
	var input bytes.Buffer

	writeData := func(data []byte) {
		_, _ = fmt.Fprintf(&input, "data %d\n", len(data))
		input.Write(data)
		input.WriteByte('\n')
	}

	_, _ = fmt.Fprintf(&input, "commit %s\ncommitter slopelint <slopelint> %d +0000\n",
		store.ref, time.Now().Unix())

	writeData([]byte("slopelint: cache\n"))

	for index, parent := range parents {
		command := "merge"
		if index == 0 {
			command = "from"
		}

		_, _ = fmt.Fprintf(&input, "%s %s\n", command, parent)
	}

	if len(parents) == 0 && store.localCommit != "" {
		input.WriteString("deleteall\n")
	}

	for path, id := range kept {
		_, _ = fmt.Fprintf(&input, "M %s %s %s\n", fileMode, id, path)
	}

	for path, data := range store.pending {
		_, _ = fmt.Fprintf(&input, "M %s inline %s\n", fileMode, path)

		writeData(data)
	}

	input.WriteString("done\n")

	args := []string{"fast-import", "--quiet", "--done"}
	// A Replace commit has no parents, so it never extends the old ref.
	if store.mode == Replace {
		args = append(args, "--force")
	}

	if _, err := store.git(ctx, &input, args...); err != nil {
		return err
	}

	store.pending = make(map[string][]byte)

	return store.readLocal(ctx)
}

func (store *Store) isAncestor(ctx context.Context, ancestor, descendant string) bool {
	_, err := store.git(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// resolve returns the commit a ref names, or "" when the ref does not exist.
func (store *Store) resolve(ctx context.Context, name string) (string, error) {
	output, err := store.git(ctx, nil, "for-each-ref", "--format=%(objectname)", name)

	return strings.TrimSpace(output), err
}

func (store *Store) tree(ctx context.Context, commit string) (map[string]string, error) {
	entries := make(map[string]string)
	if commit == "" {
		return entries, nil
	}

	output, err := store.git(ctx, nil, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}

	for line := range strings.SplitSeq(strings.TrimSuffix(output, "\x00"), "\x00") {
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)

		if ok && len(fields) == 3 && fields[1] == "blob" {
			entries[path] = fields[2]
		}
	}

	return entries, nil
}

func (store *Store) git(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	return store.run(ctx, nil, stdin, args...)
}

// network runs a fetch or push that must never wait for a password.
func (store *Store) network(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, networkTimeout)
	defer cancel()

	// LC_ALL=C keeps the "couldn't find remote ref" message that fetch checks.
	env := []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}

	// GIT_SSH names a program that takes no ssh options: leave it alone.
	if os.Getenv("GIT_SSH") == "" || os.Getenv("GIT_SSH_COMMAND") != "" {
		sshCommand := os.Getenv("GIT_SSH_COMMAND")
		if sshCommand == "" {
			configured, _ := store.git(ctx, nil, "config", "--get", "core.sshCommand")
			if sshCommand = strings.TrimSpace(configured); sshCommand == "" {
				sshCommand = "ssh"
			}
		}

		env = append(env, "GIT_SSH_COMMAND="+sshCommand+" -o BatchMode=yes")
	}

	_, err := store.run(ctx, env, nil, args...)

	return err
}

func (store *Store) run(
	ctx context.Context,
	env []string,
	stdin io.Reader,
	args ...string,
) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = store.dir
	cmd.Stdin = stdin

	cmd.Env = append(os.Environ(), env...)

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}

// blobReader reads blobs through one `git cat-file --batch` process.
type blobReader struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func startBlobReader(ctx context.Context, dir string) (*blobReader, error) {
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir = dir

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	return &blobReader{cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdout)}, nil
}

func (reader *blobReader) read(id string) ([]byte, error) {
	if _, err := io.WriteString(reader.stdin, id+"\n"); err != nil {
		return nil, err
	}

	header, err := reader.stdout.ReadString('\n')
	if err != nil {
		return nil, err
	}

	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		return nil, fmt.Errorf("git cat-file: %s", strings.TrimSpace(header))
	}

	size, err := strconv.Atoi(fields[2])
	if err != nil {
		return nil, err
	}

	data := make([]byte, size+1)
	if _, err := io.ReadFull(reader.stdout, data); err != nil {
		return nil, err
	}

	return data[:size], nil
}

func (reader *blobReader) close() {
	_ = reader.stdin.Close()
	_ = reader.cmd.Wait()
}

// blobID returns the Git object ID of data, in the object format of like.
func blobID(data []byte, like string) string {
	hash := sha1.New() //nolint:gosec // Must match Git's SHA-1 object IDs.
	if len(like) == sha256.Size*2 {
		hash = sha256.New()
	}

	_, _ = fmt.Fprintf(hash, "blob %d\x00", len(data))
	_, _ = hash.Write(data)

	return hex.EncodeToString(hash.Sum(nil))
}
