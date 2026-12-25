package outline

import (
	"strings"
	"unicode"

	ts "github.com/odvcencio/gotreesitter"
)

// Words splits an identifier into lower-case words at underscores and
// case changes, so `parseHTTPRequest` and `parse_http_request` agree.
func Words(name string) []string {
	var words []string

	start := -1
	runes := []rune(name)

	flush := func(end int) {
		if start < 0 || start >= end {
			return
		}

		words = append(words, strings.ToLower(string(runes[start:end])))
		start = -1
	}

	for idx, r := range runes {
		if r == '_' {
			flush(idx)
			continue
		}

		if start < 0 {
			start = idx
			continue
		}

		prev := runes[idx-1]

		nextLower := idx+1 < len(runes) && unicode.IsLower(runes[idx+1])
		if unicode.IsLower(prev) && unicode.IsUpper(r) ||
			unicode.IsUpper(prev) && unicode.IsUpper(r) && nextLower {
			flush(idx)
			start = idx
		}
	}

	flush(len(runes))

	return words
}

// ClearSwitch reports whether the name of a bool parameter alone says what
// true does.
func ClearSwitch(name string) bool {
	words := Words(name)
	if len(words) == 0 {
		return false
	}

	switch words[0] {
	case "always", "include", "only", "want":
		return true
	default:
		return words[len(words)-1] == "only"
	}
}

// identifiers calls visit for each identifier under node that can name a
// value: not a Python attribute or keyword-argument name.
func (s syntax) identifiers(node *ts.Node, visit func(*ts.Node)) {
	switch node.Type(s.grammar) {
	case identifierNode, "shorthand_property_identifier":
		parent := node.Parent()
		if parent == nil || s.field(parent, "attribute") != node &&
			(parent.Type(s.grammar) != "keyword_argument" || s.field(parent, nameField) != node) {
			visit(node)
		}

		return
	}

	for index := range node.NamedChildCount() {
		s.identifiers(node.NamedChild(index), visit)
	}
}
