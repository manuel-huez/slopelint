package lint

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	deadcodecheck "github.com/manuel-huez/slopelint/internal/lint/deadcode"
	flowcheck "github.com/manuel-huez/slopelint/internal/lint/flow"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
	structurecheck "github.com/manuel-huez/slopelint/internal/lint/structure"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

const (
	allPackagesPattern = "./..."
	boolFalseText      = "false"
	zeroIntText        = "0"
	offText            = "off"
	mainPkgName        = "main"
	unknownPos         = "unknown position"
	defaultMaxStates   = 32
)

// Options controls linter behavior.
type Options struct {
	MaxStates       int
	CacheEnabled    bool
	cacheDir        string
	cacheBuildID    string
	shared          *sharedCache
	CacheHitHook    func(string)
	ClosedWorld     bool
	BranchReport    *observe.Report
	repoDeadCode    bool
	deferRepoChecks bool
}

// linter runs every check for one package: path analysis plus the smells,
// structure and dead-code sub-packages. run fills exports, which cache and
// fact export read afterwards.
type linter struct {
	pkg             *LoadedPackage
	flow            flowcheck.Package
	index           packageIndex
	maxStates       int
	sink            *issueSink
	exports         []flowcheck.Export
	external        func(*types.Func) (flowcheck.CallSummary, bool)
	repoDeadCode    bool
	deferRepoChecks bool
}

func newLinter(pkg *LoadedPackage, opts Options) *linter {
	if opts.MaxStates <= 0 {
		opts.MaxStates = defaultMaxStates
	}

	var (
		callers observe.Callers
		arms    observe.FixedArms
	)

	if opts.repoDeadCode && !pkg.testOnly {
		callers = make(observe.Callers)
		arms = make(observe.FixedArms)
	}

	return &linter{
		pkg: pkg,
		flow: flowcheck.Package{
			Files:     pkg.Files,
			TestOnly:  pkg.testOnly,
			Callers:   callers,
			Arms:      arms,
			FSet:      pkg.FSet,
			TypesPkg:  pkg.TypesPkg,
			TypesInfo: pkg.TypesInfo,
		},
		index:           newPackageIndex(pkg),
		maxStates:       opts.MaxStates,
		sink:            newIssueSink(pkg.FSet),
		repoDeadCode:    opts.repoDeadCode,
		deferRepoChecks: opts.deferRepoChecks,
	}
}

// run analyzes the package. external returns summaries of functions from
// other packages.
func (l *linter) run(external func(*types.Func) (flowcheck.CallSummary, bool)) {
	l.external = external

	structure := structurecheck.New(&structurecheck.Package{
		Files:     l.pkg.Files,
		FSet:      l.pkg.FSet,
		TypesPkg:  l.pkg.TypesPkg,
		TypesInfo: l.pkg.TypesInfo,
	})

	l.exports = flowcheck.Run(&l.flow, flowcheck.Options{
		MaxStates:   l.maxStates,
		DeferChecks: l.deferRepoChecks,
		External:    external,
		Report:      l.sink.report,
		OnFunc: func(fnType *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
			for _, finding := range structure.ScanFunctionBody(fnType, recv, body) {
				l.sink.report(finding.Pos, finding.Kind, finding.Message)
			}
		},
	})

	l.scanPackageChecks()
}

func (l *linter) issues() []Issue {
	return l.sink.list()
}

func (l *linter) sortedIssues() []Issue {
	issues := l.sink.list()
	sortIssues(issues)

	return issues
}

func (l *linter) forEachExport(fn func(flowcheck.Export)) {
	for _, export := range l.exports {
		fn(export)
	}
}

