package lint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

const (
	similarityTestPurpose      = "Returns normalized active names in stable sorted order."
	similarityPurposeJSONField = `"purpose"`
)

type similarityTestDescriber struct {
	calls    int
	requests int
}

func (describer *similarityTestDescriber) describe(
	_ context.Context,
	requests []similarityDescriptionRequest,
	_ func(similarityDescriptionRequest) bool,
	accept func([]similarityDescription) error,
) error {
	describer.calls++
	describer.requests += len(requests)

	out := make([]similarityDescription, len(requests))
	for index, request := range requests {
		out[index] = similarityDescriptionForTest(request)
	}

	return accept(out)
}

func similarityDescriptionForTest(request similarityDescriptionRequest) similarityDescription {
	if request.Detail {
		if request.Kind == similarityDescriptionTest {
			return similarityDescription{
				ID:         request.ID,
				Subject:    "blank-name validation",
				Scenario:   "input contains only whitespace",
				Setup:      []string{"provide one whitespace-only name"},
				Action:     []string{"collect active names"},
				Assertions: []string{"an error is returned"},
				Contract:   "Whitespace-only names always return an error before any result.",
			}
		}

		return similarityDescription{
			ID:         request.ID,
			Purpose:    similarityTestPurpose,
			Inputs:     []string{"caller-provided row collection"},
			Outputs:    []string{"sorted normalized names"},
			Processing: []string{"filter disabled rows", "normalize names", "sort accepted names"},
		}
	}

	if request.Kind == similarityDescriptionTest {
		return similarityDescription{
			ID:                request.ID,
			ContractSignature: "Whitespace-only names produce an error before returning any result.",
			ScenarioSignature: "One supplied name contains only whitespace characters.",
			OracleSignature:   "Collecting active names returns an error for whitespace-only input.",
		}
	}

	if strings.Contains(request.Content, "func third") {
		return similarityDescription{
			ID:                request.ID,
			IntentSignature:   "Aggregates indexed numeric values into one deterministic total result.",
			FlowSignature:     "Caller numbers pass indexed arithmetic branches and produce one total.",
			BoundarySignature: "Zero values alter accumulation by index.",
		}
	}

	return similarityDescription{
		ID:              request.ID,
		IntentSignature: similarityTestPurpose,
		FlowSignature:   "Caller rows are filtered and normalized into stably sorted active names.",
	}
}

func requireNoSimilarityIssues(t *testing.T, issues []Issue, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}

	if len(issues) != 0 {
		t.Fatalf("similarity issues = %v", issues)
	}
}

func requireSimilarityCount(t *testing.T, name string, got, want int) {
	t.Helper()

	if got != want {
		t.Fatalf("%s = %d, want %d", name, got, want)
	}
}

func requireSimilarityTextFields(
	t *testing.T,
	name string,
	value string,
	required []string,
	forbidden []string,
) {
	t.Helper()

	for _, field := range required {
		if !strings.Contains(value, field) {
			t.Fatalf("%s lacks %q: %s", name, field, value)
		}
	}

	for _, field := range forbidden {
		if strings.Contains(value, field) {
			t.Fatalf("%s contains %q: %s", name, field, value)
		}
	}
}

type similarityPartialTestDescriber struct{}

func (*similarityPartialTestDescriber) describe(
	_ context.Context,
	requests []similarityDescriptionRequest,
	_ func(similarityDescriptionRequest) bool,
	accept func([]similarityDescription) error,
) error {
	descriptions := []similarityDescription{similarityDescriptionForTest(requests[0])}
	if err := accept(descriptions); err != nil {
		return err
	}

	return errors.New("planned batch failure")
}

