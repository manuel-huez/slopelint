package outline

import (
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const ignoreMarker = "slopelint:ignore"

var suppressionPrefixes = map[Language][]string{
	TypeScript: {
		"@ts-ignore",
		"@ts-expect-error",
		"@ts-nocheck",
		"eslint-disable",
		"oxlint-disable",
		"biome-ignore",
		ignoreMarker,
	},
	Python: {
		"noqa",
		"type: ignore",
		"pylint: disable",
		"pyright: ignore",
		"pragma: no cover",
		ignoreMarker,
	},
	Rust: {ignoreMarker},
}

// directivePrefixes are tool instructions that are not prose: TypeScript
// triple-slash references, source maps, and lint re-enables; Python type
// comments and formatter switches; Rust docs of the file or module around
// them. Suppressions win over them.
var directivePrefixes = map[Language][]string{
	TypeScript: {
		"/ <reference",
		"/ <amd",
		"# sourceMappingURL",
		"# sourceURL",
		"eslint-enable",
		"oxlint-enable",
	},
	Python: {"!", "-*-", "type:", "fmt:", "pylint: enable"},
	Rust:   {"!"},
}

// judgeComment reports whether review judges a comment and whether it is a
// suppression. A Python comment can trail its reason with a second #, as in
// `# reason  # noqa: E501`, so each #-segment is checked.
func judgeComment(text string, language Language) (bool, bool) {
	body, line := strings.CutPrefix(text, "//")
	segments := []string{body}

	switch {
	case language == Python:
		body = strings.TrimPrefix(text, "#")
		segments = strings.Split(body, "#")
	case !line:
		body = strings.TrimLeft(strings.TrimSuffix(strings.TrimPrefix(text, "/*"), "*/"), "*")
		segments = []string{body}
	}

	hasPrefix := func(prefixes []string, text string) bool {
		return slices.ContainsFunc(prefixes, func(prefix string) bool {
			return strings.HasPrefix(strings.TrimSpace(text), prefix)
		})
	}

	if slices.ContainsFunc(segments, func(segment string) bool {
		return hasPrefix(suppressionPrefixes[language], segment)
	}) {
		return true, true
	}

	return strings.TrimSpace(body) != "" && !hasPrefix(directivePrefixes[language], body), false
}

// commentGroup is a run of adjacent comments, grouped as go/parser groups
// Go comments: a comment that starts its own line on the next line after
// the group joins it, unless the group began after code on its line.
type commentGroup struct {
	comments []rawComment
}

func (w *walker) commentGroups() []commentGroup {
	slices.SortFunc(w.comments, func(a, b rawComment) int { return int(a.start) - int(b.start) })

	var groups []commentGroup

	for _, comment := range w.comments {
		if len(groups) > 0 && !comment.docstring {
			last := &groups[len(groups)-1]
			first, previous := last.comments[0], last.comments[len(last.comments)-1]
			gap := string(w.src[previous.end:comment.start])

			if !previous.docstring && first.ownLine && comment.ownLine &&
				strings.TrimSpace(gap) == "" && strings.Count(gap, "\n") <= 1 {
				last.comments = append(last.comments, comment)
				continue
			}
		}

		groups = append(groups, commentGroup{comments: []rawComment{comment}})
	}

	return groups
}

func (w *walker) finish(root *ts.Node) {
	groups := w.commentGroups()

	for _, group := range groups {
		if slices.ContainsFunc(
			group.comments,
			func(comment rawComment) bool { return comment.judged },
		) {
			w.file.Comments = append(w.file.Comments, Comment{
				Pos:         group.comments[0].pos,
				EndLine:     group.comments[len(group.comments)-1].endLine,
				Suppression: group.comments[0].suppression,
			})
		}
	}

	docs := leadingComments(groups)
	w.declarations(root, docs)

	for index := range w.file.Handlers {
		unit := &w.file.Handlers[index].Unit
		if start, ok := docs[unit.StartLine]; ok {
			unit.StartLine = start
		}
	}

	// A suppression outside every declaration, such as a file-wide
	// `// @ts-nocheck`, is a declaration of its own so it is still judged.
	for _, comment := range w.file.Comments {
		if comment.Suppression && !slices.ContainsFunc(w.file.Decls, func(decl Decl) bool {
			return decl.StartLine <= comment.Pos.Line && comment.Pos.Line <= decl.EndLine
		}) {
			w.file.Decls = append(
				w.file.Decls,
				Decl{StartLine: comment.Pos.Line, EndLine: comment.EndLine},
			)
		}
	}

	slices.SortFunc(w.file.Decls, Decl.Compare)
}

func leadingComments(groups []commentGroup) map[int]int {
	docs := make(map[int]int)

	for _, group := range groups {
		first, last := group.comments[0], group.comments[len(group.comments)-1]
		if !first.docstring && first.ownLine {
			docs[last.endLine+1] = first.pos.Line
		}
	}

	return docs
}

// declarations records each top-level statement with the comment group
// that ends on the line above it. Adjacent statements form one declaration,
// as a Go import or var block does, so an import keeps the sys.path change
// above it. A module docstring documents the file, as a Go package comment
// does, so it starts none. The members of a Rust impl, trait, or module are
// declarations of their own, so an edit to one leaves the others alone.
func (w *walker) declarations(root *ts.Node, docs map[int]int) {
	for index := range root.NamedChildCount() {
		node := root.NamedChild(index)
		if isComment(node.Type(w.grammar)) || node == w.moduleDoc {
			continue
		}

		decl := Decl{StartLine: int(node.StartPoint().Row) + 1, EndLine: w.endLine(node)}
		decl.Test = w.testCode.hold(decl.StartLine)

		items := w.rust.members(node)
		if items != nil {
			decl.EndLine = w.pos(items).Line
		}

		if start, ok := docs[decl.StartLine]; ok {
			decl.StartLine = start
		}

		if last := len(
			w.file.Decls,
		) - 1; last >= 0 &&
			w.file.Decls[last].EndLine+1 >= decl.StartLine &&
			w.file.Decls[last].Test == decl.Test {
			w.file.Decls[last].EndLine = decl.EndLine
		} else {
			w.file.Decls = append(w.file.Decls, decl)
		}

		if items != nil {
			w.declarations(items, docs)
		}
	}
}
