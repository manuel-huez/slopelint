package lint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/manuel-huez/slopelint/internal/gitref"
	flowcheck "github.com/manuel-huez/slopelint/internal/lint/flow"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
	"golang.org/x/tools/go/analysis"
)

// Bump when the persisted cache/replay format changes. Analysis keys track builds.
const analysisCacheSchema = 14

const analysisCacheTypeDigestRefreshLimit = 8

const unsafeImportPath = "unsafe"

const cacheDirPerm = 0o755

const sharedCacheInterval = time.Minute

const repoAnalysisCacheHitName = "repo"

const repoBehaviorCacheHitName = "behavior"

var errAnalysisCacheDisabled = errors.New("analysis cache disabled")

func slopelintCacheRoot(dir string, elem ...string) (string, error) {
	if dir == "" {
		userCacheDir, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}

		dir = filepath.Join(userCacheDir, "slopelint")
	}

	return filepath.Join(append([]string{dir}, elem...)...), nil
}

type analysisCache struct {
	path       string
	sourceRoot string
	shared     *sharedCache
}

type repoAnalysisCache struct {
	path       string
	sourceRoot string
	shared     *sharedCache
}

type analysisCacheEntry struct {
	Issues       []analysisCacheIssue        `json:"issues"`
	Exports      []analysisCacheExport       `json:"exports"`
	Dependencies []analysisCacheImportedFact `json:"dependencies,omitempty"`
}

