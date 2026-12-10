package lint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/scanner"
	"go/token"
	"hash/fnv"
	"path"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const (
	// Matching policy changes rescore findings without changing content-addressed vectors.
	similaritySchema        = 16
	similarityMinimumBlocks = 2
	// Immediate siblings and parent-child packages share refactor ownership.
	// Deeper branches do not; skipping them bounds cold all-pairs work.
	similarityMaximumLocalityTier = 2
	similarityIssueKind           = "semantic_duplicate"

	// Small functions produce common boilerplate matches already covered by structural rules.
	similarityMinimumTokens = 50

	// Byte-bounded overlapping chunks keep every part of large functions inside the
	// server model context. The cap also fits byte-fallback tokens plus model markers
	// inside the 2048-token micro-batch, without truncation or tokenizer assumptions.
	similarityEmbeddingChunkBytes     = 2000
	similarityEmbeddingChunkOverlap   = 256
	similarityEmbeddingLineSearch     = 512
	similarityChunkCachePrefix        = "chunk-v1\x00"
	similarityDescriptionVectorPrefix = "description-v2\x00"
	// Large outer batches amortize HTTP requests. llama.cpp splits these into
	// parallel sequences. Byte cap checkpoints long-code batches more often.
	similarityEmbeddingBatchSize  = 128
	similarityEmbeddingBatchBytes = 64000

	// Related analyzer functions score highly even when behavior differs. Precision-first
	// thresholds keep only near-identical embeddings; locality still lowers nearby gates.
	// These values are tuned for the default model. A configured threshold shifts
	// every source and description gate by its difference from the same-file gate.
	similaritySameFileThreshold    = 0.970
	similaritySamePackageThreshold = 0.975
	similarityDistantThreshold     = 0.980
	similarityTestThresholdOffset  = 0.025
	similarityTestMaximumThreshold = 0.999

	// Cross-package descriptions recover refactors with different source shape;
	// related helpers within one package still need the stricter existing gates.
	similarityDescriptionSameFileThreshold    = 0.950
	similarityDescriptionSamePackageThreshold = 0.960
	similarityDescriptionDistantThreshold     = 0.958
	similarityDescriptionTestOffset           = 0.015

	similarityDefaultEmbeddingModel = "jina-embeddings-v2-base-code"
	similarityEmbeddingModelEnv     = "SLOPELINT_EMBEDDING_MODEL"
)

// SimilarityOptions controls repo-wide semantic duplicate analysis. A zero
// EmbeddingModel or Threshold selects the tuned default.
type SimilarityOptions struct {
	CI             bool
	CacheEnabled   bool
	cacheDir       string
	EmbeddingModel string
	Threshold      float64
	embedder       similarityEmbedder
	describer      similarityDescriber
	reviewer       codeReviewer
	shared         *sharedCache
}

func (opts *SimilarityOptions) withShared(shared *sharedCache) *SimilarityOptions {
	if opts == nil {
		return nil
	}

	copied := *opts
	copied.shared = shared

	return &copied
}

// codexRecords returns where Codex records live: the run's shared cache from
// LintRepository, else this machine's cache. Nil means the cache is off.
func (opts *SimilarityOptions) codexRecords() (*sharedCache, error) {
	if !opts.CacheEnabled || opts.shared != nil {
		return opts.shared, nil
	}

	return localCache(opts.cacheDir)
}

// pushesCache reports whether the run pushes the shared cache. CI only reads it.
func (opts *SimilarityOptions) pushesCache() bool {
	return opts == nil || !opts.CI
}

// sharedCacheOnly stands in for Codex and the embedding server in CI. CI runs
// no models, so each request is a result missing from the shared cache.
type sharedCacheOnly struct{}

func (sharedCacheOnly) embed(inputs []string) ([][]float32, error) {
	return nil, missingFromSharedCache(inputs, nil, "code embeddings")
}

func (sharedCacheOnly) close() error {
	return nil
}

func (sharedCacheOnly) describe(
	_ context.Context,
	requests []similarityDescriptionRequest,
	done func(similarityDescriptionRequest) bool,
	_ func([]similarityDescription) error,
) error {
	return missingFromSharedCache(requests, done, "code descriptions")
}

