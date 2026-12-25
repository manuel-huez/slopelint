package lint

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	deadcodecheck "github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

type packageMeta struct {
	Dir             string   `json:"Dir"`
	Standard        bool     `json:"Standard"`
	ImportPath      string   `json:"ImportPath"`
	Name            string   `json:"Name"`
	ForTest         string   `json:"ForTest"`
	Export          string   `json:"Export"`
	BuildID         string   `json:"BuildID"`
	GoFiles         []string `json:"GoFiles"`
	CgoFiles        []string `json:"CgoFiles"`
	CompiledGoFiles []string `json:"CompiledGoFiles"`
	Imports         []string `json:"Imports"`
	TestImports     []string `json:"TestImports"`
	XTestImports    []string `json:"XTestImports"`
	Match           []string `json:"Match"`
	Module          *struct {
		Path      string `json:"Path"`
		Version   string `json:"Version"`
		GoVersion string `json:"GoVersion"`
		Dir       string `json:"Dir"`
		Main      bool   `json:"Main"`
	} `json:"Module"`
	Error *struct {
		Err string `json:"Err"`
	} `json:"Error"`
	// ImportMap maps source imports to test variants such as "foo [foo.test]".
	ImportMap map[string]string `json:"ImportMap"`

	testOnly bool
}

func resolvePackageMetadata(
	patterns []string,
	dir string,
) ([]*packageMeta, map[string]*packageMeta, error) {
	if len(patterns) == 0 {
		patterns = []string{allPackagesPattern}
	}

	// Without go.mod there is no Go to load; scripts are still linted.
	root, err := findSourceRoot(dir)
	if err != nil || !fileExists(filepath.Join(root, goModFilename)) {
		return nil, nil, err
	}

	// go list fails on a folder outside the main module, such as a
	// TypeScript project fenced off with its own go.mod, so a scan of only
	// scripts never reaches it.
	patterns = slices.DeleteFunc(slices.Clone(patterns), func(pattern string) bool {
		return !patternHasGoFiles(pattern, dir)
	})
	if len(patterns) == 0 {
		return nil, nil, nil
	}

	if err := requireReadableExportData(dir); err != nil {
		return nil, nil, err
	}

	metas, err := goList(patterns, dir)
	if err != nil {
		return nil, nil, err
	}

	if len(metas) == 0 {
		return nil, nil, errors.New("no packages matched")
	}

	byImportPath := make(map[string]*packageMeta, len(metas))

	for _, meta := range metas {
		byImportPath[meta.ImportPath] = meta
	}

	targets := matchedPackageTargets(metas, byImportPath)
	if len(targets) == 0 {
		return nil, nil, errors.New("no matched packages were returned by go list")
	}

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].targetImportPath() < targets[j].targetImportPath()
	})

	absoluteDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}

	classifyTestOnlyPackages(targets, byImportPath, patterns, absoluteDir)

	return targets, byImportPath, nil
}

// patternsAtTheirRepository moves a scan of directories outside the repository
// or module of dir to the root they share, so it runs, and uses that
// repository's shared cache, as it would there. A dir in neither can hold them.
func patternsAtTheirRepository(patterns []string, dir string) ([]string, string, error) {
	root, moved := "", make([]string, len(patterns))

	for index, pattern := range patterns {
		folder, tree := strings.CutSuffix(pattern, "/...")
		if !filepath.IsAbs(folder) && !strings.HasPrefix(folder, ".") {
			return patterns, dir, nil
		}

		if !filepath.IsAbs(folder) {
			folder = filepath.Join(dir, folder)
		}

		target, relative, err := folderInSourceRoot(folder)
		if err != nil || scannedFrom(dir, folder, target) {
			return patterns, dir, err
		}

		if index > 0 && target != root {
			return nil, "", errors.New("scan one repository at a time")
		}

		root, moved[index] = target, "./"+relative
		if tree {
			moved[index] = strings.TrimSuffix(moved[index], "/.") + "/..."
		}
	}

	if len(patterns) == 0 {
		return patterns, dir, nil
	}

	return moved, root, nil
}

