package outline

import (
	"maps"
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	repeatedFixtures   = 3
	fixtureMinimumSize = 80
)

var (
	normalizers = setOf("trim to_lowercase to_uppercase to_ascii_lowercase to_ascii_uppercase " +
		"toLowerCase toUpperCase strip lower upper casefold")
	repeatScopes = setOf("block statement_block match_arm closure_expression switch_case " +
		"switch_default case_clause")
	fixtureWriters = setOf("write write_all write_text writeFile writeFileSync")
	rsPlainPath    = regexp.MustCompile(`^(\w+)(\.\w+)*$`)
)

// repeats finds work that code does again on the same value.
type repeats struct {
	syntax

	file   *File
	callee func(call *ts.Node) (*ts.Node, bool)
	// changes reports whether the code can give the value at path another one.
	changes func(path, root string) bool
}

// normalizations reports value.trim() and the like when an earlier statement
// or condition always computed it from the same value.
func (r repeats) normalizations(node *ts.Node, seen map[string]string, reported map[string]bool) {
	kind := node.Type(r.grammar)

	switch {
	case kind == rsFunctionNode:
		return
	case scFunctions[kind]:
		seen, reported = maps.Clone(seen), make(map[string]bool)
		r.hide(r.field(node, "parameters"), seen)
		r.hide(r.field(node, "parameter"), seen)
	case strings.HasSuffix(kind, "_comprehension"), kind == pyGeneratorNode:
		seen = maps.Clone(seen)

		for _, child := range r.namedChildren(node) {
			r.hide(r.field(child, "left"), seen)
		}
	case repeatScopes[kind]:
		// What one branch computes, its siblings do not have.
		seen = maps.Clone(seen)
	case r.normalized(node, seen, reported):
		return
	}

	for _, child := range r.namedChildren(node) {
		if kind == pyTernaryNode ||
			kind == ternaryNode && child.StartByte() != r.field(node, conditionField).StartByte() {
			r.normalizations(child, maps.Clone(seen), reported)
		} else {
			r.normalizations(child, seen, reported)
		}
	}

	r.hide(r.field(node, rsPatternField), seen)

	if kind == tsDeclaratorNode {
		r.hide(r.field(node, nameField), seen)
	}
}

// hide ends what is seen of the names that pattern binds.
func (r repeats) hide(pattern *ts.Node, seen map[string]string) {
	if pattern == nil {
		return
	}

	r.contains(pattern, func(*ts.Node) bool { return false }, func(name *ts.Node) bool {
		maps.DeleteFunc(seen, func(_, root string) bool { return root == r.text(name) })
		return false
	})
}

// normalized reports whether node normalizes a variable or a field, and
// records it.
func (r repeats) normalized(node *ts.Node, seen map[string]string, reported map[string]bool) bool {
	name, method := r.callee(node)
	if !method || !normalizers[r.text(name)] {
		return false
	}

	path := rsPlainPath.FindStringSubmatch(r.text(name.Parent().NamedChild(0)))
	if path == nil {
		return false
	}

	call := r.text(node)
	if seen[call] != "" && !reported[call] && !r.changes(path[0], path[1]) {
		reported[call] = true
		r.file.smell(r.pos(node), "normalization_ceremony",
			"%q is computed multiple times in this function", call)
	}

	seen[call] = path[1]

	return true
}

// changes reports whether source can give the variable a new value.
func changes(source, variable string) bool {
	name := regexp.QuoteMeta(variable)

	return regexp.MustCompile(`\bmut\s+` + name + `\b|\b` + name + `\s*:\s*&mut\b|\b` +
		name + `(\.\w+)*\s*=[^=>]`).MatchString(source)
}

func (r repeats) fixtures(root *ts.Node, inTest func(line int) bool) {
	counts := make(map[string]int)

	r.contains(root, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if kind := node.Type(r.grammar); kind != tsCallNode && kind != pyCallNode ||
			!r.file.Test && !inTest(r.pos(node).Line) {
			return false
		}

		name, _ := r.callee(node)
		if !fixtureWriters[r.text(name)] {
			return false
		}

		for _, content := range r.statements(r.field(node, argumentsField)) {
			switch content.Type(r.grammar) {
			case "string_literal", "raw_string_literal", stringNode, "template_string":
			default:
				continue
			}

			text := r.text(content)
			if len(text) < fixtureMinimumSize {
				continue
			}

			counts[text]++
			if counts[text] == repeatedFixtures {
				r.file.smell(r.pos(content), "repeated_test_fixture",
					"test fixture content is repeated %d times", repeatedFixtures)
			}
		}

		return false
	})
}
