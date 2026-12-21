package lint

import (
	"bytes"
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"

	deadcodecheck "github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
)

// Only inspect an external forwarder in the standard library from
// the selected toolchain. Never infer its behavior from its name.
func (load *packageLoadContext) standardSource(path string) *rewrite.Package {
	if load == nil {
		return nil
	}

	meta := load.byImportPath[path]
	if meta == nil || !meta.Standard {
		return nil
	}

	p, err := loadOne(meta, load)
	if err != nil {
		return nil
	}

	return &rewrite.Package{
		FSet:      p.FSet,
		Files:     p.compiledFiles,
		TypesPkg:  p.TypesPkg,
		TypesInfo: p.TypesInfo,
	}
}

// A dependency's init can reassign time.UTC before the first call. The
// typed scan covers lint targets. Check the remaining non-standard sources
// from go list without loading another type graph. Unknown means no proof.
func stableTimeDependencies(load *packageLoadContext, inputs []repoPackageInput) bool {
	if load == nil {
		return false
	}

	typed := map[string]bool{}
	for _, input := range inputs {
		typed[input.importPath] = true
	}

	seen := map[string]bool{}

	for _, dep := range load.byImportPath {
		if dep.Standard || typed[dep.targetImportPath()] || !slices.Contains(dep.Imports, "time") {
			continue
		}

		files, err := packageCompiledFiles(dep)
		if err != nil || len(files) == 0 {
			return false
		}

		for _, file := range files {
			if !seen[file] && !stableDependencyFile(file) {
				return false
			}

			seen[file] = true
		}
	}

	return true
}

func stableDependencyFile(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}

	if !bytes.Contains(data, []byte("UTC")) {
		return true
	}

	parsed, err := parser.ParseFile(token.NewFileSet(), path, data, parser.SkipObjectResolution)

	return err == nil && !smellcheck.ChangesUTC([]*ast.File{parsed}, nil)
}

func (index *editIndex) simulateChanges(
	issues []Issue,
	results map[string]repoPackageLintResult,
	simulate deadcodecheck.Deletions,
	report *observe.Report,
	plans smellcheck.Consolidations,
) []Issue {
	merges := make([]deadcodecheck.Merge, len(plans.Plans))

	if simulate != nil {
		// Visibility, initialization order and the declarations that lose
		// their last call can differ in the two directions.
		const directions = 2

		both := make([]deadcodecheck.Merge, len(merges)*directions)
		for i, plan := range plans.Plans {
			both[i+len(merges)] = deadcodecheck.Merge{Keep: plan.Drop, Drop: plan.Keep}
			both[i] = deadcodecheck.Merge{Keep: plan.Keep, Drop: plan.Drop}
		}

		issues = combineBranchProofs(issues, results, simulate(both))
		index.verifyMerges(plans.Plans, both, merges)
	}

	reportConsolidations(issues, report, plans, merges)

	if report != nil && len(report.Consolidations) > 1 && deadcodecheck.Independent(merges) {
		index.combined(report)
	}

	return issues
}

type consolidationKey struct {
	position, kind string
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

	// Different comparisons can point to the same statement.
	type diagnostic struct {
		consolidationKey
		message string
	}

	byFinding := make(map[diagnostic]int, len(issues))
	for i, issue := range issues {
		key := consolidationKey{issuePosition(issue).String(), issue.Kind}
		byFinding[diagnostic{key, issue.Message}] = i
	}

	for i, plan := range plans.Plans {
		proposal := plan.Proposal

		j, ok := byFinding[diagnostic{keyForConsolidation(proposal), plan.Diagnostic}]
		if !ok {
			continue
		}

		if edit := proposal.Implementation; edit != nil {
			merge := redirects[i]
			if merge.MoveTo != nil {
				action := fmt.Sprintf(
					". Move %s to %s and redirect both sets of callers",
					merge.Keep.Name.Name,
					merge.MoveTo.Pkg().Path(),
				)
				issues[j].Message += action
				proposal.Evidence += action
			}

			if impact := merge.Impact; impact != nil {
				proposal.Impact = impact
				proposal.AddedLines = 0
				proposal.MatchedLines = impact.Statements.Lines
				issues[j].Message += impact.Message()
			}

			proposal.NetLines = edit.BeforeLines - edit.AfterLines
			issues[j].Message = strings.TrimSuffix(
				issues[j].Message,
				".",
			) + ". The type-checked edit " + edit.Reduction()
		} else if proposal.NetLines > 0 {
			issues[j].Message = strings.TrimSuffix(
				issues[j].Message,
				".",
			) + observe.LineEstimate(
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
	if report == nil {
		return
	}

	if len(report.Refactorings)+len(report.Consolidations) == 0 {
		return
	}

	visible := make(map[consolidationKey]bool, len(issues))
	for _, issue := range issues {
		visible[consolidationKey{issuePosition(issue).String(), issue.Kind}] = true
	}

	report.Refactorings = slices.DeleteFunc(report.Refactorings, func(p observe.Refactoring) bool {
		return !visible[consolidationKey{p.Position, p.Kind}]
	})
	slices.SortFunc(report.Refactorings, func(a, b observe.Refactoring) int {
		return cmp.Or(
			cmp.Compare(b.RemovedLines, a.RemovedLines),
			cmp.Compare(a.Position, b.Position),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Action, b.Action),
		)
	})

	report.Consolidations = slices.DeleteFunc(
		report.Consolidations,
		func(p observe.Consolidation) bool {
			ok := visible[keyForConsolidation(p)]
			if !ok && p.Implementation != nil {
				report.Combined = nil
			}

			return !ok
		},
	)

	slices.SortStableFunc(report.Consolidations, observe.Consolidation.Compare)
}