func TestSimilarityDescriptionsCacheSeparateProductionAndTestShapes(t *testing.T) {
	t.Parallel()

	const sharedHash = "same"

	cacheRoot := t.TempDir()
	describer := new(similarityTestDescriber)
	blocks := []*similarityBlock{
		{Identity: "sample.go::load", Content: "func load() {}", ContentHash: sharedHash},
		{
			Identity:    "sample_test.go::TestLoad",
			Content:     "func TestLoad(t *testing.T) {}",
			ContentHash: sharedHash,
			IsTest:      true,
		},
	}

	digest, err := populateSimilarityDescriptions(
		t.Context(),
		blocks,
		withDiskRecords(codexRuntime{describer: describer, enabled: true}, cacheRoot),
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(digest) != 64 || describer.calls != 1 {
		t.Fatalf("digest=%q calls=%d", digest, describer.calls)
	}

	requireSimilarityTextFields(
		t,
		"production signature",
		blocks[0].Description,
		[]string{"INTENT ", "FLOW "},
		[]string{"PURPOSE "},
	)
	requireSimilarityTextFields(
		t,
		"test signature",
		blocks[1].Description,
		[]string{"CONTRACT ", "SCENARIO ", "ORACLE "},
		[]string{"SUBJECT "},
	)

	reloaded := []*similarityBlock{
		{Identity: blocks[0].Identity, Content: blocks[0].Content, ContentHash: sharedHash},
		{
			Identity:    blocks[1].Identity,
			Content:     blocks[1].Content,
			ContentHash: sharedHash,
			IsTest:      true,
		},
	}

	reloadedDigest, err := populateSimilarityDescriptions(
		t.Context(),
		reloaded,
		withDiskRecords(codexRuntime{describer: describer, enabled: true}, cacheRoot),
	)
	if err != nil {
		t.Fatal(err)
	}

	if reloadedDigest != digest || describer.calls != 1 {
		t.Fatalf("cached digest=%q calls=%d, want %q/1", reloadedDigest, describer.calls, digest)
	}
}

func TestSimilarityDescriptionsPersistCompletedBatchesBeforeFailure(t *testing.T) {
	t.Parallel()

	cacheRoot := t.TempDir()
	blocks := []*similarityBlock{
		{Identity: "sample.go::first", Content: "func first() {}", ContentHash: "hash-a"},
		{Identity: "sample.go::second", Content: "func second() {}", ContentHash: "hash-b"},
	}

	_, err := populateSimilarityDescriptions(
		t.Context(),
		blocks,
		withDiskRecords(codexRuntime{
			describer: new(similarityPartialTestDescriber),
			enabled:   true,
		}, cacheRoot),
	)
	if err == nil || !strings.Contains(err.Error(), "planned batch failure") {
		t.Fatalf("partial run error = %v", err)
	}

	retry := new(similarityTestDescriber)

	digest, err := populateSimilarityDescriptions(
		t.Context(),
		blocks,
		withDiskRecords(codexRuntime{describer: retry, enabled: true}, cacheRoot),
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(digest) != 64 || retry.requests != 1 {
		t.Fatalf("digest=%q retried requests=%d, want one missing block", digest, retry.requests)
	}
}

func storeSimilarityCacheWithOlderPolicy(
	t *testing.T,
	cacheDir, moduleRoot string,
	stamp similarityStamp,
) string {
	t.Helper()

	cacheRoot, err := similarityVectorCacheRoot(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	cache, ok := loadSimilarityScanCache(
		cacheRoot,
		moduleRoot,
		true,
		stamp.SourceDigest,
		SimilarityOptions{},
	)
	if !ok {
		t.Fatal("missing warm scan cache")
	}

	cache.SimilaritySchema--
	cache.Matches, cache.Findings = nil, nil

	data, err := encodeSimilarityScanCache(cache)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeFileAtomically(
		similarityScanCachePath(cacheRoot, moduleRoot, true, stamp.SourceDigest),
		data,
	); err != nil {
		t.Fatal(err)
	}

	stamp.Schema--
	if err := storeSimilarityStamp(moduleRoot, stamp); err != nil {
		t.Fatal(err)
	}

	return cacheRoot
}

func TestSimilarityDescriptionsEmbedAndStampThroughExistingLintPath(t *testing.T) {
	// The fake describer needs the Codex channel on, whatever the host exports.
	t.Setenv(codexEnv, "auto")

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeFile(t, filepath.Join(tmp, similarityTestFilename), ignoredSimilarityTestSource)

	describer := new(similarityTestDescriber)
	embedder := &similarityTestEmbedder{vector: func(input string) []float32 {
		if strings.Contains(input, "func first") || strings.HasPrefix(input, "KIND ") {
			return []float32{1, 0}
		}

		if strings.Contains(input, "func second") {
			return []float32{0.96, 0.28}
		}

		return []float32{0, 1}
	}}
	options := SimilarityOptions{
		CacheEnabled: true,
		cacheDir:     cacheDir,
		describer:    describer,
		embedder:     embedder,
	}

	issues, err := checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		options,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireNoSimilarityIssues(t, issues, err)

	requireSimilarityCount(t, "description calls", describer.calls, 2)
	requireSimilarityCount(t, "description requests", describer.requests, 4)
	requireSimilarityCount(t, "embedding batches", embedder.calls, 2)

	stamp, err := loadSimilarityStamp(tmp)
	if err != nil {
		t.Fatal(err)
	}

	if !stamp.policyMatches(options) {
		t.Fatalf("enriched stamp policy = %#v", stamp)
	}

	if stamp.DescriptionModel != similarityDescriptionModel {
		t.Fatalf("description model = %q", stamp.DescriptionModel)
	}

	if len(stamp.DescriptionDigest) != 64 {
		t.Fatalf("enriched stamp = %#v", stamp)
	}

	issues, err = checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		options,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireNoSimilarityIssues(t, issues, err)

	requireSimilarityCount(t, "hot description calls", describer.calls, 2)
	requireSimilarityCount(t, "hot embedding batches", embedder.calls, 2)

	// An old policy can omit a now-reportable pair. Rescore it from cached vectors
	// and descriptions.
	cacheRoot := storeSimilarityCacheWithOlderPolicy(t, cacheDir, tmp, stamp)

	issues, err = checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		options,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireNoSimilarityIssues(t, issues, err)
	requireSimilarityCount(t, "policy change description calls", describer.calls, 2)
	requireSimilarityCount(t, "policy change embedding batches", embedder.calls, 2)

	cache, ok := loadSimilarityScanCache(cacheRoot, tmp, true, stamp.SourceDigest, options)
	if !ok || cache.SimilaritySchema != similaritySchema || len(cache.Matches) != 1 {
		t.Fatalf(
			"policy change did not rescore cached pair: schema=%d matches=%d",
			cache.SimilaritySchema,
			len(cache.Matches),
		)
	}

	requireSimilaritySettingChanges(t, tmp, options, embedder)

	withoutCodex := options
	withoutCodex.describer = nil

	t.Setenv(codexEnv, offText)
	issues, err = checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		withoutCodex,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireNoSimilarityIssues(t, issues, err)
	t.Setenv(codexEnv, "auto")

	requireSimilarityCount(t, "embedding batches without Codex", embedder.calls, 2)

	renamed := strings.NewReplacer("first", "renamedFirst", "values", "inputs", "total", "sum").
		Replace(similarityTestSource)
	writeFile(t, filepath.Join(tmp, similarityTestFilename), renamed)

	if _, err := checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		SimilarityOptions{CI: true}, nil, similarityTestIgnores(t, tmp)); err == nil {
		t.Fatal("CI accepted stale source attestation after rename")
	}

	issues, err = checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		options,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireSingleSimilarityIssue(t, issues, err)
	requireSimilarityCount(t, "description requests after rename", describer.requests, 4)
	requireSimilarityCount(t, "source embedding batches after rename", embedder.calls, 3)
}

// requireSimilaritySettingChanges checks that a threshold change rescores from
// cached vectors, another model embeds again, and CI names the setting that
// differs from the stamp. It ends with the default settings restored.
func requireSimilaritySettingChanges(
	t *testing.T,
	tmp string,
	options SimilarityOptions,
	embedder *similarityTestEmbedder,
) {
	t.Helper()

	calls := embedder.calls
	rescored := options
	rescored.Threshold = similaritySameFileThreshold + 0.001
	otherModel := options
	otherModel.EmbeddingModel = "other-model"
	otherEmbedder := &similarityTestEmbedder{vector: embedder.vector}
	otherModel.embedder = otherEmbedder

	for _, test := range []struct {
		options SimilarityOptions
		env     string
	}{{rescored, similarityThresholdEnv}, {otherModel, similarityEmbeddingModelEnv}} {
		pkgs := loadPackagesForTest(t, tmp)
		issues, err := checkSemanticCode(
			t.Context(),
			pkgs,
			nil,
			test.options,
			nil,
			similarityTestIgnores(t, tmp),
		)
		requireNoSimilarityIssues(t, issues, err)

		pkgs = loadPackagesForTest(t, tmp)

		_, err = checkSemanticCode(
			t.Context(),
			pkgs,
			nil,
			SimilarityOptions{CI: true},
			nil,
			similarityTestIgnores(t, tmp),
		)
		if err == nil || !strings.Contains(err.Error(), test.env) {
			t.Fatalf("CI error = %v, want %s", err, test.env)
		}
	}

	requireSimilarityCount(t, "threshold change embedding batches", embedder.calls, calls)

	if otherEmbedder.calls == 0 {
		t.Fatal("model change reused cached vectors")
	}

	// Restore the default scan cache that later rename checks reuse.
	issues, err := checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		options,
		nil,
		similarityTestIgnores(t, tmp),
	)
	requireNoSimilarityIssues(t, issues, err)
}

func TestSimilarityDescriptionsCoverAllBlocksIndependentlyOfSource(t *testing.T) {
	// The fake describer needs the Codex channel on, whatever the host exports.
	t.Setenv(codexEnv, "auto")

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeFile(t, filepath.Join(tmp, similarityTestFilename), ignoredSimilarityTestSource+`

func third(values []int) int {
	total := 7
	for index, value := range values {
		if index%5 == 0 {
			total *= value + 3
			continue
		}
		if value == 0 {
			total += index
		} else {
			total -= value * index
		}
	}
	return total
}
`)

	describer := new(similarityTestDescriber)
	embedder := &similarityTestEmbedder{vector: func(input string) []float32 {
		switch {
		case strings.Contains(input, "Aggregates indexed"):
			return []float32{0, 0, 1}
		case strings.HasPrefix(input, "KIND "), strings.Contains(input, "func first"):
			return []float32{1, 0, 0}
		case strings.Contains(input, "func second"):
			return []float32{0.96, 0.28, 0}
		default:
			return []float32{0, 0, 1}
		}
	}}

	issues, err := checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		SimilarityOptions{
			CacheEnabled: true,
			cacheDir:     cacheDir,
			describer:    describer,
			embedder:     embedder,
		},
		nil,
		similarityTestIgnores(t, tmp),
	)

	requireNoSimilarityIssues(t, issues, err)

	requireSimilarityCount(t, "described blocks", describer.requests, 5)

	if embedder.calls != 2 {
		t.Fatalf("embedding calls = %d, want source plus all descriptions", embedder.calls)
	}
}

