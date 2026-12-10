// Package gitref keeps files on a hidden Git ref. Git shares refs between the
// worktrees of a clone, and the store fetches and pushes the ref so clones on
// other machines share the files too. Branches and diffs never show it.
package gitref

import (
	"bufio"
	"bytes"
	"context"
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

// Store reads and writes the files of one ref. Files are only added: when
// two clones hold different files at one path, the smaller object ID wins, so
// every clone settles on the same one.
type Store struct {
	sync.Mutex

	dir        string
	ref        string
	fetchedRef string
	remote     string
	fetched    bool

	localCommit   string
	fetchedCommit string
	local         map[string]string
	entries       map[string]string
	pending       map[string][]byte

	reader *blobReader
}

// Open reads the ref refs/slopelint/<name> of the repository at dir.
func Open(ctx context.Context, dir, name string) (*Store, error) {
	store := &Store{
		dir:        dir,
		ref:        refPrefix + name,
		fetchedRef: fetchedRefPrefix + name,
		pending:    make(map[string][]byte),
	}

	if err := store.readLocal(ctx); err != nil {
		return nil, err
	}

	store.remote = store.shareRemote(ctx)

	return store, nil
}

// Load returns the file at path.
func (store *Store) Load(ctx context.Context, path string) ([]byte, bool) {
	store.Lock()
	defer store.Unlock()

	if data, ok := store.pending[path]; ok {
		return data, true
	}

	id := store.entries[path]
	if id == "" {
		return nil, false
	}

	if store.reader == nil {
		reader, err := startBlobReader(ctx, store.dir)
		if err != nil {
			return nil, false
		}

		store.reader = reader
	}

	data, err := store.reader.read(id)

	return data, err == nil
}

// Add queues a file for Commit. A file already at path stays.
func (store *Store) Add(path string, data []byte) {
	store.Lock()
	defer store.Unlock()

	if store.entries[path] == "" {
		store.pending[path] = data
	}
}

// Fetch fetches the remote ref once and reports whether it brought new files.
func (store *Store) Fetch(ctx context.Context) (bool, error) {
	store.Lock()
	defer store.Unlock()

	if store.fetched || store.remote == "" {
		return false, nil
	}

	store.fetched = true
	before := len(store.entries)

	if err := store.fetch(ctx); err != nil {
		return false, err
	}

	return len(store.entries) != before, nil
}

// Commit writes queued and fetched files to the local ref. It runs even after
// ctx is canceled, so an interrupted run keeps its files.
func (store *Store) Commit(ctx context.Context) error {
	store.Lock()
	defer store.Unlock()

	if store.reader != nil {
		store.reader.close()
		store.reader = nil
	}

	ctx = context.WithoutCancel(ctx)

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

// Push sends the local ref to the remote. When another clone pushed first,
// it fetches, merges and tries again. It runs even after ctx is canceled.
func (store *Store) Push(ctx context.Context) error {
	store.Lock()
	defer store.Unlock()

	ctx = context.WithoutCancel(ctx)

	var err error

	for range attempts {
		if store.remote == "" || store.localCommit == "" ||
			store.localCommit == store.fetchedCommit {
			return nil
		}

		_, err = store.network(
			ctx,
			"push",
			"--quiet",
			"--no-verify",
			store.remote,
			store.ref+":"+store.ref,
		)
		if err == nil {
			_, err = store.git(ctx, nil, "update-ref", store.fetchedRef, store.localCommit)
			if err == nil {
				store.fetchedCommit = store.localCommit
			}

			return err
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

func (store *Store) readLocal(ctx context.Context) error {
	var err error

	store.localCommit, err = store.resolve(ctx, store.ref)
	if err != nil {
		return err
	}

	store.fetchedCommit, err = store.resolve(ctx, store.fetchedRef)
	if err != nil {
		return err
	}

	store.local, err = store.tree(ctx, store.localCommit)
	if err != nil {
		return err
	}

	store.entries = maps.Clone(store.local)

	fetched, err := store.tree(ctx, store.fetchedCommit)
	if err != nil {
		return err
	}

	store.merge(fetched)

	return nil
}

func (store *Store) merge(entries map[string]string) {
	for path, id := range entries {
		if current := store.entries[path]; current == "" || id < current {
			store.entries[path] = id
		}
	}

	for path := range store.pending {
		if store.entries[path] != "" {
			delete(store.pending, path)
		}
	}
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
	_, err := store.network(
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

	store.fetchedCommit, err = store.resolve(ctx, store.fetchedRef)
	if err != nil {
		return err
	}

	fetched, err := store.tree(ctx, store.fetchedCommit)
	if err != nil {
		return err
	}

	store.merge(fetched)

	return nil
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

	input := store.fastImportInput(ctx, changed)
	if _, err := store.git(ctx, input, "fast-import", "--quiet", "--done"); err != nil {
		return err
	}

	store.pending = make(map[string][]byte)

	return store.readLocal(ctx)
}

// fastImportInput builds one commit on the local ref. fast-import refuses to
// move the ref when another process moved it first.
func (store *Store) fastImportInput(ctx context.Context, changed []string) *bytes.Buffer {
	var input bytes.Buffer

	writeData := func(data []byte) {
		_, _ = fmt.Fprintf(&input, "data %d\n", len(data))
		input.Write(data)
		input.WriteByte('\n')
	}

	_, _ = fmt.Fprintf(&input, "commit %s\ncommitter slopelint <slopelint> %d +0000\n",
		store.ref, time.Now().Unix())

	writeData([]byte("slopelint: cached records\n"))

	if store.localCommit != "" {
		_, _ = fmt.Fprintf(&input, "from %s\n", store.localCommit)
	}

	if store.fetchedCommit != "" && store.fetchedCommit != store.localCommit &&
		(store.localCommit == "" || !store.isAncestor(ctx, store.fetchedCommit, store.localCommit)) {
		_, _ = fmt.Fprintf(&input, "merge %s\n", store.fetchedCommit)
	}

	for _, path := range changed {
		_, _ = fmt.Fprintf(&input, "M %s %s %s\n", fileMode, store.entries[path], path)
	}

	for path, data := range store.pending {
		_, _ = fmt.Fprintf(&input, "M %s inline %s\n", fileMode, path)

		writeData(data)
	}

	input.WriteString("done\n")

	return &input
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
func (store *Store) network(ctx context.Context, args ...string) (string, error) {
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

	return store.run(ctx, env, nil, args...)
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