// scannedFrom reports that a scan at dir covers folder, whose source root is
// target. A repository or module covers the modules nested in it too.
func scannedFrom(dir, folder, target string) bool {
	home, err := findSourceRoot(dir)

	return err != nil || home == target || isWithin(home, folder) &&
		(fileExists(filepath.Join(home, goModFilename)) || fileExists(filepath.Join(home, ".git")))
}

func folderInSourceRoot(folder string) (string, string, error) {
	folder, err := filepath.Abs(folder)
	if err != nil {
		return "", "", err
	}

	root, err := findSourceRoot(folder)
	if err != nil {
		return "", "", err
	}

	relative, err := filepath.Rel(root, folder)

	return root, filepath.ToSlash(relative), err
}

func isWithin(root, path string) bool {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false
	}

	relative, err := filepath.Rel(root, absolute)

	return err == nil && filepath.IsLocal(relative)
}

// patternHasGoFiles reports whether a directory pattern such as ./web/...
// holds a Go file of the main module. Import-path patterns are kept.
func patternHasGoFiles(pattern, dir string) bool {
	root, recursive := strings.CutSuffix(pattern, "/...")
	if root == "." || !filepath.IsAbs(root) && !strings.HasPrefix(root, ".") {
		return true
	}

	if !filepath.IsAbs(root) {
		root = filepath.Join(dir, root)
	}

	// A go.mod below the module root starts another module, which go list
	// leaves out.
	if root != filepath.Clean(dir) && fileExists(filepath.Join(root, "go.mod")) {
		return false
	}

	return dirHasGoFiles(root, recursive)
}

func dirHasGoFiles(root string, recursive bool) bool {
	found := false

	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || found:
			return filepath.SkipAll
		case !entry.IsDir():
			found = strings.HasSuffix(path, ".go")
		case path != root && (!recursive || strings.HasPrefix(entry.Name(), ".") ||
			entry.Name() == "node_modules" || fileExists(filepath.Join(path, "go.mod"))):
			return filepath.SkipDir
		}

		return nil
	})

	return found
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// requireReadableExportData rejects toolchains whose export data this binary's
// go/importer cannot decode; it panics on a newer format instead of returning an error.
func requireReadableExportData(dir string) error {
	cmd := exec.Command("go", "env", "GOVERSION")
	cmd.Dir = dir

	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read Go toolchain version: %w", err)
	}

	// Devel builds have no comparable release; let go/importer decide.
	toolchain := strings.TrimSpace(string(output))
	built := version.Lang(runtime.Version())

	if built != "" && version.Compare(version.Lang(toolchain), built) > 0 {
		return fmt.Errorf(
			"binary built with %s cannot read %s export data; "+
				"reinstall slopelint with %s",
			runtime.Version(),
			toolchain,
			toolchain,
		)
	}

	return nil
}

func goList(patterns []string, dir string) ([]*packageMeta, error) {
	args := append(
		[]string{
			"list",
			"-buildvcs=false",
			"-deps",
			"-test",
			"-export",
			"-compiled",
			"-json=Dir,Standard,ImportPath,Name,ForTest,Export,BuildID,GoFiles,CgoFiles,CompiledGoFiles,Imports,TestImports,XTestImports,ImportMap,Match,Module,Error",
		},
		patterns...,
	)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open go list output: %w", err)
	}

	var stderr strings.Builder

	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start go %v: %w", args, err)
	}

	dec := json.NewDecoder(stdout)
	metas := make([]*packageMeta, 0)

	for {
		var meta packageMeta
		if err := dec.Decode(&meta); err != nil {
			if err == io.EOF {
				break
			}

			_ = cmd.Process.Kill()
			_ = cmd.Wait()

			return nil, fmt.Errorf("decode go list output: %w", err)
		}

		if meta.Error != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()

			return nil, fmt.Errorf(
				"go list reported an error for %s: %s",
				meta.ImportPath,
				meta.Error.Err,
			)
		}

		metas = append(metas, &meta)
	}

	if err := cmd.Wait(); err != nil {
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("go %v failed: %w\n%s", args, err, stderr.String())
		}

		return nil, fmt.Errorf("go %v failed: %w", args, err)
	}

	return metas, nil
}