func (sharedCacheOnly) review(
	_ context.Context,
	requests []codeReviewRequest,
	done func(codeReviewRequest) bool,
	_ func([]codeReviewRecord) error,
) error {
	return missingFromSharedCache(requests, done, "code reviews")
}

func missingFromSharedCache[T any](requests []T, done func(T) bool, what string) error {
	missing := 0

	for _, request := range requests {
		if done == nil || !done(request) {
			missing++
		}
	}

	if missing == 0 {
		return nil
	}

	return fmt.Errorf(
		"the shared cache lacks %d %s for this code: run slopelint locally on this commit so it shares them, then rerun CI",
		missing,
		what,
	)
}

func (opts SimilarityOptions) embeddingModel() string {
	if opts.EmbeddingModel == "" {
		return similarityDefaultEmbeddingModel
	}

	return opts.EmbeddingModel
}

func (opts SimilarityOptions) threshold() float64 {
	if opts.Threshold == 0 {
		return similaritySameFileThreshold
	}

	return opts.Threshold
}

type similarityBlock struct {
	Identity     string
	Symbol       string
	PackageDir   string
	PackageParts []string
	RelativePath string
	Content      string
	ContentHash  string
	Position     token.Position
	IsTest       bool
	Structural   map[uint64]struct{}
	VectorStart  int
	VectorCount  int

	Description            string
	DescriptionDetail      string
	DescriptionHash        string
	DescriptionVectorStart int
	DescriptionVectorCount int
}

type similarityMatch struct {
	ID               string
	Left             *similarityBlock
	Right            *similarityBlock
	EmbeddingScore   float64
	DescriptionScore float64
	StructuralScore  float64
	LocalityTier     int
	LeftChunk        int
	RightChunk       int
	Members          []*similarityBlock
}

type similarityVectorInput struct {
	Content  string
	CacheKey string
	Location string
	Vector   []float32
}

type similarityVectorMatrix struct {
	Values     []float32
	Dimensions int
}

type similarityVectorMatrices struct {
	Source      similarityVectorMatrix
	Description similarityVectorMatrix
}

type similarityScanResult struct {
	rawMatches        []similarityMatch
	cacheRoot         string
	descriptions      bool
	descriptionDigest string
}

type similarityVectorKind uint8

const (
	similaritySourceVector similarityVectorKind = iota
	similarityDescriptionVector
)

// checkSemanticCode checks semantic duplicates and code review for loaded
// packages, and code review for the script files. CI takes every model result
// from the shared cache. candidates delivers dropped-error candidates from
// structural lint; nil means none. ignores covers duplicates.
func checkSemanticCode(
	ctx context.Context,
	pkgs []*LoadedPackage,
	scripts []string,
	opts SimilarityOptions,
	candidates <-chan []Issue,
	ignores *ignoreSet,
) ([]Issue, error) {
	check, err := loadSimilarityCheck(pkgs, scripts)
	if err != nil {
		return nil, err
	}

	if opts.CI {
		opts.embedder, opts.describer, opts.reviewer = sharedCacheOnly{}, sharedCacheOnly{}, sharedCacheOnly{}
	}

	runtime, err := codexRuntimeForOptions(ctx, opts)
	if err != nil {
		return nil, err
	}

	runtime.records, err = opts.codexRecords()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	review := startCodeReview(
		ctx,
		cancel,
		append(similarityRepoFiles(pkgs), scripts...),
		runtime.reviewer,
		runtime.records,
		candidates,
	)

	issues, err := checkSimilarCode(ctx, pkgs, check, runtime, opts)
	issues = append(ignores.filter(issues), ignores.stale(func(rule string) bool {
		return rule == similarityIssueKind
	})...)

	if err != nil {
		cancel()
	}

	// A failed similarity check cancels the review; that cancel is no news.
	reviewIssues, groups, reviewErr := review.wait()
	if err != nil && errors.Is(reviewErr, context.Canceled) {
		reviewErr = nil
	}

	if err = errors.Join(err, reviewErr); err != nil {
		return nil, err
	}

	for _, group := range uncoveredTestGroups(groups, issues) {
		reviewIssues = append(reviewIssues, group.issue)
	}

	issues = append(issues, reviewIssues...)
	sortIssues(issues)

	return issues, nil
}

