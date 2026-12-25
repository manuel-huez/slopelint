package lint

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // Git SHA-1 object IDs are content identities, not security proofs.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
	"golang.org/x/mod/modfile"
)

const (
	gitListFilesCommand = "ls-files"
	goModFilename       = "go.mod"
	goSumFilename       = "go.sum"
)

var repoAnalysisSourcePathspecs = []string{
	"*.go",
	goModFilename,
	goSumFilename,
	"go.work",
	"go.work.sum",
	"*.c",
	"*.cc",
	"*.cpp",
	"*.cxx",
	"*.h",
	"*.hh",
	"*.hpp",
	"*.m",
	"*.mm",
	"*.s",
	"*.S",
	"*.f",
	"*.F",
	"*.for",
	"*.f90",
}

func repoAnalysisCacheKey(
	patterns []string,
	dir string,
	opts Options,
	similarity *SimilarityOptions,
) (string, string, error) {
	if similarity != nil &&
		(similarity.embedder != nil || similarity.describer != nil || similarity.reviewer != nil) {
		return "", "", errAnalysisCacheDisabled
	}

	buildID, err := analysisCacheBuildID(opts)
	if err != nil {
		return "", "", err
	}

	maxStates := opts.MaxStates
	if maxStates <= 0 {
		maxStates = 32
	}

	if len(patterns) == 0 {
		patterns = []string{allPackagesPattern}
	}

	location, err := repositoryCacheLocationForDir(dir)
	if err != nil {
		return "", "", err
	}

	absoluteDir := filepath.Join(
		location.sourceRoot,
		filepath.FromSlash(location.relativeDir),
	)

	goEnvironment, goWork, err := repoAnalysisGoEnvironment(
		absoluteDir,
		location.sourceRoot,
	)
	if err != nil {
		return "", "", err
	}

	sourceDigest, err := repoAnalysisSourceDigest(
		absoluteDir,
		patterns,
		goWork,
		location,
	)
	if err != nil {
		return "", "", err
	}

	fingerprint := struct {
		Schema      int                                `json:"schema"`
		BuildID     string                             `json:"build_id"`
		Dir         string                             `json:"dir"`
		Patterns    []string                           `json:"patterns"`
		MaxStates   int                                `json:"max_states"`
		ClosedWorld bool                               `json:"closed_world"`
		GoRuntime   string                             `json:"go_runtime"`
		GoEnv       string                             `json:"go_env"`
		Source      string                             `json:"source"`
		Similarity  *repoAnalysisSimilarityFingerprint `json:"similarity,omitempty"`
	}{
		Schema:      analysisCacheSchema,
		BuildID:     buildID,
		Dir:         location.relativeDir,
		Patterns:    append([]string(nil), patterns...),
		MaxStates:   maxStates,
		ClosedWorld: opts.ClosedWorld,
		GoRuntime:   runtime.Version() + "/" + runtime.GOOS + "/" + runtime.GOARCH,
		GoEnv:       goEnvironment,
		Source:      sourceDigest,
		Similarity:  repoAnalysisSimilarityKey(similarity),
	}

	key, err := analysisCacheFingerprintKey(fingerprint)

	return key, location.sourceRoot, err
}

type repositoryCacheLocation struct {
	sourceRoot   string
	identity     string
	relativeDir  string
	objectFormat string
	git          bool
}

func repositoryCacheLocationForDir(dir string) (repositoryCacheLocation, error) {
	absoluteDir, err := filepath.Abs(dir)
	if err != nil {
		return repositoryCacheLocation{}, err
	}

	resolvedDir := absoluteDir
	if resolved, resolveErr := filepath.EvalSymlinks(resolvedDir); resolveErr == nil {
		resolvedDir = resolved
	}

	location, gitErr := repoAnalysisGitLocation(resolvedDir)
	if gitErr != nil {
		sourceRoot, err := findSourceRoot(resolvedDir)
		if err != nil {
			return repositoryCacheLocation{}, err
		}

		location = repositoryCacheLocation{sourceRoot: sourceRoot, identity: sourceRoot}
	}

	relativeDir, err := filepath.Rel(location.sourceRoot, resolvedDir)
	if err != nil || !filepath.IsLocal(relativeDir) {
		return repositoryCacheLocation{}, errAnalysisCacheDisabled
	}

	relativeRoot, err := filepath.Rel(resolvedDir, location.sourceRoot)
	if err != nil {
		return repositoryCacheLocation{}, err
	}

	location.sourceRoot = filepath.Clean(filepath.Join(absoluteDir, relativeRoot))
	location.identity = filepath.Clean(location.identity)
	location.relativeDir = filepath.ToSlash(relativeDir)

	return location, nil
}

