package outline

import (
	"fmt"
	"maps"
	"regexp"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	repeatedFixtures   = 3
	fixtureMinimumSize = 80
)

var (
	rsNormalizers = map[string]bool{
		"trim": true, "to_lowercase": true, "to_uppercase": true,
		"to_ascii_lowercase": true, "to_ascii_uppercase": true,
	}
	rsPlainPath = regexp.MustCompile(`^(\w+)(\.\w+)*$`)
)

// repeatedNormalization reports value.trim() and the like when an earlier
// statement or condition always computed it from the same value.
func (r *rustWalker) repeatedNormalization(body *ts.Node) {
	if body == nil {
		return
	}

	source := r.text(body.Parent())
	reported := make(map[string]bool)

	var visit func(node *ts.Node, seen map[string]string)

	visit = func(node *ts.Node, seen map[string]string) {
		switch node.Type(r.grammar) {
		case rsFunctionNode:
			return
		case pyBlockNode, rsArmNode, rsClosureNode:
			// What one branch computes, its siblings do not have.
			seen = maps.Clone(seen)
		case tsCallNode:
			if root := r.normalized(node); root != "" {
				call := r.text(node)
				if seen[call] != "" && !reported[call] && !changes(source, root) {
					reported[call] = true
					r.walker.file.Smells = append(r.walker.file.Smells, Smell{
						Pos:  r.pos(node),
						Kind: "normalization_ceremony",
						Message: fmt.Sprintf(
							"%q is computed multiple times in this function",
							call,
						),
					})
				}

				seen[call] = root

				return
			}
		}

		for index := range node.NamedChildCount() {
			visit(node.NamedChild(index), seen)
		}

		if pattern := r.field(node, rsPatternField); pattern != nil {
			// A new binding hides the old value of the name.
			r.contains(pattern, func(*ts.Node) bool { return false }, func(name *ts.Node) bool {
				maps.DeleteFunc(seen, func(_, root string) bool { return root == r.text(name) })
				return false
			})
		}
	}

	visit(body, make(map[string]string))
}

// normalized returns the variable that starts the path a normalizing call
// reads, or nothing for any other call.
func (s rustSyntax) normalized(call *ts.Node) string {
	name, method := s.callee(call)
	if !method || !rsNormalizers[s.text(name)] {
		return ""
	}

	path := rsPlainPath.FindStringSubmatch(s.text(s.field(name.Parent(), valueField)))
	if path == nil {
		return ""
	}

	return path[1]
}

// changes reports whether source can give the variable a new value.
func changes(source, variable string) bool {
	name := regexp.QuoteMeta(variable)

	return regexp.MustCompile(`\bmut\s+` + name + `\b|\b` + name + `\s*:\s*&mut\b|\b` +
		name + `(\.\w+)*\s*=[^=>]`).MatchString(source)
}

// repeatedFixtures reports long text that tests write to files again and again.
func (r *rustWalker) repeatedFixtures(root *ts.Node) {
	counts := make(map[string]int)

	r.contains(root, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if node.Type(r.grammar) != tsCallNode ||
			!r.walker.file.Test && !r.walker.testCode.hold(r.pos(node).Line) {
			return false
		}

		name, _ := r.callee(node)
		if text := r.text(name); text != "write" && text != "write_all" {
			return false
		}

		args := r.statements(r.field(node, "arguments"))
		if len(args) == 0 {
			return false
		}

		content := args[len(args)-1]
		switch content.Type(r.grammar) {
		case "string_literal", "raw_string_literal":
		default:
			return false
		}

		text := r.text(content)
		if len(text) < fixtureMinimumSize {
			return false
		}

		counts[text]++
		if counts[text] == repeatedFixtures {
			r.walker.file.Smells = append(r.walker.file.Smells, Smell{
				Pos:     r.pos(content),
				Kind:    "repeated_test_fixture",
				Message: fmt.Sprintf("test fixture content is repeated %d times", repeatedFixtures),
			})
		}

		return false
	})
}