func checkSimilarCode(
	ctx context.Context,
	pkgs []*LoadedPackage,
	check similarityCheck,
	runtime codexRuntime,
	opts SimilarityOptions,
) ([]Issue, error) {
	if opts.CacheEnabled {
		cacheRoot, cacheErr := similarityVectorCacheRoot(opts.cacheDir)
		if cacheErr != nil {
			return nil, cacheErr
		}

		cache, ok := loadSimilarityScanCache(
			cacheRoot,
			check.root,
			runtime.enabled,
			check.sourceDigest,
			opts,
		)
		if ok && cache.covers(opts, check.sourceDigest, runtime.enabled) {
			findings, valid := cache.replayFindings(check.root)
			if valid {
				return similarityIssues(findings), nil
			}
		}
	}

	return analyzeChangedSimilarCode(ctx, pkgs, check, runtime, opts)
}

func similarityRepoFiles(pkgs []*LoadedPackage) []string {
	var files []string

	for _, pkg := range pkgs {
		if pkg != nil {
			files = append(files, pkg.repoFiles...)
		}
	}

	return files
}

func analyzeChangedSimilarCode(
	ctx context.Context,
	pkgs []*LoadedPackage,
	check similarityCheck,
	descriptionRuntime codexRuntime,
	opts SimilarityOptions,
) ([]Issue, error) {
	cacheRoot, err := similarityVectorCacheRoot(opts.cacheDir)
	if err != nil {
		return nil, err
	}

	var previous similarityScanCache
	if opts.CacheEnabled {
		previous, _ = loadSimilarityScanCache(
			cacheRoot,
			check.root,
			descriptionRuntime.enabled,
			check.sourceDigest,
			opts,
		)
	}

	files, blocks, err := collectSimilarityBlocks(pkgs, check.scripts, check.root, previous)
	if err != nil {
		return nil, err
	}

	releaseSimilarityTypes(pkgs)

	scan, err := similarityMatchesForBlocks(
		ctx,
		blocks,
		cacheRoot,
		previous,
		descriptionRuntime,
		opts,
	)
	if err != nil {
		return nil, err
	}

	matches := groupSimilarityMatches(blocks, scan.rawMatches)
	if err := populateSimilarityMatchDetails(ctx, matches, descriptionRuntime); err != nil {
		return nil, err
	}

	cachedBlocks := cacheSimilarityBlocks(blocks)

	findings := similarityFindingsForMatches(matches)
	if opts.CacheEnabled {
		// The scan cache is an optimization only, so a failed store is ignored.
		if storeSimilarityScanCache(
			scan,
			check,
			files,
			cachedBlocks,
			findings,
			opts,
		) == nil {
			maybePruneCaches(opts.cacheDir)
		}
	}

	return similarityIssues(findings), nil
}

func releaseSimilarityTypes(pkgs []*LoadedPackage) {
	// Blocks retain formatted content and positions only. Release type graphs and
	// syntax before vectors and pair state allocate their larger working sets.
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}

		pkg.TypesPkg = nil
		pkg.TypesInfo = nil
		pkg.FSet = nil
		pkg.Files = nil
	}
}

type similarityCheck struct {
	root         string
	sourceDigest string
	scripts      []string
}

func loadSimilarityCheck(pkgs []*LoadedPackage, scripts []string) (similarityCheck, error) {
	root, err := similarityRoot(pkgs, scripts)
	if err != nil {
		return similarityCheck{}, err
	}

	sourceDigest, err := similaritySourceDigest(pkgs, scripts, root)
	if err != nil {
		return similarityCheck{}, err
	}

	return similarityCheck{
		root:         root,
		sourceDigest: sourceDigest,
		scripts:      scripts,
	}, nil
}

