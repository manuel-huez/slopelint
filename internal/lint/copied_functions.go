package lint

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const (
	copiedFunctionKind          = "copied_function"
	copiedFunctionMinimumTokens = 25
)

// checkCopiedFunctions reports functions that are equal except for their
// names, where semantic_duplicate does not compare them: it skips short
// functions and distant directories. Methods are left out, since sharing one
// between types takes a trait or a base class.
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
			if block.Name == "" {
				continue
			}

			content := withoutDeclaredName(block)
			key := source{outline.LanguageFor(file), content}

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
