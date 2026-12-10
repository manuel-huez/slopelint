package lint

import (
	"context"
	"errors"
	"fmt"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	deadcodecheck "github.com/manuel-huez/slopelint/internal/lint/deadcode"
	flowcheck "github.com/manuel-huez/slopelint/internal/lint/flow"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

// LintRepository resolves patterns, replays valid cached analysis before type-checking,
// and runs semantic similarity when requested.
func LintRepository(
	ctx context.Context,
	patterns []string,
	dir string,
	opts Options,
	similarity *SimilarityOptions,
) ([]Issue, error) {
	if err := preflightSimilarityCI(dir, similarity); err != nil {
		return nil, err
	}

	cache, _ := newRepoAnalysisCache(patterns, dir, opts, similarity)
	if issues, ok := cache.replay(opts.CacheHitHook); ok {
		return issues, nil
	}

	// Only a run with work to do opens the shared cache, which fetches its refs.
	opts.shared = openSharedCache(ctx, dir, opts)
	similarity = similarity.withShared(opts.shared)

	// Only a run that analyzed the whole root replaces the analysis ref: a
	// replayed or partial run would drop results it did not use.
	replaceAnalysis := false

	defer func() { opts.shared.flush(ctx, replaceAnalysis, similarity.pushesCache()) }()

	if issues, ok := cache.withShared(opts.shared).replay(opts.CacheHitHook); ok {
		return issues, nil
	}

	issues, err := analyzeRepository(ctx, patterns, dir, opts, similarity)
	if err != nil {
		return nil, err
	}

	replaceAnalysis = scansWholeRoot(patterns, dir)

	persistRepoAnalysisResult(patterns, dir, opts, similarity, issues)

	return issues, nil
}

func analyzeRepository(
	ctx context.Context,
	patterns []string,
	dir string,
	opts Options,
	similarity *SimilarityOptions,
) ([]Issue, error) {
	scan, err := resolveRepoScan(patterns, dir)
	if err != nil {
		return nil, err
	}

	ignores := loadIgnores(scan.files())
	if scansWholeRoot(patterns, dir) {
		ignores.markComplete()
	}

	var (
		issues        []Issue
		candidates    chan []Issue
		similarityErr error
		similarityRun sync.WaitGroup
	)

	if similarity != nil && !similarity.CI {
		similarityPkgs, filesErr := similarityPackagesForTargets(scan.targets)
		if filesErr != nil {
			return nil, filesErr
		}

		// Changed blocks spend most local semantic time waiting on Codex and the
		// embedding server. Semantic checks parse their own syntax and share no
		// state with structural lint, so both run at once. Only code review waits
		// for the dropped-error candidates that structural lint finds.
		candidates = make(chan []Issue, 1)

		similarityRun.Go(func() {
			issues, similarityErr = checkSemanticCode(
				ctx,
				similarityPkgs,
				scan.scripts,
				*similarity,
				candidates,
				ignores,
			)
		})
	}

	packageIssues, err := lintPackageTargets(scan.targets, scan.byImportPath, opts)
	scriptIssues, scriptErr := lintScriptFiles(scan.scripts, scan.scriptRoot, opts)
	wideDirIssues, wideDirErr := checkWideDirectories(scan, dir)
	err = errors.Join(err, scriptErr, wideDirErr)
	packageIssues, found := splitCodeReviewCandidates(
		slices.Concat(packageIssues, scriptIssues, wideDirIssues),
	)

	if candidates != nil {
		if err == nil {
			candidates <- found
		}

		close(candidates)
	}

	similarityRun.Wait()

	if err = errors.Join(similarityErr, err); err != nil {
		return nil, err
	}

	issues = slices.Concat(
		issues,
		ignores.filter(packageIssues),
		ignores.invalid,
		ignores.stale(func(rule string) bool {
			return rule != similarityIssueKind
		}),
	)
	sortIssues(issues)

	return issues, nil
}

// repoScan is what the patterns match: Go packages, and the TypeScript and
// Python files under them.
type repoScan struct {
	targets      []*packageMeta
	byImportPath map[string]*packageMeta
	scriptRoot   string
	scripts      []string
}

// files lists every scanned source file, test files included.
func (scan repoScan) files() []string {
	files := slices.Clone(scan.scripts)

	for _, target := range scan.targets {
		for _, name := range slices.Concat(target.GoFiles, target.CgoFiles) {
			files = append(files, filepath.Join(target.Dir, name))
		}
	}

	return files
}

// scansWholeRoot reports whether the scan covers the whole source root, so an ignore no
// finding uses is stale rather than outside the scan. Duplicate and
// dead-code findings depend on what else is scanned.
func scansWholeRoot(patterns []string, dir string) bool {
	if len(patterns) > 0 && !slices.Equal(patterns, []string{allPackagesPattern}) {
		return false
	}

	absolute, err := filepath.Abs(dir)
	root, rootErr := findSourceRoot(dir)

	return err == nil && rootErr == nil && root == absolute
}

func resolveRepoScan(patterns []string, dir string) (repoScan, error) {
	var (
		scan repoScan
		err  error
	)

	scan.targets, scan.byImportPath, err = resolvePackageMetadata(patterns, dir)
	if err != nil {
		return repoScan{}, err
	}

	scan.scriptRoot, scan.scripts, err = patternScriptFiles(patterns, dir)
	if err != nil {
		return repoScan{}, err
	}

	if len(scan.targets) == 0 && len(scan.scripts) == 0 {
		return repoScan{}, errors.New("no Go packages or script files matched")
	}

	return scan, nil
}

func persistRepoAnalysisResult(
	patterns []string,
	dir string,
	opts Options,
	similarity *SimilarityOptions,
	issues []Issue,
) {
	// Similarity can update its committed stamp. Recompute the fast source key so
	// the stored result describes the state that the next command will observe.
	freshCache, err := newRepoAnalysisCache(patterns, dir, opts, similarity)
	if err != nil {
		return
	}

	_ = freshCache.store(issues)

	if similarity == nil || !similarity.CI {
		maybePruneCaches(opts.cacheDir)
	}
}

func preflightSimilarityCI(dir string, opts *SimilarityOptions) error {
	if opts == nil || !opts.CI {
		return nil
	}

	// Validate semantic attestation before structural lint starts Go or reads its
	// cache. CI never loads semantic models or recomputes duplicate analysis.
	root, err := findSourceRoot(dir)
	if err != nil {
		return err
	}

	stamp, err := loadSimilarityStamp(root)
	if err != nil {
		return err
	}

	if err := verifySimilarityStamp(stamp, stamp.SourceDigest, *opts); err != nil {
		return err
	}

	if stamp.RepositoryDigest == "" {
		return fmt.Errorf(
			"%s lacks a repository digest; run slopelint locally",
			similarityStampName,
		)
	}

	digest, err := similarityRepositoryDigest(root)
	if err != nil {
		return fmt.Errorf("verify %s repository digest: %w", similarityStampName, err)
	}

	if digest != stamp.RepositoryDigest {
		return fmt.Errorf(
			"%s is stale; run slopelint locally and commit the updated stamp",
			similarityStampName,
		)
	}

	return nil
}

func similarityPackagesForTargets(
	targets []*packageMeta,
) ([]*LoadedPackage, error) {
	pkgs := make([]*LoadedPackage, len(targets))
	for index, target := range targets {
		repoFiles, err := packageRepoFiles(target)
		if err != nil {
			return nil, err
		}

		pkgs[index] = &LoadedPackage{
			ImportPath: target.targetImportPath(),
			Name:       target.Name,
			Dir:        target.Dir,
			repoFiles:  repoFiles,
		}
	}

	return pkgs, nil
}

type repoPackageInput struct {
	testOnly   bool
	importPath string
	name       string
	dir        string
	imports    []string
	files      []analysisCacheSourceFile
	sourceErr  error
	pkg        *LoadedPackage
	meta       *packageMeta
}

func lintPackageTargets(
	targets []*packageMeta,
	byImportPath map[string]*packageMeta,
	opts Options,
) ([]Issue, error) {
	inputs, err := repoPackageInputsForTargets(targets)
	if err != nil {
		return nil, err
	}

	loadContext := newPackageLoadContext(byImportPath)

	typeDigests, err := prepareRepoPackageCache(
		inputs,
		targets,
		byImportPath,
		opts,
		loadContext,
	)
	if err != nil {
		return nil, err
	}

	return lintRepoPackageInputs(inputs, opts, loadContext, typeDigests)
}

func repoPackageInputsForTargets(
	targets []*packageMeta,
) ([]repoPackageInput, error) {
	inputs := make([]repoPackageInput, len(targets))
	for index, target := range targets {
		paths, err := packageRepoFiles(target)
		if err != nil {
			return nil, err
		}

		files, err := analysisCacheSourceFiles(paths, target.Dir)
		inputs[index] = repoPackageInput{
			testOnly:   target.testOnly,
			importPath: target.targetImportPath(),
			name:       target.Name,
			dir:        target.Dir,
			imports:    append([]string(nil), target.Imports...),
			files:      files,
			sourceErr:  err,
			meta:       target,
		}
	}

	return inputs, nil
}

func prepareRepoPackageCache(
	inputs []repoPackageInput,
	targets []*packageMeta,
	byImportPath map[string]*packageMeta,
	opts Options,
	loadContext *packageLoadContext,
) (map[string]string, error) {
	if opts.CacheEnabled {
		typeDigests, missing := loadAnalysisCacheTypeDigests(targets, byImportPath, opts)
		if len(missing) == 0 {
			return typeDigests, nil
		}

		if len(missing) <= analysisCacheTypeDigestRefreshLimit {
			refreshed, refreshErr := loadPackageTypeDigests(missing, loadContext)
			if refreshErr == nil {
				maps.Copy(typeDigests, refreshed)

				storeAnalysisCacheTypeDigests(targets, byImportPath, opts, typeDigests)

				return typeDigests, nil
			}
		}
	}

	// Cold runs keep package parsing and export decoding parallel. The resulting
	// public API digests make later package-cache checks metadata-only.
	loaded := make([]*LoadedPackage, len(inputs))

	err := runPackageJobs(len(inputs), func(index int) error {
		pkg, loadErr := loadOne(inputs[index].meta, loadContext)
		loaded[index] = pkg

		return loadErr
	})
	if err != nil {
		return nil, err
	}

	for index := range inputs {
		inputs[index].pkg = loaded[index]
	}

	if !opts.CacheEnabled {
		return map[string]string{}, nil
	}

	typeDigests := analysisCacheTypeDigests(loaded)
	storeAnalysisCacheTypeDigests(targets, byImportPath, opts, typeDigests)

	return typeDigests, nil
}

func lintRepoPackageInputs(
	inputs []repoPackageInput,
	opts Options,
	loadContext *packageLoadContext,
	typeDigests map[string]string,
) ([]Issue, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	inputs = append([]repoPackageInput(nil), inputs...)
	sort.Slice(inputs, func(i, j int) bool {
		return inputs[i].importPath < inputs[j].importPath
	})

	repoDeadCode := opts.ClosedWorld && hasMainPackageInputs(inputs)
	repoOpts := opts
	repoOpts.skipDeadCode = repoDeadCode
	repoOpts.skipBehaviorClones = true

	summaries := make(map[string]flowcheck.CallSummary)
	results := make(map[string]repoPackageLintResult, len(inputs))

	for _, level := range repoPackageDependencyLevels(inputs) {
		current, err := lintRepoPackageLevel(
			level,
			summaries,
			repoOpts,
			typeDigests,
			repoDeadCode,
			loadContext,
		)
		if err != nil {
			return nil, err
		}

		for _, result := range current {
			for _, export := range result.exports {
				summaries[export.FuncKey] = callSummaryFromFact(&export.Fact)
			}

			results[result.importPath] = result
		}
	}

	var (
		issues   []Issue
		deadPkgs = make([]*deadcodecheck.Package, 0, len(inputs))
	)

	for _, input := range inputs {
		result := results[input.importPath]
		issues = append(issues, result.issues...)

		if repoDeadCode {
			deadPkgs = append(deadPkgs, result.deadCode)
		}
	}

	behaviorIssues, err := repoBehaviorIssues(inputs, results, repoOpts, loadContext)
	if err != nil {
		return nil, err
	}

	issues = append(issues, behaviorIssues...)

	if repoDeadCode {
		issues = append(issues, repoDeadCodeIssues(deadPkgs)...)
	}

	sortIssues(issues)

	return issues, nil
}

func repoBehaviorIssues(
	inputs []repoPackageInput,
	results map[string]repoPackageLintResult,
	opts Options,
	loadContext *packageLoadContext,
) ([]Issue, error) {
	cache, files := repoBehaviorCache(inputs, results, opts)
	if entry, ok := cache.load(); ok {
		if issues, valid := replayStandaloneAnalysisIssues(entry, files); valid {
			if opts.CacheHitHook != nil {
				opts.CacheHitHook(repoBehaviorCacheHitName)
			}

			return issues, nil
		}
	}

	linters := make([]*linter, len(inputs))

	err := runPackageJobs(len(inputs), func(index int) error {
		input := inputs[index]

		pkg := results[input.importPath].pkg
		if pkg == nil {
			// Cross-package behavior needs current AST and types after package cache replay.
			var loadErr error

			pkg, loadErr = loadedRepoPackage(input, loadContext)
			if loadErr != nil {
				return loadErr
			}
		}

		linters[index] = newLinter(pkg, opts)

		return nil
	})
	if err != nil {
		return nil, err
	}

	pkgs := make([]*smellcheck.Package, len(linters))
	byPackage := make(map[*smellcheck.Package]*linter, len(linters))

	for index, l := range linters {
		pkg := l.smellsPackage()
		pkgs[index] = pkg
		byPackage[pkg] = l
	}

	for pkg, findings := range smellcheck.RunBehaviorRepo(pkgs) {
		byPackage[pkg].addSmellFindings(findings)
	}

	issues := make([]Issue, 0)
	for _, l := range linters {
		issues = append(issues, l.issues()...)
	}

	storeRepoBehaviorCache(cache, files, issues)

	return issues, nil
}

// repoBehaviorCache keys cross-package behavior findings by every package
// cache key. Each key hashes one package's source and imported APIs, so the set
// covers every function body the shared SSA analysis reads. File paths join the
// key because messages name the matching file. Paths are virtual import-path
// names so cached findings replay after a checkout moves.
func repoBehaviorCache(
	inputs []repoPackageInput,
	results map[string]repoPackageLintResult,
	opts Options,
) (*analysisCache, []analysisCacheSourceFile) {
	type packageKey struct {
		Package string   `json:"package"`
		Key     string   `json:"key"`
		Files   []string `json:"files"`
	}

	keys := make([]packageKey, 0, len(inputs))
	files := make([]analysisCacheSourceFile, 0, len(inputs))
	seen := make(map[string]struct{})

	for _, input := range inputs {
		key := results[input.importPath].cacheKey
		if key == "" {
			return nil, nil
		}

		names := make([]string, len(input.files))
		for index, file := range input.files {
			names[index] = file.RelativePath
		}

		keys = append(keys, packageKey{Package: input.importPath, Key: key, Files: names})

		// Test variants repeat production files; keep the first sorted owner.
		for _, file := range input.files {
			if _, ok := seen[file.Name]; ok {
				continue
			}

			seen[file.Name] = struct{}{}
			file.RelativePath = input.importPath + "/" + file.RelativePath
			files = append(files, file)
		}
	}

	cache, err := analysisCacheForSourceRoot("", opts, "behavior", func() (string, error) {
		return analysisCacheFingerprintKey(keys)
	})
	if err != nil {
		return nil, nil
	}

	return cache, files
}

func storeRepoBehaviorCache(
	cache *analysisCache,
	files []analysisCacheSourceFile,
	issues []Issue,
) {
	if cache == nil {
		return
	}

	byName := make(map[string]*analysisCacheSourceFile, len(files))
	for index := range files {
		byName[files[index].Name] = &files[index]
	}

	entry := analysisCacheEntry{Issues: make([]analysisCacheIssue, 0, len(issues))}

	for _, issue := range issues {
		pos := issuePosition(issue)

		file := byName[pos.Filename]
		if file == nil || pos.Offset < 0 {
			return
		}

		entry.Issues = append(entry.Issues, analysisCacheIssue{
			Filename: file.RelativePath,
			FileID:   file.SHA256,
			Offset:   pos.Offset,
			Line:     pos.Line,
			Column:   pos.Column,
			Kind:     issue.Kind,
			Message:  issue.Message,
		})
	}

	_ = writeAnalysisCacheEntry(cache.shared, cache.path, entry)
}

func lintRepoPackageLevel(
	inputs []repoPackageInput,
	summaries map[string]flowcheck.CallSummary,
	opts Options,
	typeDigests map[string]string,
	repoDeadCode bool,
	loadContext *packageLoadContext,
) ([]repoPackageLintResult, error) {
	results := make([]repoPackageLintResult, len(inputs))

	err := runPackageJobs(len(inputs), func(index int) error {
		result, err := lintRepoPackage(
			inputs[index],
			summaries,
			opts,
			typeDigests,
			repoDeadCode,
			loadContext,
		)
		results[index] = result

		return err
	})

	return results, err
}

func lintRepoPackage(
	input repoPackageInput,
	summaries map[string]flowcheck.CallSummary,
	opts Options,
	typeDigests map[string]string,
	repoDeadCode bool,
	loadContext *packageLoadContext,
) (repoPackageLintResult, error) {
	var cacheKey string

	cache, _ := analysisCacheForSourceRoot(input.dir, opts, "packages", func() (string, error) {
		if input.sourceErr != nil {
			return "", input.sourceErr
		}

		key, err := standaloneAnalysisCacheKey(
			input.importPath,
			input.testOnly,
			input.imports,
			input.files,
			opts,
			typeDigests,
		)
		cacheKey = key

		return key, err
	})
	if cached, ok := cachedRepoPackageLintResult(
		cache,
		input,
		summaries,
		opts,
		repoDeadCode,
		loadContext,
	); ok {
		cached.cacheKey = cacheKey
		return cached, nil
	}

	pkg, err := loadedRepoPackage(input, loadContext)
	if err != nil {
		return repoPackageLintResult{}, err
	}

	l := newLinter(pkg, opts)
	dependencies := make(map[string]analysisCacheImportedFact)

	l.run(func(obj *types.Func) (flowcheck.CallSummary, bool) {
		if obj.Pkg() == nil || obj.Pkg().Path() == pkg.ImportPath {
			return flowcheck.CallSummary{}, false
		}

		key := smellcheck.FuncObjectKey(obj)
		summary, ok := summaries[key]

		dependency := analysisCacheImportedFact{FuncKey: key, Present: ok}
		if ok {
			dependency.Fact = *callSummaryFactFromSummary(summary)
		}

		dependencies[key] = dependency

		return summary, ok
	})
	issues := l.sortedIssues()

	result := repoPackageLintResult{
		importPath: input.importPath,
		cacheKey:   cacheKey,
		issues:     issues,
		exports:    cachedExportsForLinter(l),
		pkg:        pkg,
	}
	if cache != nil {
		entry, err := buildStandaloneAnalysisCacheEntry(
			l,
			issues,
			sortedAnalysisCacheDependencies(dependencies),
			cache.sourceRoot,
		)
		if err == nil {
			_ = writeAnalysisCacheEntry(cache.shared, cache.path, entry)
		}
	}

	if repoDeadCode {
		result.deadCode = l.deadCodePackage()
	}

	return result, nil
}

func loadedRepoPackage(
	input repoPackageInput,
	loadContext *packageLoadContext,
) (*LoadedPackage, error) {
	if input.pkg != nil {
		return input.pkg, nil
	}

	if input.meta == nil || loadContext == nil {
		return nil, fmt.Errorf("package %s has no load metadata", input.importPath)
	}

	return loadOne(input.meta, loadContext)
}

func cachedRepoPackageLintResult(
	cache *analysisCache,
	input repoPackageInput,
	summaries map[string]flowcheck.CallSummary,
	opts Options,
	repoDeadCode bool,
	loadContext *packageLoadContext,
) (repoPackageLintResult, bool) {
	if cache == nil {
		return repoPackageLintResult{}, false
	}

	entry, ok := cache.load()
	if !ok {
		return repoPackageLintResult{}, false
	}

	issues, exports, ok := replayStandaloneAnalysisCache(
		entry,
		summaries,
		opts.CacheHitHook,
		input.importPath,
		input.files,
	)
	if !ok {
		return repoPackageLintResult{}, false
	}

	result := repoPackageLintResult{
		importPath: input.importPath,
		issues:     issues,
		exports:    exports,
		pkg:        input.pkg,
	}
	if repoDeadCode {
		pkg, err := loadedRepoPackage(input, loadContext)
		if err != nil {
			return repoPackageLintResult{}, false
		}

		result.deadCode = newLinter(pkg, opts).deadCodePackage()
		result.pkg = pkg
	}

	return result, true
}

func sortedAnalysisCacheDependencies(
	dependencies map[string]analysisCacheImportedFact,
) []analysisCacheImportedFact {
	keys := make([]string, 0, len(dependencies))
	for key := range dependencies {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	ordered := make([]analysisCacheImportedFact, 0, len(keys))
	for _, key := range keys {
		dependency := dependencies[key]
		dependency.Fact = *cloneCallSummaryFact(&dependency.Fact)
		ordered = append(ordered, dependency)
	}

	return ordered
}

type repoPackageLintResult struct {
	importPath string
	// cacheKey is empty when the package result cannot be cached.
	cacheKey string
	issues   []Issue
	exports  []analysisCacheExport
	deadCode *deadcodecheck.Package
	pkg      *LoadedPackage
}

func hasMainPackageInputs(inputs []repoPackageInput) bool {
	for _, input := range inputs {
		if input.name == mainPkgName {
			return true
		}
	}

	return false
}

func repoPackageDependencyLevels(inputs []repoPackageInput) [][]repoPackageInput {
	byPath := make(map[string]repoPackageInput, len(inputs))
	for _, input := range inputs {
		byPath[input.importPath] = input
	}

	levels := make(map[string]int, len(inputs))
	visiting := make(map[string]struct{}, len(inputs))

	var assignLevel func(repoPackageInput) int

	assignLevel = func(input repoPackageInput) int {
		if level, ok := levels[input.importPath]; ok {
			return level
		}

		if _, cycle := visiting[input.importPath]; cycle {
			return 0
		}

		visiting[input.importPath] = struct{}{}
		level := 0

		imports := append([]string(nil), input.imports...)
		sort.Strings(imports)

		for _, imported := range imports {
			// External test packages import test variants such as "foo [foo.test]";
			// they wait for "foo" so its call summaries are ready.
			imported, _, _ = strings.Cut(imported, " ")
			if dependency, ok := byPath[imported]; ok {
				level = max(level, assignLevel(dependency)+1)
			}
		}

		delete(visiting, input.importPath)
		levels[input.importPath] = level

		return level
	}

	maximumLevel := 0

	for _, input := range inputs {
		maximumLevel = max(maximumLevel, assignLevel(input))
	}

	ordered := make([][]repoPackageInput, maximumLevel+1)

	for _, input := range inputs {
		level := levels[input.importPath]
		ordered[level] = append(ordered[level], input)
	}

	for _, level := range ordered {
		sort.Slice(level, func(i, j int) bool {
			return level[i].importPath < level[j].importPath
		})
	}

	return ordered
}