// LoadedPackage contains all information the linter needs for one checked package.
type LoadedPackage struct {
	ImportPath string
	Name       string
	Dir        string
	FSet       *token.FileSet
	Files      []*ast.File
	TypesPkg   *types.Package
	TypesInfo  *types.Info
	// compiledFiles holds every type-checked file, including cgo output that
	// Files leaves out. SSA needs all of them.
	compiledFiles []*ast.File
	repoFiles     []string
	testOnly      bool
	// importMap maps source imports to the go list test variants they load.
	importMap map[string]string
	// trimmedDirs maps -trimpath export-data directories to package dirs.
	trimmedDirs map[string]deadcodecheck.SourceDir
}

func repoDeadCodeIssues(
	linters []*linter,
	program *ssa.Program,
	report *observe.Report,
) ([]Issue, deadcodecheck.Deletions) {
	pkgs := make([]*deadcodecheck.Package, len(linters))
	for i, l := range linters {
		pkgs[i] = l.deadCodePackage()
	}

	findings, simulate := deadcodecheck.Repo(pkgs, program, report)
	issues := make([]Issue, 0, len(findings))

	for _, finding := range findings {
		issues = append(issues, Issue{
			Pos:     finding.Pos,
			Kind:    finding.Kind,
			Message: finding.Message,
			fset:    finding.FSet,
			guard:   finding.Guard,
		})
	}

	return issues, simulate
}

func simulateChanges(
	issues []Issue,
	results map[string]repoPackageLintResult,
	simulate deadcodecheck.Deletions,
	report *observe.Report,
	plans smellcheck.Consolidations,
) []Issue {
	merges := make([]deadcodecheck.Merge, len(plans.Plans))
	if simulate != nil {
		for i, plan := range plans.Plans {
			merges[i] = deadcodecheck.Merge{Keep: plan.Keep, Drop: plan.Drop}
		}

		issues = combineBranchProofs(issues, results, simulate(merges))
	}

	reportConsolidations(issues, report, plans, merges)

	return issues
}

type consolidationKey struct {
	position, kind string
}

func consolidationIssues(issues []Issue) map[consolidationKey]int {
	byPosition := make(map[consolidationKey]int)

	for i, issue := range issues {
		switch issue.Kind {
		case "behavior_clone", "parametric_clone", smellcheck.SiblingClone:
			byPosition[consolidationKey{issuePosition(issue).String(), issue.Kind}] = i
		}
	}

	return byPosition
}

func keyForConsolidation(p observe.Consolidation) consolidationKey {
	return consolidationKey{p.Groups[0].Siblings[0].Position, p.Kind}
}

func reportConsolidations(
	issues []Issue,
	report *observe.Report,
	plans smellcheck.Consolidations,
	redirects []deadcodecheck.Merge,
) {
	if report != nil {
		report.Comparisons = plans.Comparisons
	}

	byPosition := consolidationIssues(issues)

	for i, plan := range plans.Plans {
		proposal := plan.Proposal

		j, ok := byPosition[keyForConsolidation(proposal)]
		if !ok {
			continue
		}

		if impact := redirects[i].Impact; impact != nil {
			proposal.Impact = impact
			proposal.AddedLines = 0
			proposal.MatchedLines = impact.Statements.Lines
			proposal.NetLines = impact.Lines
			issues[j].Message += impact.Message()
		}

		if proposal.NetLines > 0 &&
			(proposal.Impact == nil || proposal.NetLines == proposal.MatchedLines) {
			issues[j].Message = strings.TrimSuffix(
				issues[j].Message,
				".",
			) + estimatedSaving(
				proposal.NetLines,
			)
		}

		if report != nil {
			report.Consolidations = append(report.Consolidations, proposal)
		}
	}
}