func matchedPackageTargets(
	metas []*packageMeta,
	byImportPath map[string]*packageMeta,
) []*packageMeta {
	targetsByImportPath := make(map[string]*packageMeta)

	for _, meta := range metas {
		targetImportPath := meta.targetImportPath()

		if meta.ForTest == "" {
			// A later in-package test variant replaces this base: it adds test files.
			if len(meta.Match) > 0 && targetsByImportPath[targetImportPath] == nil {
				targetsByImportPath[targetImportPath] = meta
			}

			continue
		}

		// go list matches only the base package. Its in-package test variant and
		// its external test package are targets; other ForTest entries are
		// dependencies recompiled against the test variant.
		base := byImportPath[meta.ForTest]
		if base == nil || len(base.Match) == 0 ||
			targetImportPath != meta.ForTest && targetImportPath != meta.ForTest+"_test" {
			continue
		}

		targetsByImportPath[targetImportPath] = meta
	}

	targets := make([]*packageMeta, 0, len(targetsByImportPath))
	for _, target := range targetsByImportPath {
		targets = append(targets, target)
	}

	return targets
}

type packageLoadContext struct {
	byImportPath map[string]*packageMeta
	trimmedDirs  map[string]deadcodecheck.SourceDir
}

func newPackageLoadContext(byImportPath map[string]*packageMeta) *packageLoadContext {
	// A GOFLAGS -trimpath rewrites each package directory in export-data
	// positions. Mirror cmd/go's rule (module@version + import path suffix, else
	// import path) so dead-code checks can read dependency source from disk.
	trimmedDirs := make(map[string]deadcodecheck.SourceDir, len(byImportPath))

	for _, meta := range byImportPath {
		importPath, _, _ := strings.Cut(meta.ImportPath, " ")

		trimmed := importPath
		if module := meta.Module; module != nil && module.Version != "" {
			trimmed = module.Path + "@" + module.Version +
				strings.TrimPrefix(importPath, module.Path)
		}

		source := deadcodecheck.SourceDir{
			Dir:      meta.Dir,
			Standard: meta.Standard,
		}

		trimmedDirs[filepath.FromSlash(trimmed)] = source
		if meta.Standard {
			// The compiler can also record a literal $GOROOT prefix.
			trimmedDirs[filepath.Join("$GOROOT", "src", importPath)] = source
		}
	}

	return &packageLoadContext{byImportPath: byImportPath, trimmedDirs: trimmedDirs}
}

func (loadContext *packageLoadContext) importer(
	fset *token.FileSet,
	importMap map[string]string,
) types.Importer {
	return importer.ForCompiler(fset, runtime.Compiler, func(path string) (io.ReadCloser, error) {
		if variant, ok := importMap[path]; ok {
			path = variant
		}

		dep := loadContext.byImportPath[path]
		if dep == nil {
			return nil, fmt.Errorf("missing package metadata for import %q", path)
		}

		if dep.Export == "" {
			return nil, fmt.Errorf("missing export data for import %q", path)
		}

		return os.Open(dep.Export)
	})
}

func loadPackageTypeDigests(
	paths []string,
	loadContext *packageLoadContext,
) (map[string]string, error) {
	fset := token.NewFileSet()
	sharedImporter := loadContext.importer(fset, nil)
	digests := make(map[string]string, len(paths))

	// One importer reuses the transitive export graph when several changed build
	// IDs need fresh public API digests. A test variant such as "foo [foo.test]"
	// declares package path "foo" in its export data, so it needs its own
	// importer to stay apart from the base package "foo".
	for _, path := range paths {
		exportImporter := sharedImporter
		if strings.Contains(path, " ") {
			exportImporter = loadContext.importer(fset, nil)
		}

		imported, err := exportImporter.Import(path)
		if err != nil {
			return nil, fmt.Errorf("import %s for cache fingerprint: %w", path, err)
		}

		digests[path] = analysisCacheTypeDigest(imported)
	}

	return digests, nil
}

