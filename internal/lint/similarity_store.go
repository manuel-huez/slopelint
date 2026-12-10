package lint

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/manuel-huez/slopelint/internal/gitref"
)

const (
	similarityStampName         = ".slopelint.json"
	similarityCacheSchema       = 1
	similarityVectorMagic       = "SLOPEV01"
	similarityVectorValueBytes  = 4
	similarityVectorInputSchema = 2
)

type similarityStamp struct {
	Schema            int     `json:"schema"`
	SourceDigest      string  `json:"source_digest"`
	RepositoryDigest  string  `json:"repository_digest,omitempty"`
	Model             string  `json:"model"`
	Threshold         float64 `json:"threshold"`
	DescriptionSchema int     `json:"description_schema,omitempty"`
	DescriptionModel  string  `json:"description_model,omitempty"`
	DescriptionEffort string  `json:"description_effort,omitempty"`
	DescriptionDigest string  `json:"description_digest,omitempty"`
	// Review attests that code review ran with this policy and found nothing.
	Review        *codeReviewPolicy `json:"review,omitempty"`
	CheckedBlocks int               `json:"checked_blocks"`
}

// similarityPair identifies a finding by both blocks and their content, so a
// cached finding replays only while both are unchanged.
type similarityPair struct {
	ID        string `json:"id"`
	Left      string `json:"left"`
	LeftHash  string `json:"left_hash"`
	Right     string `json:"right"`
	RightHash string `json:"right_hash"`
}