// Ignore directives apply to both the diagnostic and its ranked proposal.
func finalizeConsolidations(report *observe.Report, issues []Issue) {
	if report == nil || len(report.Consolidations) == 0 {
		return
	}

	visible := consolidationIssues(issues)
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

func estimatedSaving(lines int) string {
	if lines == 1 {
		return ". Estimated saving of 1 line"
	}

	return fmt.Sprintf(". Estimated saving of %d lines", lines)
}

func applyDeletions(issues []Issue, impacts map[token.Position]observe.Removal) {
	if len(impacts) == 0 {
		return
	}

	for i, issue := range issues {
		pos := issue.guard
		// A proven operand uses its own edit site. Its enclosing expression
		// is only for matching a stronger whole-condition diagnostic.
		if issue.Kind == redundantBranchKind || !pos.IsValid() {
			pos = issuePosition(issue)
		}

		if hit, ok := impacts[pos]; ok && hit.Kind == issue.Kind {
			issues[i].Message += hit.Message()
		}
	}
}

// deadCodePackage also passes the compiled files that Files leaves out, such
// as cgo output, as generated code: what they use stays live.
func (l *linter) deadCodePackage() *deadcodecheck.Package {
	generated := make(map[ast.Decl]struct{})
	decls := slices.Clone(l.index.productionDecls)

	for _, file := range l.index.files {
		if ast.IsGenerated(file) {
			for _, decl := range file.Decls {
				generated[decl] = struct{}{}
			}
		}
	}

	for _, file := range l.pkg.compiledFiles {
		if l.pkg.testOnly || slices.Contains(l.pkg.Files, file) ||
			packageFileIsTest(l.pkg.FSet, file) {
			continue
		}

		for _, decl := range file.Decls {
			generated[decl] = struct{}{}
			decls = append(decls, decl)
		}
	}

	return &deadcodecheck.Package{
		Callers:         l.flow.Callers,
		Arms:            l.flow.Arms,
		MaxStates:       l.maxStates,
		Files:           l.index.files,
		ImportPath:      l.pkg.ImportPath,
		Name:            l.pkg.Name,
		FSet:            l.pkg.FSet,
		TypesPkg:        l.pkg.TypesPkg,
		TypesInfo:       l.pkg.TypesInfo,
		ProductionDecls: decls,
		TestDecls:       fileDecls(slices.Concat(l.index.testFiles, l.index.testSupportFiles)),
		ProductionFuncs: l.index.productionFuncs,
		GeneratedDecls:  generated,
		TrimmedDirs:     l.pkg.trimmedDirs,
	}
}

func fileDecls(files []*ast.File) []ast.Decl {
	decls := make([]ast.Decl, 0)
	for _, file := range files {
		decls = append(decls, file.Decls...)
	}

	return decls
}

// scanPackageChecks runs the package-wide smell and dead-code checks after the
// per-function walk, so their findings follow path findings in report order.
func (l *linter) scanPackageChecks() {
	pkg := l.smellsPackage()
	l.addSmellFindings(smellcheck.RunDefault(pkg))

	if !l.deferRepoChecks {
		l.addSmellFindings(smellcheck.RunBehaviorPackage(pkg))
	}

	l.addSmellFindings(smellcheck.RunPackage(pkg))

	if !l.repoDeadCode {
		for _, finding := range deadcodecheck.Private(l.deadCodePackage()) {
			l.sink.report(finding.Pos, finding.Kind, finding.Message)
		}
	}
}

func (l *linter) smellsPackage() *smellcheck.Package {
	return &smellcheck.Package{
		Files:                  l.index.files,
		CompiledFiles:          l.pkg.compiledFiles,
		ProductionFiles:        l.index.productionFiles,
		TestFiles:              l.index.testFiles,
		TestSupportFiles:       l.index.testSupportFiles,
		ProductionDecls:        l.index.productionDecls,
		ProductionFuncs:        l.index.productionFuncs,
		ProductionTypes:        l.index.productionTypes,
		FSet:                   l.pkg.FSet,
		TypesPkg:               l.pkg.TypesPkg,
		TypesInfo:              l.pkg.TypesInfo,
		ImportedParallelParams: l.importedParallelParams,
	}
}

func (l *linter) importedParallelParams(fn *types.Func) []int {
	if l.external == nil {
		return nil
	}

	summary, _ := l.external(fn)

	return summary.ParallelParams
}

func (l *linter) addSmellFindings(findings []smellcheck.Finding) {
	for _, finding := range findings {
		l.sink.report(finding.Pos, finding.Kind, finding.Message)
	}
}

// issueSink collects issues in report order and drops exact repeats.
type issueSink struct {
	fset     *token.FileSet
	issues   []Issue
	reported *astutil.Reported
}

func newIssueSink(fset *token.FileSet) *issueSink {
	return &issueSink{fset: fset, issues: make([]Issue, 0), reported: astutil.NewReported(fset)}
}

func (s *issueSink) list() []Issue {
	return s.issues
}

func (s *issueSink) report(pos token.Pos, kind, msg string) {
	if !s.reported.First(pos, kind, msg) {
		return
	}

	s.issues = append(s.issues, Issue{
		Pos:     pos,
		Kind:    kind,
		Message: msg,
		fset:    s.fset,
	})
}

// Issue is one linter finding.
type Issue struct {
	Pos      token.Pos
	Kind     string
	Message  string
	fset     *token.FileSet
	position token.Position
	guard    token.Position // Physical condition referenced from another position.
}

const (
	apiOverkillKind        = "api_overkill"
	constantResultKind     = "constant_result"
	untestedBranchKind     = "untested_branch"
	testOnlyGuardKind      = "test_only_guard"
	unassertedBranchKind   = "unasserted_branch"
	redundantBranchKind    = "redundant_branch"
	redundantConditionKind = "redundant_condition"

	SeverityError   = "error"
	SeverityWarning = "warning"
)

// RuleSeverity controls both output and the standalone exit code.
// Warnings cover intentional usage differences and possible consolidations.
func RuleSeverity(kind string) string {
	switch kind {
	case smellcheck.SiblingClone,
		"test_only_input",
		testOnlyGuardKind,
		"test_only_result",
		"test_only_parameter",
		"masked_test_case":
		return SeverityWarning
	}

	return SeverityError
}

type branchProofs map[token.Position]string

func (proofs branchProofs) record(issues []Issue) {
	for _, issue := range issues {
		switch issue.Kind {
		case "control_flow_merge",
			redundantConditionKind,
			"redundant_guard",
			"redundant_subexpression":
			proofs[issuePosition(issue)] = issue.Kind
		case redundantBranchKind:
			pos := issuePosition(issue)
			if proofs[pos] == "" {
				proofs[pos] = issue.Kind
			}
		}
	}
}

// A test gap points at the statement, but a flow proof can point at the
// condition after an initializer. Match both exact positions before caching
// the diagnostics. Even adjacent guards on the same line are independent.
func combineBranchProofs(
	issues []Issue,
	packages map[string]repoPackageLintResult,
	impacts map[token.Position]observe.Removal,
) []Issue {
	applyDeletions(issues, impacts)

	stronger := make(branchProofs)
	for pos, cut := range impacts {
		stronger[pos] = cut.Kind
	}

	for _, pkg := range packages {
		stronger.record(pkg.issues)
	}

	stronger.record(issues)

	// A rejecting predicate is stronger evidence than observing a test
	// call on a different path. Keep one warning for that exact guard.
	rejected := make(map[token.Position]bool)

	for _, issue := range issues {
		if issue.Kind == testOnlyGuardKind && issue.guard.IsValid() {
			rejected[issue.guard] = true
		}
	}

	return slices.DeleteFunc(issues, func(issue Issue) bool {
		switch issue.Kind {
		case testOnlyGuardKind:
			return !issue.guard.IsValid() && rejected[issuePosition(issue)]
		case untestedBranchKind, unassertedBranchKind, redundantBranchKind:
			return stronger.supersedes(issue)
		}

		return false
	})
}

func (proofs branchProofs) supersedes(issue Issue) bool {
	if whole := proofs[issue.guard]; issue.guard.IsValid() && whole != "" {
		if issue.Kind != redundantBranchKind || whole == redundantConditionKind {
			return true
		}
	}

	kind := proofs[issuePosition(issue)]

	return kind != "" && kind != issue.Kind
}

func sortIssues(issues []Issue) {
	sort.Slice(issues, func(i, j int) bool {
		pi := issuePosition(issues[i])
		pj := issuePosition(issues[j])

		if pi.Filename != pj.Filename {
			return pi.Filename < pj.Filename
		}

		if pi.Line != pj.Line {
			return pi.Line < pj.Line
		}

		if pi.Column != pj.Column {
			return pi.Column < pj.Column
		}

		return issues[i].Message < issues[j].Message
	})
}

// Standalone diagnostics, their cached positions and ignore comments
// refer to the same physical file, including under //line directives.
func issuePosition(issue Issue) token.Position {
	if issue.fset != nil {
		return issue.fset.PositionFor(issue.Pos, false)
	}

	return issue.position
}

// FormatIssuePosition returns a stable source position for an issue.
func FormatIssuePosition(issue Issue) string {
	position := issuePosition(issue)
	if !position.IsValid() {
		return unknownPos
	}

	return position.String()
}

type packageIndex struct {
	files            []*ast.File
	productionFiles  []*ast.File
	testFiles        []*ast.File
	testSupportFiles []*ast.File
	productionDecls  []ast.Decl
	productionFuncs  []*ast.FuncDecl
	productionTypes  []*ast.TypeSpec
}

func newPackageIndex(pkg *LoadedPackage) packageIndex {
	if pkg == nil {
		return packageIndex{}
	}

	index := packageIndex{
		files:           make([]*ast.File, 0, len(pkg.Files)),
		productionFiles: make([]*ast.File, 0, len(pkg.Files)),
		testFiles:       make([]*ast.File, 0),
	}

	for _, file := range pkg.Files {
		if file == nil {
			continue
		}

		index.files = append(index.files, file)
		if packageFileIsTest(pkg.FSet, file) {
			index.testFiles = append(index.testFiles, file)
			continue
		}

		if pkg.testOnly {
			index.testSupportFiles = append(index.testSupportFiles, file)
			continue
		}

		index.productionFiles = append(index.productionFiles, file)
		for _, decl := range file.Decls {
			index.productionDecls = append(index.productionDecls, decl)

			switch decl := decl.(type) {
			case *ast.FuncDecl:
				index.productionFuncs = append(index.productionFuncs, decl)
			case *ast.GenDecl:
				if decl.Tok == token.TYPE {
					for _, spec := range decl.Specs {
						typeSpec, ok := spec.(*ast.TypeSpec)
						if ok {
							index.productionTypes = append(index.productionTypes, typeSpec)
						}
					}
				}
			}
		}
	}

	return index
}

func classifyTestOnlyPackages(
	targets []*packageMeta,
	byImportPath map[string]*packageMeta,
	patterns []string,
	absoluteDir string,
) {
	// Reverse imports are complete only for a module-root ./... scan. Public
	// packages remain production because consumers can exist outside this module.
	if !slices.Contains(patterns, allPackagesPattern) {
		return
	}

	bases := moduleRootPackages(targets, byImportPath, absoluteDir)

	var testRoots []string

	for _, base := range bases {
		for _, path := range slices.Concat(base.TestImports, base.XTestImports) {
			// A package's own external tests do not make its API test support.
			if path != base.ImportPath {
				testRoots = append(testRoots, path)
			}
		}
	}

	testReachable := packageImportClosure(bases, testRoots)

	var productionRoots []string

	for path, base := range bases {
		if base.isProductionRoot(testReachable[path]) {
			productionRoots = append(productionRoots, path)
		}
	}

	productionReachable := packageImportClosure(bases, productionRoots)

	for _, target := range targets {
		path := target.targetImportPath()
		target.testOnly = bases[path] != nil && !productionReachable[path]
	}
}

func (base *packageMeta) isProductionRoot(usedInTests bool) bool {
	// Test-only files can declare package main without an executable.
	if len(base.GoFiles)+len(base.CgoFiles) == 0 {
		return false
	}

	if !usedInTests || base.Name == mainPkgName {
		return true
	}

	relative, withinModule := strings.CutPrefix(base.ImportPath, base.Module.Path+"/")

	return !withinModule || !strings.Contains("/"+relative+"/", "/internal/")
}

func moduleRootPackages(
	targets []*packageMeta,
	byImportPath map[string]*packageMeta,
	absoluteDir string,
) map[string]*packageMeta {
	bases := make(map[string]*packageMeta)

	for _, target := range targets {
		base := byImportPath[target.targetImportPath()]
		if base == nil || base.Module == nil || !base.Module.Main ||
			filepath.Clean(base.Module.Dir) != absoluteDir {
			continue
		}

		bases[base.ImportPath] = base
	}

	return bases
}

func packageImportClosure(packages map[string]*packageMeta, roots []string) map[string]bool {
	reachable := make(map[string]bool)

	for len(roots) > 0 {
		path := roots[len(roots)-1]
		roots = roots[:len(roots)-1]

		pkg := packages[path]
		if pkg == nil || reachable[path] {
			continue
		}

		reachable[path] = true

		roots = append(roots, pkg.Imports...)
	}

	return reachable
}

func packageFileIsTest(fset *token.FileSet, file *ast.File) bool {
	if file == nil {
		return false
	}

	posFile := fset.File(file.Pos())
	if posFile == nil {
		return false
	}

	return strings.HasSuffix(posFile.Name(), "_test.go")
}

type guardContractFact struct {
	Param    int
	Recv     bool
	Variadic bool
	Path     []string
	Kind     int
	Text     string
	WantEq   bool
}

type resultSummaryFact struct {
	Index      int
	WhenTrue   []guardContractFact
	WhenFalse  []guardContractFact
	WhenNil    []guardContractFact
	WhenNonNil []guardContractFact
}

type callSummaryFact struct {
	Always         []guardContractFact
	Results        []resultSummaryFact
	ParallelParams []int
}

func (*callSummaryFact) AFact() {}

func AnalysisFactTypes() []analysis.Fact {
	return []analysis.Fact{new(callSummaryFact)}
}

func RunAnalysis(pass *analysis.Pass, opts Options) ([]Issue, error) {
	pkg := &LoadedPackage{
		ImportPath:    pass.Pkg.Path(),
		Name:          pass.Pkg.Name(),
		Dir:           analysisPackageDir(pass),
		FSet:          pass.Fset,
		Files:         pass.Files,
		TypesPkg:      pass.Pkg,
		TypesInfo:     pass.TypesInfo,
		compiledFiles: pass.Files,
	}

	cache, err := analysisCacheForSourceRoot(pkg.Dir, opts, "", func() (string, error) {
		return analysisCacheKey(pass, pkg, opts)
	})
	if err == nil {
		if entry, ok := cache.load(); ok {
			if issues, ok := replayAnalysisCache(pass, pkg, entry, opts.CacheHitHook); ok {
				sortIssues(issues)
				issues, _ = splitCodeReviewCandidates(issues)

				return analysisIgnores(pass).filter(issues), nil
			}
		}
	} else if !errors.Is(err, errAnalysisCacheDisabled) {
		cache = nil
	}

	l := newLinter(pkg, opts)
	l.run(func(obj *types.Func) (flowcheck.CallSummary, bool) {
		fact := new(callSummaryFact)
		if !pass.ImportObjectFact(obj.Origin(), fact) {
			return flowcheck.CallSummary{}, false
		}

		return callSummaryFromFact(fact), true
	})

	l.forEachExport(func(export flowcheck.Export) {
		pass.ExportObjectFact(export.Obj.Origin(), callSummaryFactFromSummary(export.Summary))
	})

	allIssues := l.sortedIssues()

	if cache != nil {
		// Cache persistence is best-effort; analysis results remain valid without it.
		entry, err := withAnalysisCacheIssues(
			analysisCacheEntry{Exports: cachedExportsForLinter(l)},
			allIssues,
			cache.sourceRoot,
			issuePosition,
		)
		if err == nil {
			_ = writeAnalysisCacheEntry(cache.shared, cache.path, entry)
		}

		maybePruneCaches(opts.cacheDir)
	}

	// Vettool mode has no code review, so dropped-error candidates never report.
	issues, _ := splitCodeReviewCandidates(allIssues)

	return analysisIgnores(pass).filter(issues), nil
}

// analysisIgnores reads the package's directives. One package is never the
// whole scan, so unused directives are not reported here.
func analysisIgnores(pass *analysis.Pass) *ignoreSet {
	files := make([]string, len(pass.Files))
	for index, file := range pass.Files {
		files[index] = pass.Fset.File(file.Pos()).Name()
	}

	return loadIgnores(files)
}

func callSummaryFactFromSummary(summary flowcheck.CallSummary) *callSummaryFact {
	fact := &callSummaryFact{
		Always:         contractsToFacts(summary.Always),
		ParallelParams: summary.ParallelParams,
	}

	for _, index := range flowcheck.SortedSummaryResultIndices(summary.Results) {
		result := summary.Results[index]
		fact.Results = append(fact.Results, resultSummaryFact{
			Index:      index,
			WhenTrue:   contractsToFacts(result.WhenTrue),
			WhenFalse:  contractsToFacts(result.WhenFalse),
			WhenNil:    contractsToFacts(result.WhenNil),
			WhenNonNil: contractsToFacts(result.WhenNonNil),
		})
	}

	return fact
}

func callSummaryFromFact(fact *callSummaryFact) flowcheck.CallSummary {
	summary := flowcheck.CallSummary{
		Always:         contractsFromFacts(fact.Always),
		ParallelParams: fact.ParallelParams,
	}

	for _, result := range fact.Results {
		if summary.Results == nil {
			summary.Results = make(map[int]flowcheck.ResultSummary, len(fact.Results))
		}

		summary.Results[result.Index] = flowcheck.NormalizeResultSummary(flowcheck.ResultSummary{
			WhenTrue:   contractsFromFacts(result.WhenTrue),
			WhenFalse:  contractsFromFacts(result.WhenFalse),
			WhenNil:    contractsFromFacts(result.WhenNil),
			WhenNonNil: contractsFromFacts(result.WhenNonNil),
		})
	}

	return flowcheck.NormalizeCallSummary(summary)
}

func contractsToFacts(contracts []flowcheck.GuardContract) []guardContractFact {
	if len(contracts) == 0 {
		return nil
	}

	out := make([]guardContractFact, 0, len(contracts))
	for _, contract := range contracts {
		out = append(out, guardContractFact{
			Param:    contract.Target.Param,
			Recv:     contract.Target.Recv,
			Variadic: contract.Target.Variadic,
			Path:     append([]string(nil), contract.Target.Path...),
			Kind:     int(contract.Value.Kind),
			Text:     contract.Value.Text,
			WantEq:   contract.WantEq,
		})
	}

	return out
}

func contractsFromFacts(contracts []guardContractFact) []flowcheck.GuardContract {
	if len(contracts) == 0 {
		return nil
	}

	out := make([]flowcheck.GuardContract, 0, len(contracts))
	for _, contract := range contracts {
		out = append(out, flowcheck.GuardContract{
			Target: flowcheck.ContractTarget{
				Param:    contract.Param,
				Recv:     contract.Recv,
				Variadic: contract.Variadic,
				Path:     append([]string(nil), contract.Path...),
			},
			Value: flowcheck.Scalar{
				Kind: flowcheck.ScalarKind(contract.Kind),
				Text: contract.Text,
			},
			WantEq: contract.WantEq,
		})
	}

	return flowcheck.NormalizeGuardContracts(out)
}

func analysisPackageDir(pass *analysis.Pass) string {
	for _, file := range pass.Files {
		pos := pass.Fset.Position(file.Package)
		if pos.Filename != "" {
			return filepath.Dir(pos.Filename)
		}
	}

	return ""
}