func runPackageJobs(count int, work func(int) error) error {
	if count == 0 {
		return nil
	}

	errs := make([]error, count)
	jobs := make(chan int)

	var wg sync.WaitGroup
	for range loadWorkerCount(count) {
		wg.Go(func() {
			for index := range jobs {
				errs[index] = work(index)
			}
		})
	}

	for index := range count {
		jobs <- index
	}

	close(jobs)
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

func loadWorkerCount(targetCount int) int {
	if targetCount <= 1 {
		return 1
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		return 1
	}

	if workers > targetCount {
		return targetCount
	}

	return workers
}

func loadOne(meta *packageMeta, loadContext *packageLoadContext) (*LoadedPackage, error) {
	compiledFiles, err := packageCompiledFiles(meta)
	if err != nil {
		return nil, err
	}

	repoFiles, err := packageRepoFiles(meta)
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()

	files := make([]*ast.File, 0, len(compiledFiles))
	for _, filename := range compiledFiles {
		file, err := parser.ParseFile(
			fset,
			filename,
			nil,
			parser.ParseComments|parser.SkipObjectResolution,
		)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}

		files = append(files, file)
	}

	info := &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		Instances:    make(map[*ast.Ident]types.Instance),
		FileVersions: make(map[*ast.File]string),
	}

	conf := types.Config{
		GoVersion: meta.languageVersion(),
		Importer:  loadContext.importer(fset, meta.ImportMap),
		Error: func(err error) {
			// The type checker will keep going, and Check will return a summarized error.
		},
	}

	importPath := meta.targetImportPath()

	typesPkg, err := conf.Check(importPath, fset, files, info)
	if err != nil {
		return nil, fmt.Errorf("type-check %s: %w", importPath, err)
	}

	return &LoadedPackage{
		ImportPath:    importPath,
		Name:          meta.Name,
		Dir:           meta.Dir,
		repoFiles:     repoFiles,
		testOnly:      meta.testOnly,
		importMap:     meta.ImportMap,
		trimmedDirs:   loadContext.trimmedDirs,
		FSet:          fset,
		Files:         packageAnalysisFiles(files, fset, meta.Dir),
		compiledFiles: files,
		TypesPkg:      typesPkg,
		TypesInfo:     info,
	}, nil
}

func packageAnalysisFiles(
	files []*ast.File,
	fset *token.FileSet,
	packageDir string,
) []*ast.File {
	kept := make([]*ast.File, 0, len(files))

	for _, file := range files {
		if file == nil {
			continue
		}

		if !ast.IsGenerated(file) {
			kept = append(kept, file)
			continue
		}

		filename := fset.PositionFor(file.Package, true).Filename

		relative, err := filepath.Rel(packageDir, filename)
		if err == nil && relative != ".." &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			kept = append(kept, file)
		}
	}

	return kept
}

func packageCompiledFiles(meta *packageMeta) ([]string, error) {
	filesOnDisk := meta.CompiledGoFiles
	if len(filesOnDisk) == 0 {
		filesOnDisk = meta.GoFiles
	}

	return resolvePackageFiles(meta, filesOnDisk)
}

func packageRepoFiles(meta *packageMeta) ([]string, error) {
	// CGo compiler files live in the build cache. Original GoFiles plus CgoFiles
	// are the stable source set for cache keys and semantic similarity.
	filesOnDisk := append(append([]string(nil), meta.GoFiles...), meta.CgoFiles...)
	if len(filesOnDisk) == 0 {
		filesOnDisk = meta.CompiledGoFiles
	}

	return resolvePackageFiles(meta, filesOnDisk)
}