type similaritySourceFile struct {
	Package string `json:"package"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
}

// similarityRoot is the one source root of the packages, or of the scripts
// when no Go package is scanned. The stamp lives there.
func similarityRoot(pkgs []*LoadedPackage, scripts []string) (string, error) {
	var dirs []string

	for _, pkg := range pkgs {
		if pkg != nil && pkg.Dir != "" {
			dirs = append(dirs, pkg.Dir)
		}
	}

	if len(dirs) == 0 && len(scripts) > 0 {
		dirs = append(dirs, filepath.Dir(scripts[0]))
	}

	var root string

	for _, dir := range dirs {
		candidate, err := findSourceRoot(dir)
		if err != nil {
			return "", err
		}

		if root != "" && root != candidate {
			return "", fmt.Errorf(
				"semantic similarity requires one Go module, found %s and %s",
				root,
				candidate,
			)
		}

		root = candidate
	}

	if root == "" {
		return "", errors.New("cannot find source root for semantic similarity")
	}

	return root, nil
}

// findSourceRoot returns the Go module root above start. A repository without
// go.mod, such as a Python or TypeScript one, uses its Git root, or start
// itself outside Git.
func findSourceRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}

	root, gitRoot := dir, ""

	for {
		if fileExists(filepath.Join(dir, goModFilename)) {
			return dir, nil
		}

		if gitRoot == "" && fileExists(filepath.Join(dir, ".git")) {
			gitRoot = dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			if gitRoot != "" {
				return gitRoot, nil
			}

			return root, nil
		}

		dir = parent
	}
}

// similaritySourceDigest hashes the packages' Go files and the script files.
// Script files have no package, so Go-only digests keep their value.
func similaritySourceDigest(pkgs []*LoadedPackage, scripts []string, root string) (string, error) {
	filesByPath := make(map[string]similaritySourceFile)

	for _, filename := range scripts {
		key, sourceFile, err := similaritySourceFileForPath("", filename, root)
		if err != nil {
			return "", err
		}

		filesByPath[key] = sourceFile
	}

	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}

		for _, filename := range pkg.repoFiles {
			key, sourceFile, err := similaritySourceFileForPath(pkg.ImportPath, filename, root)
			if err != nil {
				return "", err
			}

			filesByPath[key] = sourceFile
		}
	}

	files := make([]similaritySourceFile, 0, len(filesByPath))
	for _, file := range filesByPath {
		files = append(files, file)
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].Package != files[j].Package {
			return files[i].Package < files[j].Package
		}

		return files[i].Path < files[j].Path
	})

	fingerprint := struct {
		Schema int                    `json:"schema"`
		Files  []similaritySourceFile `json:"files"`
	}{
		Schema: similaritySchema,
		Files:  files,
	}

	data, err := json.Marshal(fingerprint)
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:]), nil
}

func similaritySourceFileForPath(
	importPath string,
	filename string,
	root string,
) (string, similaritySourceFile, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", similaritySourceFile{}, fmt.Errorf(
			"hash similarity source %s: %w",
			filename,
			err,
		)
	}

	relativePath, err := filepath.Rel(root, filename)
	if err != nil {
		return "", similaritySourceFile{}, err
	}

	if relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
		return "", similaritySourceFile{}, fmt.Errorf(
			"similarity source %s is outside module root %s",
			filename,
			root,
		)
	}

	relativePath = filepath.ToSlash(relativePath)
	sum := sha256.Sum256(data)

	return importPath + "\x00" + relativePath, similaritySourceFile{
		Package: importPath,
		Path:    relativePath,
		SHA256:  hex.EncodeToString(sum[:]),
	}, nil
}

func loadSimilarityStamp(root string) (similarityStamp, error) {
	path := filepath.Join(root, similarityStampName)

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return similarityStamp{}, nil
	}

	if err != nil {
		return similarityStamp{}, err
	}

	var stamp similarityStamp
	if err := json.Unmarshal(data, &stamp); err != nil {
		return similarityStamp{}, fmt.Errorf("decode %s: %w", similarityStampName, err)
	}

	if stamp.Schema == 0 {
		return similarityStamp{}, fmt.Errorf("decode %s: missing schema", similarityStampName)
	}

	return stamp, nil
}

func newSimilarityStamp(
	sourceDigest string,
	checkedBlocks int,
	descriptionsEnabled bool,
	descriptionDigest string,
	opts SimilarityOptions,
) similarityStamp {
	stamp := similarityStamp{
		Schema:        similaritySchema,
		SourceDigest:  sourceDigest,
		Model:         opts.embeddingModel(),
		Threshold:     opts.threshold(),
		CheckedBlocks: checkedBlocks,
	}

	if descriptionsEnabled {
		stamp.DescriptionSchema = similarityDescriptionPromptSchema
		stamp.DescriptionModel = similarityDescriptionModel
		stamp.DescriptionEffort = similarityDescriptionEffort
		stamp.DescriptionDigest = descriptionDigest
	}

	return stamp
}

func (stamp similarityStamp) policyMatches(opts SimilarityOptions) bool {
	return stamp.Schema == similaritySchema &&
		stamp.Model == opts.embeddingModel() &&
		stamp.Threshold == opts.threshold() &&
		(stamp.Review == nil || *stamp.Review == codeReviewCurrentPolicy) &&
		stamp.descriptionPolicyMatches()
}

func (stamp similarityStamp) descriptionPolicyMatches() bool {
	if stamp.DescriptionModel == "" {
		return stamp.DescriptionSchema == 0 &&
			stamp.DescriptionEffort == "" &&
			stamp.DescriptionDigest == ""
	}

	return stamp.DescriptionSchema == similarityDescriptionPromptSchema &&
		stamp.DescriptionModel == similarityDescriptionModel &&
		stamp.DescriptionEffort == similarityDescriptionEffort &&
		len(stamp.DescriptionDigest) == sha256.Size*2
}

func (stamp similarityStamp) covers(
	opts SimilarityOptions,
	sourceDigest string,
	descriptionsEnabled bool,
	reviewed bool,
) bool {
	return stamp.policyMatches(opts) &&
		stamp.SourceDigest == sourceDigest &&
		(!descriptionsEnabled || stamp.DescriptionModel != "") &&
		(!reviewed || stamp.Review != nil)
}

// verifySimilarityStamp checks a committed stamp; a missing one has Schema 0.
// Unless the Codex channel is off, the stamp must attest code review.
func verifySimilarityStamp(
	stamp similarityStamp,
	sourceDigest string,
	opts SimilarityOptions,
) error {
	if stamp.Schema == 0 {
		return fmt.Errorf(
			"%s is missing; run slopelint locally and commit the generated stamp",
			similarityStampName,
		)
	}

	// Name the differing setting: CI must use the same model and threshold as
	// the machine that wrote the stamp.
	if stamp.Schema == similaritySchema && stamp.Model != opts.embeddingModel() {
		return fmt.Errorf(
			"%s uses embedding model %q, but %s is %q; use the same value everywhere",
			similarityStampName,
			stamp.Model,
			similarityEmbeddingModelEnv,
			opts.embeddingModel(),
		)
	}

	if stamp.Schema == similaritySchema && stamp.Threshold != opts.threshold() {
		return fmt.Errorf(
			"%s uses similarity threshold %g, but %s is %g; use the same value everywhere",
			similarityStampName,
			stamp.Threshold,
			similarityThresholdEnv,
			opts.threshold(),
		)
	}

	if !stamp.policyMatches(opts) {
		return fmt.Errorf(
			"%s uses an obsolete semantic similarity policy; run slopelint locally",
			similarityStampName,
		)
	}

	reviewRequired, err := codexEnabledFromEnv()
	if err != nil {
		return err
	}

	if reviewRequired && stamp.Review == nil {
		return fmt.Errorf(
			"%s lacks code review; run slopelint locally with the Codex CLI, or set %s=off",
			similarityStampName,
			codexEnv,
		)
	}

	if stamp.SourceDigest != sourceDigest {
		return fmt.Errorf(
			"%s is stale; run slopelint locally and commit the updated stamp",
			similarityStampName,
		)
	}

	return nil
}

func storeSimilarityStamp(root string, stamp similarityStamp) error {
	if repositoryDigest, err := similarityRepositoryDigest(root); err == nil {
		stamp.RepositoryDigest = repositoryDigest
	}

	data, err := json.MarshalIndent(stamp, "", "  ")
	if err != nil {
		return err
	}

	data = append(data, '\n')

	path := filepath.Join(root, similarityStampName)
	if err := writeFileAtomically(path, data); err != nil {
		return fmt.Errorf("write %s: %w", similarityStampName, err)
	}

	return nil
}

func refreshSimilarityStamp(root string, stamp similarityStamp) error {
	digest, err := similarityRepositoryDigest(root)
	if err == nil && stamp.RepositoryDigest != digest {
		return storeSimilarityStamp(root, stamp)
	}

	return nil
}

// similarityRepositoryDigest hashes the module's Go inputs and, when it has
// any, its script files, so Go-only digests keep their value.
func similarityRepositoryDigest(root string) (string, error) {
	location, err := repositoryCacheLocationForDir(root)
	if err != nil || !location.git {
		return "", errAnalysisCacheDisabled
	}

	digest, err := repoAnalysisWalkDigest(root, similarityRepositoryPathspecs)
	if err != nil {
		return "", err
	}

	scripts, err := moduleScriptFiles(root)
	if err != nil || len(scripts) == 0 {
		return digest, err
	}

	scriptDigest, err := similaritySourceDigest(nil, scripts, root)
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256([]byte(digest + "\x00" + scriptDigest))

	return hex.EncodeToString(sum[:]), nil
}

func similarityVectorCacheRoot(dir string) (string, error) {
	root, err := slopelintCacheRoot(dir)
	if err != nil {
		return "", err
	}

	return filepath.Join(root, fmt.Sprintf("similarity-v%d", similarityCacheSchema)), nil
}

func loadSimilarityVector(root, key string) ([]float32, bool) {
	data, err := os.ReadFile(similarityVectorPath(root, key))
	if err != nil || len(data) < len(similarityVectorMagic)+similarityVectorValueBytes {
		return nil, false
	}

	if string(data[:len(similarityVectorMagic)]) != similarityVectorMagic {
		return nil, false
	}

	dimensions := int(binary.LittleEndian.Uint32(data[len(similarityVectorMagic):]))

	expected := len(similarityVectorMagic) +
		similarityVectorValueBytes +
		dimensions*similarityVectorValueBytes
	if dimensions <= 0 || dimensions > 65536 || len(data) != expected {
		return nil, false
	}

	vector := make([]float32, dimensions)

	offset := len(similarityVectorMagic) + similarityVectorValueBytes
	for i := range vector {
		vector[i] = math.Float32frombits(binary.LittleEndian.Uint32(
			data[offset+i*similarityVectorValueBytes:],
		))
	}

	if normalizeSimilarityVector(vector) != nil {
		return nil, false
	}

	return vector, true
}

func storeSimilarityVector(root, key string, vector []float32) error {
	normalized := append([]float32(nil), vector...)
	if err := normalizeSimilarityVector(normalized); err != nil {
		return err
	}

	data := make(
		[]byte,
		len(similarityVectorMagic)+similarityVectorValueBytes+
			len(normalized)*similarityVectorValueBytes,
	)
	copy(data, similarityVectorMagic)
	binary.LittleEndian.PutUint32(data[len(similarityVectorMagic):], uint32(len(normalized)))

	offset := len(similarityVectorMagic) + similarityVectorValueBytes
	for i, value := range normalized {
		binary.LittleEndian.PutUint32(
			data[offset+i*similarityVectorValueBytes:],
			math.Float32bits(value),
		)
	}

	return writeFileAtomically(similarityVectorPath(root, key), data)
}

func similarityVectorPath(root, key string) string {
	return filepath.Join(root, "vectors", key[:2], key[2:]+".bin")
}

// codexRecords holds Codex description and review records. A record's path
// comes from a hash of the model, prompt and source, so one copy is valid in
// every clone. Each record is written to this machine's cache at once, so an
// interrupted run keeps it. In a Git repository it then moves to a hidden ref
// that other worktrees and clones share.
type codexRecords struct {
	sync.Mutex

	disk    string
	ref     *gitref.Store
	written []string
}

func openCodexRecords(
	ctx context.Context,
	sourceRoot string,
	opts SimilarityOptions,
) (*codexRecords, error) {
	disk, err := similarityVectorCacheRoot(opts.cacheDir)
	if err != nil {
		return nil, err
	}

	records := &codexRecords{disk: disk}

	// Outside Git, records stay on disk only.
	location, locationErr := repositoryCacheLocationForDir(sourceRoot)
	if locationErr == nil && location.git {
		records.ref, err = gitref.Open(
			ctx,
			location.sourceRoot,
			fmt.Sprintf("codex-v%d", similarityCacheSchema),
		)
		if err != nil {
			_, _ = fmt.Fprintf(
				os.Stderr,
				"slopelint: warning: could not read Codex cache ref: %v\n",
				err,
			)
		}
	}

	return records, nil
}

// load finds a record on the ref, then in this machine's cache, then on the
// remote ref. A record found only in this machine's cache joins the ref.
func (records *codexRecords) load(ctx context.Context, path string) ([]byte, bool) {
	if records == nil {
		return nil, false
	}

	if records.ref != nil {
		if data, ok := records.ref.Load(ctx, path); ok {
			return data, true
		}
	}

	if data, err := os.ReadFile(records.diskPath(path)); err == nil {
		if records.ref != nil {
			records.ref.Add(path, data)
		}

		return data, true
	}

	if records.ref == nil {
		return nil, false
	}

	fetched, err := records.ref.Fetch(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "slopelint: warning: could not fetch Codex cache: %v\n", err)
	}

	if !fetched {
		return nil, false
	}

	return records.ref.Load(ctx, path)
}

func (records *codexRecords) store(path string, data []byte) error {
	if records == nil {
		return nil
	}

	if err := writeFileAtomically(records.diskPath(path), data); err != nil {
		return err
	}

	if records.ref != nil {
		records.ref.Add(path, data)
	}

	records.Lock()
	records.written = append(records.written, path)
	records.Unlock()

	return nil
}

// flush commits this run's records to the ref, removes their disk copies and
// pushes the ref. Failures only warn: disk copies stay until a later run
// commits them. Older disk records stay for other repositories.
func (records *codexRecords) flush(ctx context.Context) {
	if records == nil || records.ref == nil {
		return
	}

	if err := records.ref.Commit(ctx); err != nil {
		_, _ = fmt.Fprintf(
			os.Stderr,
			"slopelint: warning: could not save Codex cache ref: %v\n",
			err,
		)

		return
	}

	records.Lock()
	for _, path := range records.written {
		_ = os.Remove(records.diskPath(path))
	}
	records.Unlock()

	if err := records.ref.Push(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "slopelint: warning: could not share Codex cache: %v\n", err)
	}
}

func (records *codexRecords) diskPath(path string) string {
	return filepath.Join(records.disk, filepath.FromSlash(path))
}
