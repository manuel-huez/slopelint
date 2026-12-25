package outline

import (
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Uses holds the names a Rust file uses. Calls are the names a method call
// or a path can mean, Names those that a plain name or a path can mean, and
// Values those that can pass a function on instead of calling it.
type Uses struct {
	Calls  map[string]bool
	Names  map[string]bool
	Values map[string]bool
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

func newUses() Uses {
	return Uses{
		Calls:  make(map[string]bool),
		Names:  make(map[string]bool),
		Values: make(map[string]bool),
	}
}

// useEveryWord counts every word of a file that Parse does not walk as each
// kind of use, so what only that file uses is not reported.
func (file *File) useEveryWord(src []byte) {
	file.Uses, file.RustTypes, file.Words = newUses(), newRustTypes(), newRustWords()

	for _, match := range rsWord.FindAll(src, -1) {
		word := string(match)
		file.Uses.anyUse(word)
		file.RustTypes.Set[word] = true
		file.Words.Open[word] = true
	}
}

// uses collects the names under node. An attribute can also name a function
// in a string, as serde's do.
func (r *rustWalker) uses(node *ts.Node) {
	kind := node.Type(r.grammar)

	r.typeUse(node)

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
	case kind == rsUseNode:
		for _, word := range rsWord.FindAllString(r.text(node), -1) {
			r.walker.file.Uses.Names[word] = true
			if strings.Contains(r.text(node), " as ") {
				r.walker.file.Uses.Values[word] = true
			}
		}

		return
	case kind == tsCallNode:
		r.call(node)
	case strings.HasSuffix(kind, identifierNode):
		r.nameUse(node, kind)
	}

	for index := range node.ChildCount() {
		r.uses(node.Child(index))
	}
}

// macroUses counts each name as every kind of use, since only the macro
// knows what it means. A name before a parenthesis is a call.
func (r *rustWalker) macroUses(node *ts.Node) {
	if strings.HasSuffix(node.Type(r.grammar), identifierNode) {
		name, uses := r.text(node), r.walker.file.Uses
		uses.Calls[name], uses.Names[name] = true, true

		r.walker.file.RustTypes.Set[name] = true

		if args := node.NextSibling(); args != nil && args.Type(r.grammar) == rsTokensNode &&
			strings.HasPrefix(r.text(args), "(") {
			r.macroCall(node, args)
		} else {
			uses.Values[name] = true
		}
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
	if !r.called[r.pos(node).Offset] {
		uses.Values[name] = true
	}
}

func (uses Uses) anyUse(name string) {
	uses.Calls[name], uses.Names[name], uses.Values[name] = true, true, true
}