func resolvePackageFiles(meta *packageMeta, filesOnDisk []string) ([]string, error) {
	if len(filesOnDisk) == 0 {
		return nil, fmt.Errorf("package %s has no Go files to analyze", meta.ImportPath)
	}

	files := make([]string, len(filesOnDisk))
	for index, name := range filesOnDisk {
		if filepath.IsAbs(name) {
			files[index] = name
			continue
		}

		files[index] = filepath.Join(meta.Dir, name)
	}

	return files, nil
}

// A change of language version can change the meaning of unchanged
// source, including the variables a range loop captures.
func (meta *packageMeta) languageVersion() string {
	if meta == nil || meta.Module == nil || meta.Module.GoVersion == "" {
		return ""
	}

	return "go" + meta.Module.GoVersion
}

// targetImportPath drops the " [foo.test]" variant suffix. The in-package
// test variant lints as "foo" and the external package as "foo_test".
func (meta *packageMeta) targetImportPath() string {
	path, _, _ := strings.Cut(meta.ImportPath, " ")

	return path
}

const (
	wideDirectoryRule        = "wide_directory"
	wideDirectoryLimit       = 25
	generatedHeaderReadLimit = 4096
)

// checkWideDirectories reports directories holding more than
// wideDirectoryLimit production source files directly. Subdirectories do not
// count: grouping files into them is the fix.
func checkWideDirectories(scan repoScan, dir string) ([]Issue, error) {
	root, err := findSourceRoot(dir)
	if err != nil {
		if absDir, absErr := filepath.Abs(dir); absErr == nil {
			root = absDir
		} else {
			root = filepath.Clean(dir)
		}
	}

	filesByDir := make(map[string][]string)

	for _, file := range collectProductionPaths(scan) {
		if rel, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(rel) {
			filesByDir[filepath.Dir(file)] = append(filesByDir[filepath.Dir(file)], file)
		}
	}

	var issues []Issue

	for _, dirPath := range slices.Sorted(maps.Keys(filesByDir)) {
		files := filesByDir[dirPath]
		if len(files) <= wideDirectoryLimit {
			continue
		}

		display, err := relativeSlashPath(root, dirPath)
		if err != nil {
			return nil, err
		}

		if display == "." || display == "" {
			display = "./"
		}

		issues = append(issues, Issue{
			Kind: wideDirectoryRule,
			Message: fmt.Sprintf(
				"directory %q has %d production files (limit %d)",
				display,
				len(files),
				wideDirectoryLimit,
			),
			position: token.Position{
				Filename: pickDirectoryAnchor(dirPath, files),
				Line:     1,
				Column:   1,
			},
		})
	}

	return issues, nil
}

func collectProductionPaths(scan repoScan) []string {
	seen := make(map[string]struct{})

	add := func(path string) {
		clean := filepath.Clean(path)
		if _, ok := seen[clean]; ok || fileIsGeneratedHeader(clean) {
			return
		}

		seen[clean] = struct{}{}
	}

	for _, target := range scan.targets {
		if target.testOnly {
			continue
		}

		for _, name := range slices.Concat(target.GoFiles, target.CgoFiles) {
			if strings.HasSuffix(name, "_test.go") || strings.Contains(name, "test_support") {
				continue
			}

			add(filepath.Join(target.Dir, name))
		}
	}

	for _, script := range scan.scripts {
		if outline.TestFile(script) {
			continue
		}

		add(script)
	}

	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}

	slices.Sort(paths)

	return paths
}

func fileIsGeneratedHeader(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}

	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, generatedHeaderReadLimit))
	if err != nil {
		return false
	}

	return outline.Generated(data)
}

func pickDirectoryAnchor(dirPath string, direct []string) string {
	byBase := make(map[string]string, len(direct))
	for _, candidate := range direct {
		byBase[filepath.Base(candidate)] = candidate
	}

	preferred := []string{
		"doc.go",
		"package.go",
		filepath.Base(dirPath) + ".go",
		"index.ts",
		"index.tsx",
		"__init__.py",
	}
	for _, want := range preferred {
		if candidate, ok := byBase[want]; ok {
			return candidate
		}
	}

	return direct[0]
}
