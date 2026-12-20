package lint

import (
	"cmp"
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
	"github.com/manuel-huez/slopelint/internal/lint/observe"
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
	if opts.BranchReport != nil {
		*opts.BranchReport = observe.Report{}
	}

	cache, _ := newRepoAnalysisCache(patterns, dir, opts, similarity)
	if issues, ok := cache.replay(opts); ok {
		return issues, nil
	}

	// Only a run with work to do opens the shared cache, which fetches its refs.
	opts.shared = openSharedCache(ctx, dir, opts)
	similarity = similarity.withShared(opts.shared)

	// Only a run that analyzed the whole root replaces the analysis ref: a
	// replayed or partial run would drop results it did not use.
	replaceAnalysis := false

	defer func() { opts.shared.flush(ctx, replaceAnalysis, similarity.pushesCache()) }()

	if issues, ok := cache.withShared(opts.shared).replay(opts); ok {
		return issues, nil
	}

	issues, err := analyzeRepository(ctx, patterns, dir, opts, similarity)
	if err != nil {
		return nil, err
	}

	replaceAnalysis = scansWholeRoot(patterns, dir)

	_ = cache.store(issues)

	if similarity == nil || !similarity.CI {
		maybePruneCaches(opts.cacheDir)
	}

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

	if similarity != nil {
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

	opts.repoDeadCode = opts.ClosedWorld &&
		slices.ContainsFunc(scan.targets, func(pkg *packageMeta) bool {
			return pkg.Name == mainPkgName && !pkg.testOnly
		})
	if opts.BranchReport != nil && !opts.repoDeadCode {
		opts.BranchReport.Unavailable = "branch analysis requires a whole module with a production main package"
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
		ignores.stale(opts.checksRepoRule),
	)
	finalizeConsolidations(opts.BranchReport, issues)
	sortIssues(issues)

	return issues, nil
}

// Similarity checks its own ignores. A rule excluded by the current
// scan cannot establish that an ignore for it is stale.
func (opts Options) checksRepoRule(rule string) bool {
	if rule == similarityIssueKind {
		return false
	}

	switch rule {
	case smellcheck.SiblingClone:
		return true
	case "duplicate_test_case",
		"ineffective_assertion",
		"unused_result",
		"unasserted_result",
		constantResultKind,
		"unassigned_input",
		"untested_path",
		untestedBranchKind,
		unassertedBranchKind,
		redundantBranchKind:
		return opts.repoDeadCode
	}

	if RuleSeverity(rule) == SeverityWarning {
		return opts.repoDeadCode
	}

	return true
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

	opts.deferRepoChecks = true

	summaries := make(map[string]flowcheck.CallSummary)
	results := make(map[string]repoPackageLintResult, len(inputs))

	levels := repoPackageDependencyLevels(inputs)
	for _, level := range levels {
		current, err := lintRepoPackageLevel(
			level,
			summaries,
			opts,
			typeDigests,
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

	var issues []Issue

	for _, input := range inputs {
		result := results[input.importPath]
		issues = append(issues, result.issues...)
	}

	behaviorIssues, err := repoBehaviorIssues(
		inputs,
		levels,
		results,
		summaries,
		opts,
		loadContext,
	)
	if err != nil {
		return nil, err
	}

	issues = append(issues, behaviorIssues...)

	sortIssues(issues)

	return issues, nil
}

func repoBehaviorIssues(
	inputs []repoPackageInput,
	levels [][]repoPackageInput,
	results map[string]repoPackageLintResult,
	summaries map[string]flowcheck.CallSummary,
	opts Options,
	loadContext *packageLoadContext,
) ([]Issue, error) {
	cache, files := repoBehaviorCache(inputs, results, opts)
	if issues, ok := cachedBehaviorIssues(cache, files, opts); ok {
		return issues, nil
	}

	linters := make([]*linter, len(inputs))

	err := runPackageJobs(len(inputs), func(index int) error {
		input := inputs[index]

		if l := results[input.importPath].linter; l != nil {
			linters[index] = l
			return nil
		}

		// A replay can skip loading an entire package. We need its source
		// again if any body in the repository changed.
		pkg, err := loadedRepoPackage(input, loadContext)
		if err != nil {
			return err
		}

		linters[index] = newLinter(pkg, opts)

		return nil
	})
	if err != nil {
		return nil, err
	}

	sources := make(flowcheck.Sources)
	pkgs := make([]*smellcheck.Package, len(linters))
	byPackage := make(map[*smellcheck.Package]*linter, len(linters))
	byPath := make(map[string]*linter, len(linters))

	for index, l := range linters {
		pkg := l.repoBehaviorPackage(sources)
		pkgs[index] = pkg
		byPackage[pkg] = l
		byPath[inputs[index].importPath] = l
	}

	var plans smellcheck.Consolidations

	clones, program := smellcheck.RunBehaviorRepo(pkgs, &plans)
	for pkg, findings := range clones {
		byPackage[pkg].addSmellFindings(findings)
	}

	// The closed-world walk accounts for every reference to exported
	// functions. Reuse its direct calls in the ordinary guard analysis.
	var issues []Issue

	var simulate deadcodecheck.Deletions
	if opts.repoDeadCode {
		issues, simulate = repoDeadCodeIssues(linters, program, opts.BranchReport)
	}

	if err := checkRepoFlows(levels, byPath, sources, summaries); err != nil {
		return nil, err
	}

	for _, l := range linters {
		issues = append(issues, l.issues()...)
	}

	issues = simulateChanges(issues, results, simulate, opts.BranchReport, plans)

	storeRepoBehaviorCache(cache, files, issues)

	return issues, nil
}

func cachedBehaviorIssues(
	cache *analysisCache,
	files []analysisCacheSourceFile,
	opts Options,
) ([]Issue, bool) {
	if opts.BranchReport != nil {
		return nil, false
	}

	entry, ok := cache.load()
	if !ok {
		return nil, false
	}

	issues, valid := replayStandaloneAnalysisIssues(entry, files)
	if valid && opts.CacheHitHook != nil {
		opts.CacheHitHook(repoBehaviorCacheHitName)
	}

	return issues, valid
}

func checkRepoFlows(
	levels [][]repoPackageInput,
	byPath map[string]*linter,
	sources flowcheck.Sources,
	summaries map[string]flowcheck.CallSummary,
) error {
	packages := make([]*flowcheck.Package, 0, len(byPath))

	for _, level := range levels {
		for _, input := range level {
			packages = append(packages, &byPath[input.importPath].flow)
		}
	}

	if inputs := flowcheck.NewInputs(packages); len(inputs) > 0 {
		for _, level := range slices.Backward(levels) {
			if err := runPackageJobs(len(level), func(index int) error {
				l := byPath[level[index].importPath]
				sources.PrepareInputs(&l.flow, summaries, inputs, l.maxStates, l.sink.report)

				return nil
			}); err != nil {
				return err
			}
		}
	}

	callbacks := make(flowcheck.Callbacks)
	for _, level := range levels {
		exported := make([]flowcheck.Callbacks, len(level))
		if err := runPackageJobs(len(level), func(index int) error {
			l := byPath[level[index].importPath]
			exported[index] = sources.Check(
				&l.flow,
				summaries,
				callbacks,
				l.maxStates,
				l.sink.report,
			)

			return nil
		}); err != nil {
			return err
		}

		for _, facts := range exported {
			maps.Copy(callbacks, facts)
		}
	}

	return nil
}

// repoBehaviorCache keys cross-package behavior findings by every package
// cache key. Each key hashes one package's source and imported APIs, so the set
// covers every body used by the SSA and flow checks. File paths join the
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
	loadContext *packageLoadContext,
) ([]repoPackageLintResult, error) {
	results := make([]repoPackageLintResult, len(inputs))

	err := runPackageJobs(len(inputs), func(index int) error {
		result, err := lintRepoPackage(
			inputs[index],
			summaries,
			opts,
			typeDigests,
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
	loadContext *packageLoadContext,
) (repoPackageLintResult, error) {
	var cacheKey string

	cache, _ := analysisCacheForSourceRoot(input.dir, opts, "packages", func() (string, error) {
		if input.sourceErr != nil {
			return "", input.sourceErr
		}

		key, err := standaloneAnalysisCacheKey(input, opts, typeDigests)
		cacheKey = key

		return key, err
	})
	if cached, ok := cachedRepoPackageLintResult(cache, input, summaries, opts); ok {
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
		linter:     l,
	}
	if cache != nil {
		entry, err := withAnalysisCacheIssues(
			analysisCacheEntry{
				Exports:      result.exports,
				Dependencies: sortedAnalysisCacheDependencies(dependencies),
			},
			issues,
			cache.sourceRoot,
			issuePosition,
		)
		if err == nil {
			_ = writeAnalysisCacheEntry(cache.shared, cache.path, entry)
		}
	}

	return result, nil
}

// Reuse the package index and flow inputs. Repository diagnostics have
// their own cache entry and must exclude the package-only findings.
func (l *linter) repoBehaviorPackage(sources flowcheck.Sources) *smellcheck.Package {
	l.sink = newIssueSink(l.pkg.FSet)
	l.external = nil
	l.exports = nil
	sources.Add(&l.flow)

	return l.smellsPackage()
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

	return repoPackageLintResult{
		importPath: input.importPath,
		issues:     issues,
		exports:    exports,
	}, true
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
	linter   *linter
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

// Ignore directives apply to both the diagnostic and its ranked proposal.
func finalizeConsolidations(report *observe.Report, issues []Issue) {
	if report == nil {
		return
	}

	if len(report.Refactorings)+len(report.Consolidations) == 0 {
		return
	}

	visible := consolidationIssues(issues)
	report.Refactorings = slices.DeleteFunc(report.Refactorings, func(p observe.Refactoring) bool {
		_, ok := visible[consolidationKey{p.Position, p.Kind}]
		return !ok
	})
	slices.SortFunc(report.Refactorings, func(a, b observe.Refactoring) int {
		return cmp.Or(
			cmp.Compare(b.NetLines, a.NetLines),
			cmp.Compare(a.Position, b.Position),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Action, b.Action),
		)
	})

	report.Consolidations = slices.DeleteFunc(
		report.Consolidations,
		func(p observe.Consolidation) bool {
			_, ok := visible[keyForConsolidation(p)]
			return !ok
		},
	)

	slices.SortStableFunc(
		report.Consolidations,
		func(a, b observe.Consolidation) int { return cmp.Compare(b.NetLines, a.NetLines) },
	)
}
