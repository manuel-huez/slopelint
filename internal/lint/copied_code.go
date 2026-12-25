package lint

import (
	"fmt"
	"hash/maphash"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const (
	copiedFunctionKind          = "copied_function"
	copiedFunctionMinimumTokens = 25
	copiedBlockKind             = "copied_block"
	copiedBlockMinimumTokens    = 60
	copiedBlockMinimumLines     = 5
)

// checkCopiedFunctions reports functions that are equal except for their
// names, where semantic_duplicate does not compare them: it skips short
// functions and distant directories. Short methods are left out, since
// sharing one between types takes a trait or a base class.
func checkCopiedFunctions(
	files []string,
	outlines map[string]outline.File,
	root string,
) ([]Issue, error) {
	groups, err := groupEqualFunctions(files, outlines, root)
	if err != nil {
		return nil, err
	}

	var issues []Issue

	for _, group := range groups {
		first, others := group[0], make([]string, 0, len(group)-1)
		distant := false

		for _, block := range group[1:] {
			distant = distant ||
				similarityLocalityTier(first, block) > similarityMaximumLocalityTier
			others = append(
				others,
				fmt.Sprintf("%s at %s:%d", block.Symbol, block.RelativePath, block.Position.Line),
			)
		}

		tokens := len(normalizedSimilarityTokens(first.Content))
		if len(others) == 0 || tokens < copiedFunctionMinimumTokens ||
			tokens >= similarityMinimumTokens && !distant {
			continue
		}

		issues = append(issues, Issue{
			Kind: copiedFunctionKind,
			Message: fmt.Sprintf(
				"%s has the same code as %s",
				first.Symbol,
				strings.Join(others, ", "),
			),
			position: first.Position,
		})
	}

	return issues, nil
}

// groupEqualFunctions groups the functions of one language whose source is
// equal without the declared name, in file order.
func groupEqualFunctions(
	files []string,
	outlines map[string]outline.File,
	root string,
) ([][]*similarityBlock, error) {
	type source struct {
		language outline.Language
		content  string
	}

	var groups [][]*similarityBlock

	groupOf := make(map[source]int)

	for _, file := range files {
		if outlines[file].Generated {
			continue
		}

		relative, err := relativeSlashPath(root, file)
		if err != nil {
			return nil, err
		}

		for _, block := range outlines[file].Blocks {
			content := withoutDeclaredName(block)
			if block.Name == "" ||
				block.Method &&
					len(normalizedSimilarityTokens(content)) < copiedBlockMinimumTokens {
				continue
			}

			key := source{outline.LanguageFor(file), withoutWrapping(content)}

			group, ok := groupOf[key]
			if !ok {
				group = len(groups)
				groupOf[key] = group

				groups = append(groups, nil)
			}

			groups[group] = append(groups[group], &similarityBlock{
				Symbol:       block.Name,
				Content:      content,
				RelativePath: relative,
				PackageDir:   path.Dir(relative),
				Position:     scriptPosition(file, block.Pos),
			})
		}
	}

	return groups, nil
}

var (
	afterOpening  = regexp.MustCompile(`([(\[{,])\s+`)
	beforeClosing = regexp.MustCompile(`,?\s*([)\]}])`)
)

// withoutWrapping undoes how a formatter breaks a list over lines.
func withoutWrapping(content string) string {
	return beforeClosing.ReplaceAllString(afterOpening.ReplaceAllString(content, "$1"), "$1")
}

// withoutDeclaredName keeps later uses of the name: add may call set.add
// where remove calls set.remove.
func withoutDeclaredName(block outline.Block) string {
	at := regexp.MustCompile(`\b` + regexp.QuoteMeta(block.Name) + `\b`).
		FindStringIndex(block.Content)
	if at == nil {
		return block.Content
	}

	return block.Content[:at[0]] + block.Content[at[1]:]
}

var copiedBlockSeed = maphash.MakeSeed()

// statementRun is a run of statements in one list: the count from first.
type statementRun struct {
	file  string
	owner outline.Block
	list  []outline.Statement
	first int
	count int
}

func (run statementRun) lines() (int, int) {
	return run.list[run.first].Pos.Line, run.list[run.first+run.count-1].EndLine
}

func (run statementRun) tokens() int {
	tokens := 0
	for _, statement := range run.list[run.first : run.first+run.count] {
		tokens += statement.Tokens
	}

	return tokens
}

func (run statementRun) within(outer statementRun) bool {
	start, end := run.lines()
	outerStart, outerEnd := outer.lines()

	return run.file == outer.file && outerStart <= start && end <= outerEnd
}

// checkCopiedBlocks reports runs of statements that production functions of
// one language repeat, whatever their comments and line breaks. Functions
// that are equal as a whole are left to the function rules.
func checkCopiedBlocks(
	files []string,
	outlines map[string]outline.File,
	root string,
) ([]Issue, error) {
	var (
		issues   []Issue
		reported []statementRun
	)

	for _, group := range groupEqualRuns(files, outlines) {
		if !slices.ContainsFunc(group, func(run statementRun) bool {
			return !slices.ContainsFunc(reported, run.within)
		}) {
			continue
		}

		reported = append(reported, group...)

		others := make([]string, 0, len(group)-1)
		for _, run := range group[1:] {
			relative, err := relativeSlashPath(root, run.file)
			if err != nil {
				return nil, err
			}

			start, _ := run.lines()
			others = append(others, fmt.Sprintf("%s in %s:%d", run.owner.Symbol, relative, start))
		}

		first := group[0]
		start, end := first.lines()
		issues = append(issues, Issue{
			Kind: copiedBlockKind,
			Message: fmt.Sprintf(
				"lines %d-%d of %s are the same as in %s",
				start,
				end,
				first.owner.Symbol,
				strings.Join(others, ", "),
			),
			position: scriptPosition(first.file, first.list[first.first].Pos),
		})
	}

	return issues, nil
}

// groupEqualRuns groups the equal runs, those with the most tokens first.
func groupEqualRuns(files []string, outlines map[string]outline.File) [][]statementRun {
	var equal [][]statementRun

	for _, runs := range runsWithEqualStart(files, outlines) {
		group := separateRuns(runs)
		if len(group) < similarityMinimumBlocks || sameStatement(group, -1) {
			continue
		}

		for sameStatement(group, group[0].count) {
			for index := range group {
				group[index].count++
			}
		}

		if start, end := group[0].lines(); end-start+1 >= copiedBlockMinimumLines {
			equal = append(equal, group)
		}
	}

	slices.SortStableFunc(equal, func(a, b []statementRun) int {
		return b[0].tokens() - a[0].tokens()
	})

	return equal
}

// runsWithEqualStart groups the shortest long enough run from each statement.
func runsWithEqualStart(files []string, outlines map[string]outline.File) [][]statementRun {
	var groups [][]statementRun

	groupOf := make(map[uint64]int)

	for _, file := range files {
		for _, block := range outlines[file].Blocks {
			for _, list := range block.Sequences {
				for first := range list {
					run := statementRun{file: file, owner: block, list: list, first: first}

					key, ok := run.fill(outline.LanguageFor(file))
					if !ok {
						break
					}

					group, ok := groupOf[key]
					if !ok {
						group = len(groups)
						groupOf[key] = group

						groups = append(groups, nil)
					}

					groups[group] = append(groups[group], run)
				}
			}
		}
	}

	return groups
}

// fill gives the run its shortest count with enough tokens, and returns the
// key that equal runs share.
func (run *statementRun) fill(language outline.Language) (uint64, bool) {
	var hash maphash.Hash

	hash.SetSeed(copiedBlockSeed)
	_, _ = hash.WriteString(string(language))

	tokens := 0

	for _, statement := range run.list[run.first:] {
		maphash.WriteComparable(&hash, statement.Hash)

		run.count++

		tokens += statement.Tokens
		if tokens >= copiedBlockMinimumTokens {
			return hash.Sum64(), true
		}
	}

	return 0, false
}

// separateRuns keeps one run of each statement list, and none in a copy of an
// earlier run's function.
func separateRuns(runs []statementRun) []statementRun {
	var separate []statementRun

	owners := make(map[string]string)

	for _, run := range runs {
		content, owner := withoutDeclaredName(run.owner), run.file+"\x00"+run.owner.Symbol
		if first, ok := owners[content]; ok && first != owner {
			continue
		}

		owners[content] = owner

		if len(separate) == 0 || &separate[len(separate)-1].list[0] != &run.list[0] {
			separate = append(separate, run)
		}
	}

	return separate
}

// sameStatement reports whether every run has an equal statement at offset
// from its first.
func sameStatement(runs []statementRun, offset int) bool {
	at := func(run statementRun) (uint64, bool) {
		index := run.first + offset
		if index < 0 || index >= len(run.list) {
			return 0, false
		}

		return run.list[index].Hash, true
	}

	want, ok := at(runs[0])

	return ok && !slices.ContainsFunc(runs, func(run statementRun) bool {
		hash, ok := at(run)
		return !ok || hash != want
	})
}