func similarityMatchesForBlocks(
	ctx context.Context,
	blocks []*similarityBlock,
	cacheRoot string,
	previous similarityScanCache,
	descriptionRuntime codexRuntime,
	opts SimilarityOptions,
) (result similarityScanResult, err error) {
	result.cacheRoot = cacheRoot
	result.descriptions = descriptionRuntime.enabled

	if len(blocks) < similarityMinimumBlocks {
		result.descriptionDigest, err = similarityDescriptionsDigest(nil)
		return result, err
	}

	previous, changed, noChangedBlocks := previousSimilarityScan(
		blocks,
		previous,
		descriptionRuntime.enabled,
		opts,
	)

	if noChangedBlocks {
		return restoreUnchangedSimilarityScan(
			result,
			previous,
			blocks,
			changed,
			descriptionRuntime.enabled,
		)
	}

	scanBlocks, candidates := blocks, blocks
	if previous.Schema != 0 {
		scanBlocks = incrementalSimilarityScanBlocks(blocks, changed)
		candidates = changedSimilarityBlocks(blocks, changed)
	}

	descriptionBlocks := slices.DeleteFunc(
		slices.Clone(candidates),
		func(block *similarityBlock) bool {
			return !similarityDescribed(block.RelativePath)
		},
	)

	if previous.Schema != 0 && descriptionRuntime.enabled {
		if err := reuseRenamedSimilarityDescriptions(
			descriptionBlocks,
			previous,
			descriptionRuntime.records,
			opts,
		); err != nil {
			return similarityScanResult{}, err
		}
	}

	vectors, err := populateSimilarityScanVectors(
		ctx,
		scanBlocks,
		descriptionBlocks,
		descriptionRuntime,
		result.cacheRoot,
		opts,
	)
	if err != nil {
		return similarityScanResult{}, err
	}

	if descriptionRuntime.enabled {
		// The digest covers all blocks, including descriptions restored from the
		// previous scan, not only those described now.
		result.descriptionDigest, err = similarityDescriptionsDigest(blocks)
		if err != nil {
			return similarityScanResult{}, err
		}
	}

	result.rawMatches = scanSimilarityPairs(
		scanBlocks,
		vectors,
		changed,
		opts.threshold()-similaritySameFileThreshold,
	)
	if previous.Schema != 0 {
		result.rawMatches = append(
			previous.restoreMatches(blocks, changed),
			result.rawMatches...,
		)
		sortSimilarityMatches(result.rawMatches)
	}

	return result, nil
}

func restoreUnchangedSimilarityScan(
	result similarityScanResult,
	previous similarityScanCache,
	blocks []*similarityBlock,
	changed map[string]struct{},
	descriptions bool,
) (similarityScanResult, error) {
	result.descriptionDigest = previous.DescriptionDigest
	if descriptions && len(previous.Blocks) != len(blocks) {
		var err error

		result.descriptionDigest, err = similarityDescriptionsDigest(blocks)
		if err != nil {
			return similarityScanResult{}, err
		}
	}

	result.rawMatches = previous.restoreMatches(blocks, changed)

	return result, nil
}

func previousSimilarityScan(
	blocks []*similarityBlock,
	previous similarityScanCache,
	descriptions bool,
	opts SimilarityOptions,
) (similarityScanCache, map[string]struct{}, bool) {
	if !opts.CacheEnabled || previous.Schema == 0 {
		return similarityScanCache{}, nil, false
	}

	if !previous.policyMatches(opts, descriptions) {
		return similarityScanCache{}, nil, false
	}

	changed := previous.changedBlocks(blocks)
	previous.restoreBlockMetadata(blocks)

	return previous, changed, len(changed) == 0
}

func changedSimilarityBlocks(
	blocks []*similarityBlock,
	changed map[string]struct{},
) []*similarityBlock {
	selected := make([]*similarityBlock, 0, len(changed))

	for _, block := range blocks {
		if _, ok := changed[block.Identity]; ok {
			selected = append(selected, block)
		}
	}

	return selected
}

func incrementalSimilarityScanBlocks(
	blocks []*similarityBlock,
	changed map[string]struct{},
) []*similarityBlock {
	changedBlocks := changedSimilarityBlocks(blocks, changed)
	selected := make([]*similarityBlock, 0, len(blocks))

	for _, block := range blocks {
		include := false

		for _, changedBlock := range changedBlocks {
			if similarityLocalityTier(block, changedBlock) <= similarityMaximumLocalityTier {
				include = true
				break
			}
		}

		if include {
			selected = append(selected, block)
		}
	}

	return selected
}

func similarityIssues(findings []similarityFinding) []Issue {
	issues := make([]Issue, len(findings))
	for index, finding := range findings {
		issues[index] = finding.issue
	}

	return issues
}

func similarityFindingsForMatches(matches []similarityMatch) []similarityFinding {
	findings := make([]similarityFinding, 0, len(matches))

	for _, match := range matches {
		findings = append(findings, similarityFinding{
			pair:  match.pair(),
			issue: match.issue(),
		})
	}

	return findings
}