type repoAnalysisSimilarityFingerprint struct {
	Schema            int               `json:"schema"`
	Model             string            `json:"model"`
	Threshold         float64           `json:"threshold"`
	Descriptions      bool              `json:"descriptions"`
	DescriptionSchema int               `json:"description_schema,omitempty"`
	DescriptionModel  string            `json:"description_model,omitempty"`
	DescriptionEffort string            `json:"description_effort,omitempty"`
	DescriptionMode   string            `json:"description_mode,omitempty"`
	Review            *codeReviewPolicy `json:"review,omitempty"`
}

func repoAnalysisSimilarityKey(
	opts *SimilarityOptions,
) *repoAnalysisSimilarityFingerprint {
	if opts == nil {
		return nil
	}

	fingerprint := &repoAnalysisSimilarityFingerprint{
		Schema:    similaritySchema,
		Model:     opts.embeddingModel(),
		Threshold: opts.threshold(),
	}

	mode := strings.ToLower(strings.TrimSpace(os.Getenv(codexEnv)))
	fingerprint.DescriptionMode = mode
	codexPath, _ := exec.LookPath("codex")

	if mode != offText &&
		(opts.describer != nil || codexPath != "") {
		fingerprint.Descriptions = true
		fingerprint.DescriptionSchema = similarityDescriptionPromptSchema
		fingerprint.DescriptionModel = similarityDescriptionModel
		fingerprint.DescriptionEffort = similarityDescriptionEffort
		fingerprint.Review = &codeReviewCurrentPolicy
	}

	return fingerprint
}

func repoAnalysisGoEnvironment(dir, sourceRoot string) (string, string, error) {
	// Leave out machine paths (GOROOT, GOPATH, GOMODCACHE) so other machines
	// share keys: GOVERSION names the toolchain, and go.sum the modules.
	names := []string{
		"AR",
		"CC",
		"CGO_ENABLED",
		"CGO_CFLAGS",
		"CGO_CPPFLAGS",
		"CGO_CXXFLAGS",
		"CGO_FFLAGS",
		"CGO_LDFLAGS",
		"CXX",
		"FC",
		"GO111MODULE",
		"GO386",
		"GOAMD64",
		"GOARCH",
		"GOARM",
		"GOARM64",
		"GOEXPERIMENT",
		"GOFLAGS",
		"GOMIPS",
		"GOMIPS64",
		"GOOS",
		"GOPPC64",
		"GORISCV64",
		"GOTOOLCHAIN",
		"GOVERSION",
		"GOWASM",
		"GOWORK",
		"PKG_CONFIG",
	}

	cmd := exec.Command("go", append([]string{"env", "-json"}, names...)...)
	cmd.Dir = dir

	output, err := cmd.Output()
	if err != nil {
		return "", "", err
	}

	var environment map[string]string
	if err := json.Unmarshal(output, &environment); err != nil {
		return "", "", err
	}

	// Git worktrees relocate checkout-owned paths without changing build semantics.
	// Normalize those paths so identical linked worktrees share exact-result cache keys.
	goWork := environment["GOWORK"]
	for name, value := range environment {
		environment[name] = strings.ReplaceAll(value, sourceRoot, "$WORKTREE")
	}

	normalized, err := json.Marshal(environment)
	if err != nil {
		return "", "", err
	}

	return string(normalized), goWork, nil
}