func TestSimilarityEnrichmentRescansUnchangedSourcePairs(t *testing.T) {
	t.Setenv(codexEnv, offText)

	tmp := newTestModule(t)
	cacheDir := t.TempDir()
	writeSimilarityTestSource(t, tmp)

	sourceScore := 0.20
	embedder := &similarityTestEmbedder{vector: func(input string) []float32 {
		if strings.HasPrefix(input, "KIND ") || strings.Contains(input, "func first") {
			return []float32{1, 0}
		}

		return []float32{float32(sourceScore), float32(math.Sqrt(1 - sourceScore*sourceScore))}
	}}
	issues, err := checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		SimilarityOptions{
			CacheEnabled: true,
			cacheDir:     cacheDir,
			embedder:     embedder,
		},
		nil,
		nil,
	)

	requireNoSimilarityIssues(t, issues, err)
	t.Setenv(codexEnv, "auto")

	issues, err = checkSemanticCode(
		t.Context(),
		loadPackagesForTest(t, tmp),
		nil,
		SimilarityOptions{
			CacheEnabled: true,
			cacheDir:     cacheDir,
			describer:    new(similarityTestDescriber),
			embedder:     embedder,
		},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(issues) != 1 || issues[0].Kind != similarityIssueKind {
		t.Fatalf("enriched issues = %#v, want independent behavior match", issues)
	}

	if !strings.Contains(issues[0].Message, "PURPOSE") ||
		!strings.Contains(issues[0].Message, "PROCESS") {
		t.Fatalf("finding lacks agent detail: %s", issues[0].Message)
	}
}