func collectSimilarityFileBlocks(
	pkg *LoadedPackage,
	file *ast.File,
	root string,
) ([]*similarityBlock, error) {
	filename := pkg.FSet.Position(file.Pos()).Filename

	relativePath, err := filepath.Rel(root, filename)
	if err != nil {
		return nil, fmt.Errorf("resolve similarity path for %s: %w", filename, err)
	}

	relativePath = filepath.ToSlash(relativePath)
	blocks := make([]*similarityBlock, 0)

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		content, err := renderSimilarityFunction(pkg.FSet, fn)
		if err != nil {
			return nil, err
		}

		if block := newSimilarityBlock(
			relativePath,
			similarityFunctionSymbol(pkg.FSet, fn),
			content,
			pkg.FSet.Position(fn.Pos()),
			outline.TestFile(relativePath),
		); block != nil {
			blocks = append(blocks, block)
		}
	}

	return blocks, nil
}

func renderSimilarityFunction(fset *token.FileSet, fn *ast.FuncDecl) (string, error) {
	copyFn := *fn
	copyFn.Doc = nil

	var rendered bytes.Buffer
	if err := format.Node(&rendered, fset, &copyFn); err != nil {
		return "", fmt.Errorf("format similarity function %s: %w", fn.Name.Name, err)
	}

	return rendered.String(), nil
}

// newSimilarityBlock returns the block of one function at a slash-separated
// relativePath, or nil when it has too few tokens to compare.
func newSimilarityBlock(
	relativePath, symbol, content string,
	position token.Position,
	isTest bool,
) *similarityBlock {
	tokens := normalizedSimilarityTokens(content)
	if len(tokens) < similarityMinimumTokens {
		return nil
	}

	packageDir := path.Dir(relativePath)
	if packageDir == "." {
		packageDir = ""
	}

	sum := sha256.Sum256([]byte(content))

	return &similarityBlock{
		Identity:     relativePath + "::" + symbol,
		Symbol:       symbol,
		PackageDir:   packageDir,
		PackageParts: similarityPathParts(packageDir),
		RelativePath: relativePath,
		Content:      content,
		ContentHash:  hex.EncodeToString(sum[:]),
		Position:     position,
		IsTest:       isTest,
		Structural:   structuralShingles(tokens),
	}
}

func similarityFunctionSymbol(fset *token.FileSet, fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}

	var receiver bytes.Buffer
	if err := format.Node(&receiver, fset, fn.Recv.List[0].Type); err != nil {
		return fn.Name.Name
	}

	return receiver.String() + "." + fn.Name.Name
}

func normalizedSimilarityTokens(source string) []string {
	fset := token.NewFileSet()
	file := fset.AddFile("similarity.go", -1, len(source))

	var scan scanner.Scanner
	scan.Init(file, []byte(source), nil, 0)

	identifiers := make(map[string]string)
	tokens := make([]string, 0)

	for {
		_, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}

		if tok == token.SEMICOLON {
			continue
		}

		if tok == token.IDENT {
			normalized, ok := identifiers[lit]
			if !ok {
				normalized = "id" + strconv.Itoa(len(identifiers))
				identifiers[lit] = normalized
			}

			tokens = append(tokens, normalized)

			continue
		}

		if tok == token.INT || tok == token.FLOAT || tok == token.IMAG || tok == token.CHAR {
			tokens = append(tokens, similarityLiteralToken("number", lit))

			continue
		}

		if tok == token.STRING {
			tokens = append(tokens, similarityLiteralToken("string", lit))

			continue
		}

		tokens = append(tokens, tok.String())
	}

	return tokens
}

func similarityLiteralToken(kind, literal string) string {
	sum := sha256.Sum256([]byte(literal))
	return kind + ":" + hex.EncodeToString(sum[:4])
}

func structuralShingles(tokens []string) map[uint64]struct{} {
	const width = 5

	out := make(map[uint64]struct{})
	if len(tokens) < width {
		return out
	}

	for start := 0; start+width <= len(tokens); start++ {
		hash := fnv.New64a()
		for _, value := range tokens[start : start+width] {
			_, _ = hash.Write([]byte(value))
			_, _ = hash.Write([]byte{0})
		}

		out[hash.Sum64()] = struct{}{}
	}

	return out
}