func repoAnalysisSourceDigest(
	dir string,
	patterns []string,
	goWork string,
	location repositoryCacheLocation,
) (string, error) {
	if !repoAnalysisLocalPatterns(patterns) {
		return "", errAnalysisCacheDisabled
	}

	if location.git {
		submodulesSupported, submoduleErr := repoAnalysisSubmodulesSupported(
			location.sourceRoot,
		)
		if submoduleErr != nil {
			return "", submoduleErr
		}

		if !submodulesSupported {
			return "", errAnalysisCacheDisabled
		}

		if err := repoAnalysisExternalModuleCheck(
			dir,
			location.sourceRoot,
			goWork,
		); err != nil {
			return "", err
		}

		moduleRoot, err := findSourceRoot(dir)
		if err != nil {
			return "", err
		}

		// Only Git lists the tracked script files that slopelint lints, and
		// .gitattributes marks the third-party ones it skips.
		return repoAnalysisGitDigest(
			location.sourceRoot,
			moduleRoot,
			location.objectFormat,
			slices.Concat(
				repoAnalysisSourcePathspecs,
				scriptPathspecs,
				[]string{"*.gitattributes"},
			),
		)
	}

	if err := repoAnalysisExternalModuleCheck(
		dir,
		location.sourceRoot,
		goWork,
	); err != nil {
		return "", err
	}

	return repoAnalysisWalkDigest(location.sourceRoot, repoAnalysisSourcePathspecs)
}

func repoAnalysisLocalPatterns(patterns []string) bool {
	for _, pattern := range patterns {
		if pattern == "." || pattern == allPackagesPattern {
			continue
		}

		if !strings.HasPrefix(pattern, "./") {
			return false
		}

		path := strings.TrimSuffix(strings.TrimPrefix(pattern, "./"), "/...")
		for component := range strings.SplitSeq(filepath.ToSlash(path), "/") {
			if component == ".." || repoAnalysisIgnoredDirectory(component) {
				return false
			}
		}
	}

	return true
}

// repoAnalysisGitLocation returns the resolved git root, object format, and
// common git directory as cache identity; relativeDir is left to the caller.
func repoAnalysisGitLocation(dir string) (repositoryCacheLocation, error) {
	const gitInfoFieldCount = 3

	cmd := exec.Command(
		"git",
		"rev-parse",
		"--show-toplevel",
		"--show-object-format",
		"--git-common-dir",
	)
	cmd.Dir = dir

	output, err := cmd.Output()
	if err != nil {
		return repositoryCacheLocation{}, err
	}

	fields := bytes.Split(bytes.TrimSpace(output), []byte{'\n'})
	if len(fields) != gitInfoFieldCount {
		return repositoryCacheLocation{}, errors.New(
			"git did not return repository root, object format, and common directory",
		)
	}

	root := filepath.Clean(string(fields[0]))
	commonDir := filepath.Clean(string(fields[2]))

	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root, commonDir)
	}

	if resolved, resolveErr := filepath.EvalSymlinks(commonDir); resolveErr == nil {
		commonDir = resolved
	}

	return repositoryCacheLocation{
		sourceRoot:   root,
		identity:     commonDir,
		objectFormat: string(fields[1]),
		git:          true,
	}, nil
}

func repoAnalysisGitDigest(
	root string,
	moduleRoot string,
	objectFormat string,
	pathspecs []string,
) (string, error) {
	var (
		files     map[string]string
		modified  []byte
		untracked []byte
		errs      [3]error
		jobs      sync.WaitGroup
	)

	jobs.Go(func() {
		files, errs[0] = repoAnalysisGitIndex(root, pathspecs)
	})
	jobs.Go(func() {
		modified, errs[1] = repoAnalysisGitOutput(
			root,
			"modified files",
			[]string{"diff-files", "--name-only", "-z", "--"},
			pathspecs...,
		)
	})
	jobs.Go(func() {
		untracked, errs[2] = repoAnalysisGitOutput(
			root,
			"untracked files",
			[]string{gitListFilesCommand, "--others", "--exclude-standard", "-z", "--"},
			pathspecs...,
		)
	})
	jobs.Wait()

	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}

	for _, paths := range [][]byte{modified, untracked} {
		if err := repoAnalysisApplyWorktree(files, paths, root, objectFormat); err != nil {
			return "", err
		}
	}
	// Go names relevant ignored files without traversing tool caches.
	needsIgnoredScan, err := repoAnalysisApplyListedInputs(
		files,
		root,
		moduleRoot,
		objectFormat,
	)
	if err != nil {
		return "", err
	}

	if needsIgnoredScan {
		// Cgo can include ignored headers outside package directories. Ask
		// Git for directory names so we can skip excluded trees before
		// listing their contents. Only tracked scripts are linted.
		ignored, err := repoAnalysisGitOutput(
			root,
			"ignored files",
			[]string{
				gitListFilesCommand,
				"--others",
				"--ignored",
				"--directory",
				"--exclude-standard",
				"-z",
				"--",
			},
			repoAnalysisSourcePathspecs...,
		)
		if err != nil {
			return "", err
		}

		if err := repoAnalysisApplyWorktree(files, ignored, root, objectFormat); err != nil {
			return "", err
		}
	}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}

	sort.Strings(names)

	digest := sha256.New()
	for _, name := range names {
		_, _ = digest.Write([]byte(name))
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write([]byte(files[name]))
		_, _ = digest.Write([]byte{0})
	}

	return hex.EncodeToString(digest.Sum(nil)), nil
}