func TestSimilarityDescriptionValidationRejectsMixedShape(t *testing.T) {
	t.Parallel()

	description := similarityDescription{
		Schema:     similarityDescriptionPromptSchema,
		Model:      similarityDescriptionModel,
		Effort:     similarityDescriptionEffort,
		Kind:       similarityDescriptionProduction,
		Detail:     true,
		Purpose:    similarityTestPurpose,
		Processing: []string{"normalize names"},
		Subject:    "unexpected test subject",
	}
	if err := description.validate(); err == nil ||
		!strings.Contains(err.Error(), "contains test fields") {
		t.Fatalf("validation error = %v", err)
	}
}

func TestSimilarityDescriptionStampPolicyTracksEnrichment(t *testing.T) {
	t.Parallel()

	digest := strings.Repeat("a", 64)

	var opts SimilarityOptions

	enriched := newSimilarityStamp("source", 2, true, digest, opts)
	if !enriched.policyMatches(opts) || !enriched.covers(opts, "source", true, false) ||
		!enriched.covers(opts, "source", false, false) ||
		enriched.covers(opts, "source", true, true) {
		t.Fatalf("enriched stamp = %#v", enriched)
	}

	sourceOnly := newSimilarityStamp("source", 2, false, "", opts)
	if !sourceOnly.policyMatches(opts) || !sourceOnly.covers(opts, "source", false, false) ||
		sourceOnly.covers(opts, "source", true, false) {
		t.Fatalf("source-only stamp = %#v", sourceOnly)
	}

	reviewed := enriched
	reviewed.Review = &codeReviewCurrentPolicy

	if !reviewed.covers(opts, "source", true, true) {
		t.Fatalf("reviewed stamp = %#v", reviewed)
	}

	reviewed.Review = &codeReviewPolicy{Go: codeReviewCurrentPolicy.Go - 1}
	if reviewed.policyMatches(opts) {
		t.Fatal("obsolete review policy accepted")
	}

	enriched.DescriptionDigest = "short"
	if enriched.policyMatches(opts) {
		t.Fatal("short description digest accepted")
	}
}