type analysisCacheIssue struct {
	Filename string `json:"filename"`
	FileID   string `json:"file_id"`
	Offset   int    `json:"offset"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Kind     string `json:"kind"`
	Message  string `json:"message"`
}

type analysisCacheExport struct {
	FuncKey string          `json:"func_key"`
	Fact    callSummaryFact `json:"fact"`
}

type analysisCacheFingerprint struct {
	Schema        int                         `json:"schema"`
	BuildID       string                      `json:"build_id"`
	Package       string                      `json:"package"`
	MaxStates     int                         `json:"max_states"`
	Executable    analysisCacheExecutable     `json:"executable"`
	Files         []analysisCacheFile         `json:"files"`
	ImportedFacts []analysisCacheImportedFact `json:"imported_facts"`
}

type analysisCacheExecutable struct {
	Path             string `json:"path"`
	Size             int64  `json:"size"`
	ModTimeUnixNanos int64  `json:"mod_time_unix_nanos"`
}

type analysisCacheFile struct {
	SHA256 string `json:"sha256"`
	Name   string `json:"name,omitempty"`
}

type analysisCacheImportedFact struct {
	FuncKey string          `json:"func_key"`
	Present bool            `json:"present"`
	Fact    callSummaryFact `json:"fact"`
}

func analysisCacheForSourceRoot(
	sourceRoot string,
	opts Options,
	namespace string,
	keyForPackage func() (string, error),
) (*analysisCache, error) {
	if !opts.CacheEnabled {
		return nil, errAnalysisCacheDisabled
	}

	root, err := analysisCacheRoot(opts.cacheDir)
	if err != nil {
		return nil, err
	}

	key, err := keyForPackage()
	if err != nil {
		return nil, err
	}

	return &analysisCache{
		path:       filepath.Join(root, namespace, key[:2], key[2:]+".json"),
		sourceRoot: sourceRoot,
		shared:     opts.shared,
	}, nil
}

func newRepoAnalysisCache(
	patterns []string,
	dir string,
	opts Options,
	similarity *SimilarityOptions,
) (*repoAnalysisCache, error) {
	if !opts.CacheEnabled {
		return nil, errAnalysisCacheDisabled
	}

	root, err := analysisCacheRoot(opts.cacheDir)
	if err != nil {
		return nil, err
	}

	key, sourceRoot, err := repoAnalysisCacheKey(patterns, dir, opts, similarity)
	if err != nil {
		return nil, err
	}

	return &repoAnalysisCache{
		path:       filepath.Join(root, "repo", key[:2], key[2:]+".json"),
		sourceRoot: sourceRoot,
		shared:     opts.shared,
	}, nil
}

// CacheEnabledFromEnv reports whether SLOPELINT_CACHE leaves persistent cache enabled.
func CacheEnabledFromEnv() bool {
	value := strings.TrimSpace(os.Getenv("SLOPELINT_CACHE"))
	if value == "" {
		return true
	}

	switch strings.ToLower(value) {
	case zeroIntText, boolFalseText, offText, "no":
		return false
	default:
		return true
	}
}

func analysisCacheImportedFacts(
	pass *analysis.Pass,
	pkg *LoadedPackage,
) []analysisCacheImportedFact {
	if pass.AllObjectFacts == nil {
		return nil
	}

	facts := pass.AllObjectFacts()
	if len(facts) == 0 {
		return nil
	}

	out := make([]analysisCacheImportedFact, 0, len(facts))

	for _, objectFact := range facts {
		fn, ok := objectFact.Object.(*types.Func)
		if !ok || fn == nil {
			continue
		}

		fact, ok := objectFact.Fact.(*callSummaryFact)
		if !ok || fact == nil {
			continue
		}

		if fn.Pkg() != nil && fn.Pkg().Path() == pkg.ImportPath {
			continue
		}

		out = append(out, analysisCacheImportedFact{
			FuncKey: smellcheck.FuncObjectKey(fn),
			Present: true,
			Fact:    *cloneCallSummaryFact(fact),
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].FuncKey < out[j].FuncKey
	})

	return out
}

func (cache *analysisCache) load() (*analysisCacheEntry, bool) {
	if cache == nil {
		return nil, false
	}

	return loadAnalysisCacheEntry(cache.shared, cache.path)
}

func (cache *repoAnalysisCache) load() (*analysisCacheEntry, bool) {
	if cache == nil {
		return nil, false
	}

	return loadAnalysisCacheEntry(cache.shared, cache.path)
}

func (cache *repoAnalysisCache) withShared(shared *sharedCache) *repoAnalysisCache {
	if cache != nil {
		cache.shared = shared
	}

	return cache
}

func (cache *repoAnalysisCache) replay(opts Options) ([]Issue, bool) {
	// A report needs the live decisions. Still store the diagnostics so
	// the next ordinary scan can replay them, including from the Git ref.
	if opts.BranchReport != nil {
		return nil, false
	}

	entry, ok := cache.load()
	if !ok {
		return nil, false
	}

	return replayRepoAnalysisCache(entry, opts.CacheHitHook, cache.sourceRoot)
}

func loadAnalysisCacheEntry(shared *sharedCache, path string) (*analysisCacheEntry, bool) {
	data, ok := shared.load(path)
	if !ok {
		return nil, false
	}

	var entry analysisCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, false
	}

	return &entry, true
}

func (cache *repoAnalysisCache) store(issues []Issue) error {
	if cache == nil {
		return nil
	}

	entry, err := withAnalysisCacheIssues(
		analysisCacheEntry{},
		issues,
		cache.sourceRoot,
		issuePosition,
	)
	if err != nil {
		return err
	}

	return writeAnalysisCacheEntry(cache.shared, cache.path, entry)
}

func writeAnalysisCacheEntry(shared *sharedCache, path string, entry analysisCacheEntry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}

	return shared.store(path, data)
}

func writeFileAtomically(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, cacheDirPerm); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	// Cache pruning removes empty directories, also one just created here.
	if errors.Is(err, fs.ErrNotExist) {
		if err = os.MkdirAll(dir, cacheDirPerm); err == nil {
			tmp, err = os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
		}
	}

	if err != nil {
		return err
	}

	name := tmp.Name()

	defer func() {
		_ = os.Remove(name)
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(name, path)
}

func withAnalysisCacheIssues(
	entry analysisCacheEntry,
	issues []Issue,
	sourceRoot string,
	position func(Issue) token.Position,
) (analysisCacheEntry, error) {
	entry.Issues = make([]analysisCacheIssue, 0, len(issues))
	fileIDs := make(map[string]string)

	for _, issue := range issues {
		pos := position(issue)
		if pos.Filename == "" || pos.Offset < 0 {
			return analysisCacheEntry{}, errors.New(
				"cannot cache issue without stable source position",
			)
		}

		relativePath, err := filepath.Rel(sourceRoot, pos.Filename)
		if err != nil || !filepath.IsLocal(relativePath) {
			return analysisCacheEntry{}, errAnalysisCacheDisabled
		}

		fileID := fileIDs[pos.Filename]
		if fileID == "" {
			content, readErr := os.ReadFile(pos.Filename)
			if readErr != nil {
				return analysisCacheEntry{}, readErr
			}

			digest := sha256.Sum256(content)
			fileID = hex.EncodeToString(digest[:])
			fileIDs[pos.Filename] = fileID
		}

		entry.Issues = append(entry.Issues, analysisCacheIssue{
			Filename: filepath.ToSlash(relativePath),
			FileID:   fileID,
			Offset:   pos.Offset,
			Line:     pos.Line,
			Column:   pos.Column,
			Kind:     issue.Kind,
			Message:  issue.Message,
		})
	}

	return entry, nil
}

func cachedExportsForLinter(l *linter) []analysisCacheExport {
	var out []analysisCacheExport

	l.forEachExport(func(export flowcheck.Export) {
		out = append(out, analysisCacheExport{
			FuncKey: export.Key,
			Fact:    *callSummaryFactFromSummary(export.Summary),
		})
	})

	sort.Slice(out, func(i, j int) bool {
		return out[i].FuncKey < out[j].FuncKey
	})

	return out
}

func replayAnalysisCache(
	pass *analysis.Pass,
	pkg *LoadedPackage,
	entry *analysisCacheEntry,
	cacheHitHook func(string),
) ([]Issue, bool) {
	if entry == nil {
		return nil, false
	}

	funcs := packageFuncObjects(pkg)
	for _, export := range entry.Exports {
		obj := funcs[export.FuncKey]
		if obj == nil {
			return nil, false
		}

		fact := cloneCallSummaryFact(&export.Fact)
		pass.ExportObjectFact(obj.Origin(), fact)
	}

	files, filesByContent, err := packageCacheFiles(pass.Files, pass.Fset, pkg.Dir)
	if err != nil {
		return nil, false
	}

	issues := make([]Issue, 0, len(entry.Issues))

	for _, cached := range entry.Issues {
		file := cachedFile(cached, files, filesByContent)
		if file == nil || cached.Offset < 0 || cached.Offset > file.Size() {
			return nil, false
		}

		issues = append(issues, Issue{
			Pos:     file.Pos(cached.Offset),
			Kind:    cached.Kind,
			Message: cached.Message,
			fset:    pass.Fset,
		})
	}

	if cacheHitHook != nil {
		cacheHitHook(pkg.ImportPath)
	}

	return issues, true
}

func replayRepoAnalysisCache(
	entry *analysisCacheEntry,
	cacheHitHook func(string),
	sourceRoot string,
) ([]Issue, bool) {
	issues, ok := replayPositionedAnalysisIssues(entry, sourceRoot)
	if !ok {
		return nil, false
	}

	if cacheHitHook != nil {
		cacheHitHook(repoAnalysisCacheHitName)
	}

	return issues, true
}

func replayStandaloneAnalysisCache(
	entry *analysisCacheEntry,
	summaries map[string]flowcheck.CallSummary,
	cacheHitHook func(string),
	importPath string,
	files []analysisCacheSourceFile,
) ([]Issue, []analysisCacheExport, bool) {
	if entry == nil {
		return nil, nil, false
	}

	if !analysisCacheDependenciesMatch(entry.Dependencies, summaries) {
		return nil, nil, false
	}

	exports, ok := validAnalysisCacheExports(entry.Exports)
	if !ok {
		return nil, nil, false
	}

	issues, ok := replayStandaloneAnalysisIssues(entry, files)
	if !ok {
		return nil, nil, false
	}

	if cacheHitHook != nil {
		cacheHitHook(importPath)
	}

	return issues, exports, true
}

func analysisCacheDependenciesMatch(
	cached []analysisCacheImportedFact,
	summaries map[string]flowcheck.CallSummary,
) bool {
	dependencies := make(map[string]struct{}, len(cached))
	for _, dependency := range cached {
		if dependency.FuncKey == "" {
			return false
		}

		if _, duplicate := dependencies[dependency.FuncKey]; duplicate {
			return false
		}

		dependencies[dependency.FuncKey] = struct{}{}

		current, present := summaries[dependency.FuncKey]
		if present != dependency.Present {
			return false
		}

		if present && !flowcheck.CallSummaryEqual(current, callSummaryFromFact(&dependency.Fact)) {
			return false
		}
	}

	return true
}

func validAnalysisCacheExports(
	cached []analysisCacheExport,
) ([]analysisCacheExport, bool) {
	exports := make([]analysisCacheExport, len(cached))
	seen := make(map[string]struct{}, len(cached))

	for index, export := range cached {
		if export.FuncKey == "" {
			return nil, false
		}

		if _, duplicate := seen[export.FuncKey]; duplicate {
			return nil, false
		}

		seen[export.FuncKey] = struct{}{}
		exports[index] = analysisCacheExport{
			FuncKey: export.FuncKey,
			Fact:    *cloneCallSummaryFact(&export.Fact),
		}
	}

	return exports, true
}

func replayPositionedAnalysisIssues(
	entry *analysisCacheEntry,
	sourceRoot string,
) ([]Issue, bool) {
	if entry == nil {
		return nil, false
	}

	issues := make([]Issue, 0, len(entry.Issues))

	for _, cached := range entry.Issues {
		if !validCachedAnalysisIssue(cached) {
			return nil, false
		}

		issues = append(issues, Issue{
			Kind:    cached.Kind,
			Message: cached.Message,
			position: token.Position{
				Filename: filepath.Join(sourceRoot, filepath.FromSlash(cached.Filename)),
				Offset:   cached.Offset,
				Line:     cached.Line,
				Column:   cached.Column,
			},
		})
	}

	return issues, true
}

func replayStandaloneAnalysisIssues(
	entry *analysisCacheEntry,
	files []analysisCacheSourceFile,
) ([]Issue, bool) {
	var (
		filesByPath    = make(map[string]*analysisCacheSourceFile, len(files))
		filesByContent = make(map[string][]*analysisCacheSourceFile, len(files))
	)

	for index := range files {
		file := &files[index]
		filesByPath[file.RelativePath] = file
		filesByContent[file.SHA256] = append(filesByContent[file.SHA256], file)
	}

	issues := make([]Issue, 0, len(entry.Issues))

	for _, cached := range entry.Issues {
		if !validCachedAnalysisIssue(cached) {
			return nil, false
		}

		file := cachedFile(cached, filesByPath, filesByContent)
		if file == nil || cached.Offset > file.Size {
			return nil, false
		}

		issues = append(issues, Issue{
			Kind:    cached.Kind,
			Message: cached.Message,
			position: token.Position{
				Filename: file.Name,
				Offset:   cached.Offset,
				Line:     cached.Line,
				Column:   cached.Column,
			},
		})
	}

	return issues, true
}

// cachedFile returns the file a cached issue names when its content still
// matches, else the only file with that content, else the zero value.
func cachedFile[F comparable](
	cached analysisCacheIssue,
	files map[string]F,
	filesByContent map[string][]F,
) F {
	candidates := filesByContent[cached.FileID]
	if hinted, ok := files[cached.Filename]; ok && slices.Contains(candidates, hinted) {
		return hinted
	}

	if len(candidates) == 1 {
		return candidates[0]
	}

	var zero F

	return zero
}

func validCachedAnalysisIssue(cached analysisCacheIssue) bool {
	return cached.Filename != "" && filepath.IsLocal(cached.Filename) &&
		len(cached.FileID) == sha256.Size*2 && cached.Offset >= 0 &&
		cached.Line > 0 && cached.Column > 0
}

func packageFuncObjects(pkg *LoadedPackage) map[string]*types.Func {
	return flowcheck.PackageFuncObjects(&flowcheck.Package{
		Files:     pkg.Files,
		FSet:      pkg.FSet,
		TypesPkg:  pkg.TypesPkg,
		TypesInfo: pkg.TypesInfo,
	})
}

func packageCacheFiles(
	files []*ast.File,
	fset *token.FileSet,
	sourceRoot string,
) (map[string]*token.File, map[string][]*token.File, error) {
	byPath := make(map[string]*token.File, len(files))
	byContent := make(map[string][]*token.File, len(files))

	for _, file := range files {
		tokenFile := fset.File(file.Package)
		if tokenFile == nil {
			continue
		}

		relativePath, err := filepath.Rel(sourceRoot, tokenFile.Name())
		if err != nil || !filepath.IsLocal(relativePath) {
			continue
		}

		content, err := os.ReadFile(tokenFile.Name())
		if err != nil {
			return nil, nil, err
		}

		digest := sha256.Sum256(content)
		contentID := hex.EncodeToString(digest[:])
		byPath[filepath.ToSlash(relativePath)] = tokenFile
		byContent[contentID] = append(byContent[contentID], tokenFile)
	}

	return byPath, byContent, nil
}

func cloneCallSummaryFact(fact *callSummaryFact) *callSummaryFact {
	if fact == nil {
		return &callSummaryFact{}
	}

	return callSummaryFactFromSummary(callSummaryFromFact(fact))
}

// sharedCache reads and writes files under the cache root. In a Git
// repository it shares two cache folders through hidden refs of the same name:
// similarity-vN keeps Codex records and vectors and only adds to them, and
// analysis-vN holds the analysis results the last full run used. A nil
// sharedCache reads and writes only this machine's cache.
type sharedCache struct {
	sync.Mutex

	root           string
	similarityRoot string
	refs           map[string]*gitref.Store
	written        []string
}

// localCache reads and writes only this machine's cache.
func localCache(cacheDir string) (*sharedCache, error) {
	root, err := slopelintCacheRoot(cacheDir)
	if err != nil {
		return nil, err
	}

	similarityRoot, err := similarityVectorCacheRoot(cacheDir)
	if err != nil {
		return nil, err
	}

	return &sharedCache{
		root:           root,
		similarityRoot: similarityRoot,
		refs:           map[string]*gitref.Store{},
	}, nil
}

// openSharedCache returns nil when the cache is off.
func openSharedCache(ctx context.Context, dir string, opts Options) *sharedCache {
	if !opts.CacheEnabled {
		return nil
	}

	cache, err := localCache(opts.cacheDir)
	if err != nil {
		return nil
	}

	location, err := repositoryCacheLocationForDir(dir)
	if err != nil || !location.git {
		return cache
	}

	for folder, mode := range map[string]gitref.Mode{
		filepath.Base(cache.similarityRoot):              gitref.Append,
		fmt.Sprintf("analysis-v%d", analysisCacheSchema): gitref.Replace,
	} {
		ref, err := gitref.Open(ctx, location.sourceRoot, folder, mode)
		if err != nil {
			warnCache("could not read cache ref %s: %v", folder, err)
			continue
		}

		ref.StartFetch(ctx, func(err error) {
			warnCache("could not fetch cache ref %s: %v", folder, err)
		})
		cache.refs[folder] = ref
	}

	return cache
}

// pushUnsharedCache pushes model results that an earlier run could not, as when
// it ran offline. A replayed run has nothing else to share. Analysis results
// stay: the remote may hold those of a newer run.
func pushUnsharedCache(ctx context.Context, dir string, opts Options) {
	cache, err := localCache(opts.cacheDir)
	if err != nil {
		return
	}

	location, err := repositoryCacheLocationForDir(dir)
	if err != nil || !location.git {
		return
	}

	folder := filepath.Base(cache.similarityRoot)
	if err := gitref.PushUnshared(ctx, location.sourceRoot, folder); err != nil {
		warnCache("could not share cache ref %s: %v", folder, err)
	}
}

func (cache *sharedCache) sharedPath(path string) (*gitref.Store, string) {
	if cache == nil {
		return nil, ""
	}

	relative, err := filepath.Rel(cache.root, path)
	if err != nil || !filepath.IsLocal(relative) {
		return nil, ""
	}

	folder, rest, _ := strings.Cut(filepath.ToSlash(relative), "/")

	return cache.refs[folder], rest
}

func (cache *sharedCache) similarityScanRef(
	moduleRoot string,
	descriptions bool,
) similarityScanRef {
	if cache == nil {
		return similarityScanRef{}
	}

	location, err := repositoryCacheLocationForDir(moduleRoot)
	if err != nil || !location.git {
		return similarityScanRef{}
	}

	return similarityScanRef{
		store: cache.refs[fmt.Sprintf("analysis-v%d", analysisCacheSchema)],
		path: path.Join(
			"similarity",
			filepath.ToSlash(location.relativeDir),
			"descriptions-"+similarityDescriptionMode(descriptions)+similarityScanCacheExt,
		),
	}
}

// load reads path from this machine's cache, else from the ref. A file found
// only on disk joins the ref.
func (cache *sharedCache) load(path string) ([]byte, bool) {
	ref, shared := cache.sharedPath(path)

	if data, err := os.ReadFile(path); err == nil {
		refreshCacheEntry(path)

		if ref != nil {
			ref.Add(shared, data)
		}

		return data, true
	}

	if ref == nil {
		return nil, false
	}

	return ref.Load(shared)
}

func (cache *sharedCache) store(path string, data []byte) error {
	if err := writeFileAtomically(path, data); err != nil {
		return err
	}

	ref, shared := cache.sharedPath(path)
	if ref == nil {
		return nil
	}

	ref.Add(shared, data)

	cache.Lock()
	cache.written = append(cache.written, path)
	cache.Unlock()

	return nil
}

// shareEvery commits and pushes the model results at each tick until ctx
// ends, so a long run that dies has shared them. A failure ends it: flush
// tries again and warns. Files stay on disk for runs in other worktrees.
func (cache *sharedCache) shareEvery(ctx context.Context, ticks <-chan time.Time) {
	if cache == nil {
		return
	}

	ref := cache.refs[filepath.Base(cache.similarityRoot)]
	if ref == nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			if ref.Commit(ctx) != nil || ref.Push(ctx) != nil {
				return
			}
		}
	}
}

// flush commits the refs and pushes them when push is set. The analysis ref
// changes only when replaceAnalysis is set.
// Committed similarity files leave this machine's cache; older ones stay for
// other repositories. Failures only warn.
func (cache *sharedCache) flush(ctx context.Context, replaceAnalysis bool, push bool) {
	if cache == nil {
		return
	}

	for folder, ref := range cache.refs {
		ref.Close()

		if folder != filepath.Base(cache.similarityRoot) && !replaceAnalysis {
			continue
		}

		if err := ref.Commit(ctx); err != nil {
			warnCache("could not save cache ref %s: %v", folder, err)
			continue
		}

		if folder == filepath.Base(cache.similarityRoot) {
			cache.removeWritten(folder)
		}

		if push {
			if err := ref.Push(ctx); err != nil {
				warnCache("could not share cache ref %s: %v", folder, err)
			}
		}
	}
}

func (cache *sharedCache) removeWritten(folder string) {
	cache.Lock()
	defer cache.Unlock()

	for _, path := range cache.written {
		if strings.HasPrefix(path, filepath.Join(cache.root, folder)+string(filepath.Separator)) {
			_ = os.Remove(path)
		}
	}
}

func warnCache(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "slopelint: warning: "+format+"\n", args...)
}