func repoAnalysisGitIndex(root string, pathspecs []string) (map[string]string, error) {
	index, err := repoAnalysisGitOutput(
		root,
		"tracked files",
		[]string{gitListFilesCommand, "--stage", "-z", "--"},
		pathspecs...,
	)
	if err != nil {
		return nil, err
	}

	files := make(map[string]string)

	for record := range bytes.SplitSeq(index, []byte{0}) {
		if len(record) == 0 {
			continue
		}

		metadata, path, found := bytes.Cut(record, []byte{'\t'})

		fields := bytes.Fields(metadata)
		if !found || len(fields) != 3 || string(fields[2]) != "0" {
			return nil, errAnalysisCacheDisabled
		}

		files[string(path)] = string(fields[1])
	}

	return files, nil
}

func repoAnalysisGitOutput(
	root string,
	subject string,
	args []string,
	pathspecs ...string,
) ([]byte, error) {
	cmd := exec.Command("git", append(args, pathspecs...)...)
	cmd.Dir = root

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("fingerprint %s: %w", subject, err)
	}

	return output, nil
}

func repoAnalysisApplyWorktree(
	files map[string]string,
	paths []byte,
	root string,
	objectFormat string,
) error {
	for path := range bytes.SplitSeq(paths, []byte{0}) {
		name := string(path)
		if len(name) == 0 {
			continue
		}

		skip, err := repoAnalysisExcludedWorktreePath(root, name)
		if err != nil {
			return err
		}

		if skip {
			continue
		}

		path := filepath.Join(root, name)
		if strings.HasSuffix(name, "/") {
			err = repoAnalysisWalkSources(
				path,
				repoAnalysisSourcePathspecs,
				repoAnalysisIgnoredNativeTree,
				func(file string) error {
					return repoAnalysisAddListedFile(files, root, file, objectFormat)
				},
			)
		} else {
			err = repoAnalysisAddListedFile(files, root, path, objectFormat)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

func repoAnalysisExcludedWorktreePath(root, name string) (bool, error) {
	// Go excludes hidden, underscore, and testdata directory trees. Script
	// files keep underscore directories such as __tests__ but skip hidden,
	// testdata, and installed or vendored dependency trees. A nested go.mod
	// does not bound them: repositories add one to hide script trees from Go.
	components := strings.Split(filepath.ToSlash(name), "/")
	dirs := components[:len(components)-1]

	if outline.LanguageFor(name) != "" {
		return slices.ContainsFunc(dirs, func(dir string) bool {
			return dir == "node_modules" || dir == "vendor" || dir == "testdata" ||
				strings.HasPrefix(dir, ".")
		}), nil
	}

	if slices.ContainsFunc(dirs, repoAnalysisIgnoredNativeTree) {
		return true, nil
	}

	// An ignored directory may itself be a nested Go module.
	dir := filepath.Dir(name)
	if strings.HasSuffix(name, "/") {
		dir = filepath.Clean(name)
	}

	for ; dir != "."; dir = filepath.Dir(dir) {
		_, err := os.Stat(filepath.Join(root, dir, goModFilename))
		if err == nil {
			return true, nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}

	return false, nil
}

func repoAnalysisBlobID(root, name, objectFormat string) (string, error) {
	path := filepath.Join(root, filepath.FromSlash(name))

	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	if !info.Mode().IsRegular() {
		return "", errAnalysisCacheDisabled
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	var objectHash hash.Hash

	switch objectFormat {
	case "sha1":
		objectHash = sha1.New() //nolint:gosec // Must match Git's configured object format.
	case "sha256":
		objectHash = sha256.New()
	default:
		return "", errAnalysisCacheDisabled
	}

	_, _ = objectHash.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	_, _ = objectHash.Write(content)

	return hex.EncodeToString(objectHash.Sum(nil)), nil
}

func repoAnalysisWalkDigest(
	root string,
	pathspecs []string,
) (string, error) {
	hash := sha256.New()

	err := repoAnalysisWalkSources(
		root,
		pathspecs,
		repoAnalysisIgnoredDirectory,
		func(path string) error {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			_, _ = hash.Write([]byte(filepath.ToSlash(relative)))
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write(content)
			_, _ = hash.Write([]byte{0})

			return nil
		},
	)
	if err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Go ignores hidden trees and nested modules. Ignored Cgo inputs can
// include vendored headers even when Go does not list them as package files.
func repoAnalysisWalkSources(
	root string,
	pathspecs []string,
	skipDirectory func(string) bool,
	add func(string) error,
) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !entry.IsDir() {
			if repoAnalysisSourceFile(entry.Name(), pathspecs) {
				return add(path)
			}

			return nil
		}

		if path == root {
			return nil
		}

		if skipDirectory(entry.Name()) {
			return filepath.SkipDir
		}

		if _, err := os.Stat(filepath.Join(path, goModFilename)); err == nil {
			return filepath.SkipDir
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	})
}

func repoAnalysisSubmodulesSupported(root string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, ".gitmodules")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}

		return false, err
	}

	cmd := exec.Command("git", gitListFilesCommand, "--stage", "-z")
	cmd.Dir = root

	output, err := cmd.Output()
	if err != nil {
		return false, err
	}

	for record := range bytes.SplitSeq(output, []byte{0}) {
		metadata, path, found := bytes.Cut(record, []byte{'\t'})
		if !found || !bytes.HasPrefix(metadata, []byte("160000 ")) {
			continue
		}

		ignored := false

		for component := range strings.SplitSeq(filepath.ToSlash(string(path)), "/") {
			if repoAnalysisIgnoredDirectory(component) {
				ignored = true
				break
			}
		}

		if !ignored {
			return false, nil
		}
	}

	return true, nil
}

func repoAnalysisIgnoredDirectory(name string) bool {
	return name == "vendor" || repoAnalysisIgnoredNativeTree(name)
}

func repoAnalysisIgnoredNativeTree(name string) bool {
	return name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

func repoAnalysisSourceFile(name string, pathspecs []string) bool {
	for _, pattern := range pathspecs {
		if strings.HasPrefix(pattern, "*.") && strings.HasSuffix(name, pattern[1:]) {
			return true
		}

		if name == pattern {
			return true
		}
	}

	return false
}

func repoAnalysisExternalModuleCheck(dir, cacheRoot, goWork string) error {
	if goWork != "" && goWork != offText {
		return errAnalysisCacheDisabled
	}

	moduleRoot, err := findSourceRoot(dir)
	if err != nil {
		return err
	}

	_, err = repoAnalysisReplacementRoots(moduleRoot, cacheRoot)

	return err
}

func repoAnalysisReplacementRoots(moduleRoot, cacheRoot string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(moduleRoot, goModFilename))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	parsed, err := modfile.Parse(goModFilename, data, nil)
	if err != nil {
		return nil, err
	}

	var roots []string

	for _, replacement := range parsed.Replace {
		if replacement.New.Version != "" || !modfile.IsDirectoryPath(replacement.New.Path) {
			continue
		}

		path := replacement.New.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(moduleRoot, path)
		}

		if relative, relErr := filepath.Rel(cacheRoot, path); relErr != nil ||
			relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, errAnalysisCacheDisabled
		}

		roots = append(roots, path)
	}

	return roots, nil
}
