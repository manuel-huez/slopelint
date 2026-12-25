package outline

import (
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// PublicFunction is one Rust function declared pub, which rustc never
// reports as unused.
type PublicFunction struct {
	Name   string
	Method bool
	Pos    Pos
}

// Uses holds the names a Rust file uses. Calls are the names a method call
// or a path can mean, Names those that a plain name or a path can mean.
type Uses struct {
	Calls map[string]bool
	Names map[string]bool
}

var (
	rsWord = regexp.MustCompile(`\w+`)
	// rsPlainAttributes do not let code outside Rust, or generated code,
	// call the function.
	rsPlainAttributes = map[string]bool{
		"inline": true, "must_use": true, "doc": true, "cold": true, "track_caller": true,
		"instrument": true,
	}
	// Serde calls these by the module that #[serde(with = "..")] names.
	rsSerdeNames = map[string]bool{"serialize": true, "deserialize": true}
)

// public records fn when only its uses can tell whether it is needed.
func (r *rustWalker) public(fn *ts.Node, attributes []*ts.Node) {
	if fn.Type(r.grammar) != rsFunctionNode || r.inTest ||
		r.text(fn.NamedChild(0)) != "pub" {
		return
	}

	owner := fn.Parent().Parent()
	method := owner != nil && owner.Type(r.grammar) == rsImplNode

	if method {
		// Attributes of an impl block, such as #[pymethods], can export it.
		before := owner.PrevSibling()
		if before != nil && before.Type(r.grammar) == rsAttributeNode {
			attributes = append(attributes, before)
		}
	}

	for _, attribute := range attributes {
		if !rsPlainAttributes[r.attributeName(attribute)] {
			return
		}
	}

	name := r.field(fn, nameField)
	if rsSerdeNames[r.text(name)] {
		return
	}

	r.walker.file.Publics = append(
		r.walker.file.Publics,
		PublicFunction{Name: r.text(name), Method: method, Pos: r.pos(name)},
	)
}

// uses collects the names under node. An attribute can also name a function
// in a string, as serde's do.
func (r *rustWalker) uses(node *ts.Node) {
	kind := node.Type(r.grammar)

	switch {
	case isComment(kind):
		return
	case kind == rsTokensNode:
		r.macroUses(node)
		return
	case kind == rsAttributeNode, kind == rsInnerAttributeNode:
		for _, word := range rsWord.FindAllString(r.text(node), -1) {
			r.walker.file.Uses.anyUse(word)
		}

		return
	case strings.HasSuffix(kind, identifierNode):
		r.nameUse(node, kind)
	}

	for index := range node.ChildCount() {
		r.uses(node.Child(index))
	}
}

// macroUses counts each name as every kind of use, since only the macro
// knows what it means.
func (r *rustWalker) macroUses(node *ts.Node) {
	if strings.HasSuffix(node.Type(r.grammar), identifierNode) {
		r.walker.file.Uses.anyUse(r.text(node))
	}

	for index := range node.ChildCount() {
		r.macroUses(node.Child(index))
	}
}

func (r *rustWalker) nameUse(node *ts.Node, kind string) {
	name, parent, uses := r.text(node), node.Parent(), r.walker.file.Uses

	switch parent.Type(r.grammar) {
	case rsFunctionNode:
		if r.field(parent, nameField).StartByte() == node.StartByte() {
			return
		}
	case rsFieldExprNode:
		if kind != identifierNode {
			owner := parent.Parent().Type(r.grammar)
			if owner == tsCallNode || owner == "generic_function" {
				uses.Calls[name] = true
			}

			return
		}
	case rsScopedNode:
		uses.Calls[name] = true
	}

	uses.Names[name] = true
}

func (uses Uses) anyUse(name string) {
	uses.Calls[name], uses.Names[name] = true, true
}