func TestSimilarityRenameFingerprint(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, before, after string
		equal               bool
	}{
		{"private and locals", `func first(x int) int { y := x + 1; return y }`, `func second(input int) int { output := input + 1; return output }`, true},
		{"shadowed locals", `func f(x int) int { if x > 0 { x := x + 1; println(x) }; return x }`, `func f(input int) int { if input > 0 { inner := input + 1; println(inner) }; return input }`, true},
		{"shadow changes binding", `func f(x int) int { if x > 0 { x := x + 1; println(x) }; return x }`, `func f(x int) int { if x > 0 { y := x + 1; println(x) }; return x }`, false},
		{"API", `func f(x string) string { return strings.TrimSpace(x) }`, `func f(x string) string { return strings.ToUpper(x) }`, false},
		{"literal", `func f(x int) int { return x + 1 }`, `func f(x int) int { return x + 2 }`, false},
		{"flow", `func f(x int) int { return x + 1 }`, `func f(x int) int { return x - 1 }`, false},
		{"callee", `func f(x int) int { return helper(x) }`, `func f(x int) int { return other(x) }`, false},
		{"type", `func f(x First) { consume(x) }`, `func f(x Second) { consume(x) }`, false},
		{"public function", `func First(x int) int { return x }`, `func Second(x int) int { return x }`, false},
		{"method", `func (x T) first() int { return x.n }`, `func (x T) second() int { return x.n }`, false},
		{"receiver", `func (x T) method() int { return x.n }`, `func (value T) method() int { return value.n }`, true},
		{"literal key", `func f(x int) S { return S{x:x} }`, `func f(y int) S { return S{y:y} }`, false},
		{"literal value", `func f(x int) S { return S{field:x} }`, `func f(y int) S { return S{field:y} }`, true},
		{"closure", `func f(x int) func(int) int { return func(y int) int { return x + y } }`, `func f(input int) func(int) int { return func(other int) int { return input + other } }`, true},
		{"entrypoint", `func first() { println(1) }`, `func init() { println(1) }`, false},
		{"named result", `func f(x int) (out int) { out = x; return }`, `func f(in int) (result int) { result = in; return }`, true},
		{"range", `func f(xs []int) int { out := 0; for _, x := range xs { out += x }; return out }`, `func f(values []int) int { sum := 0; for _, value := range values { sum += value }; return sum }`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			before := similarityRenameFingerprint(test.before)

			after := similarityRenameFingerprint(test.after)
			if before == "" || after == "" || (before == after) != test.equal {
				t.Fatalf("rename fingerprints %q / %q, want equal=%t", before, after, test.equal)
			}
		})
	}

	if got := similarityRenameFingerprint("not Go code"); got != "" {
		t.Fatalf("invalid source fingerprint = %q", got)
	}
}

func TestSimilarityDescriptionsReuseRenames(t *testing.T) {
	t.Parallel()

	makeBlock := func(content string) *similarityBlock {
		hash := sha256.Sum256([]byte(content))

		return &similarityBlock{
			Identity: "sample.go::function", RelativePath: "sample.go",
			Content: content, ContentHash: hex.EncodeToString(hash[:]),
		}
	}
	before := makeBlock(`func first(x int) int { y := x + 1; return y }`)
	runtime := codexRuntime{enabled: true, describer: new(similarityTestDescriber)}

	root := t.TempDir()
	if _, err := populateSimilarityDescriptions(
		t.Context(),
		[]*similarityBlock{before},
		withDiskRecords(runtime, root),
	); err != nil {
		t.Fatal(err)
	}

	if err := populateSimilarityDetails(
		t.Context(),
		[]*similarityBlock{before},
		withDiskRecords(runtime, root),
	); err != nil {
		t.Fatal(err)
	}

	previous := similarityScanCache{
		Schema:            similarityScanCacheSchema,
		SimilaritySchema:  similaritySchema,
		SourceDigest:      before.ContentHash,
		DescriptionDigest: strings.Repeat("a", 64),
		Model:             similarityDefaultEmbeddingModel,
		Threshold:         similaritySameFileThreshold,
		Descriptions:      true,
		DescriptionSchema: similarityDescriptionPromptSchema,
		DescriptionModel:  similarityDescriptionModel,
		DescriptionEffort: similarityDescriptionEffort,
		Blocks:            cacheSimilarityBlocks([]*similarityBlock{before}),
	}

	for _, test := range []struct {
		name, content, path string
		stale               bool
		want                int
	}{
		{name: "rename", content: `func second(input int) int { output := input + 1; return output }`},
		{name: "API change", content: `func second(input int) int { output := other(input); return output }`, want: 2},
		{name: "literal change", content: `func second(input int) int { output := input + 2; return output }`, want: 2},
		{name: "different file", content: `func third(input int) int { output := input + 1; return output }`, path: "other.go", want: 2},
		{name: "stale policy", content: `func fourth(input int) int { output := input + 1; return output }`, stale: true, want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			after := makeBlock(test.content)
			if test.path != "" {
				after.RelativePath = test.path
			}

			cache := previous
			if test.stale {
				cache.DescriptionSchema--
			}

			if err := reuseRenamedSimilarityDescriptions(
				[]*similarityBlock{after},
				cache,
				&sharedCache{similarityRoot: root},
				SimilarityOptions{},
			); err != nil {
				t.Fatal(err)
			}

			describer := new(similarityTestDescriber)

			runtime := codexRuntime{enabled: true, describer: describer}
			if _, err := populateSimilarityDescriptions(
				t.Context(),
				[]*similarityBlock{after},
				withDiskRecords(runtime, root),
			); err != nil {
				t.Fatal(err)
			}

			if err := populateSimilarityDetails(
				t.Context(),
				[]*similarityBlock{after},
				withDiskRecords(runtime, root),
			); err != nil {
				t.Fatal(err)
			}

			if describer.requests != test.want {
				t.Fatalf("requests = %d, want %d", describer.requests, test.want)
			}

			if after.ContentHash == before.ContentHash {
				t.Fatal("exact source hash erased rename")
			}

			if len(previous.changedBlocks([]*similarityBlock{after})) != 1 {
				t.Fatal("rename skipped source rescan")
			}
		})
	}
}

// ignoredSimilarityTestSource ignores the duplicate reported at first, so a
// run can stamp the source.
const ignoredSimilarityTestSource = "package sample\n\n" +
	"//slopelint:ignore semantic_duplicate -- test pair\n" + similarityTestSourceBody

func similarityTestIgnores(t *testing.T, dir string) *ignoreSet {
	t.Helper()

	ignores := loadIgnores([]string{filepath.Join(dir, similarityTestFilename)})
	ignores.complete = true

	return ignores
}

func withDiskRecords(runtime codexRuntime, dir string) codexRuntime {
	runtime.records = &sharedCache{similarityRoot: dir}

	return runtime
}
