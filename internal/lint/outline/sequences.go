package outline

import (
	"hash/maphash"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Statement is one statement of a function. Hash covers its tokens, so it is
// the same for copies with other comments or line breaks, in one process.
type Statement struct {
	Pos     Pos
	EndLine int
	Tokens  int
	Hash    uint64
}

var statementSeed = maphash.MakeSeed()

type sequencer struct {
	syntax

	inComment []bool
}

// sequences returns the statement lists under node, outer lists first.
func (s sequencer) sequences(node *ts.Node) [][]Statement {
	var (
		lists [][]Statement
		list  []Statement
	)

	kind := node.Type(s.grammar)
	isList := kind == pyBlockNode || kind == tsBlockNode || kind == tsCaseNode

	for index := range node.NamedChildCount() {
		child := node.NamedChild(index)
		if isList && !s.inComment[child.StartByte()] {
			statement := Statement{Pos: s.pos(child), EndLine: s.endLine(child)}

			var hash maphash.Hash

			hash.SetSeed(statementSeed)
			statement.Tokens = s.hashTokens(child, &hash)
			statement.Hash = hash.Sum64()
			list = append(list, statement)
		}
	}

	if len(list) > 0 {
		lists = append(lists, list)
	}

	for index := range node.NamedChildCount() {
		lists = append(lists, s.sequences(node.NamedChild(index))...)
	}

	return lists
}

// hashTokens writes the tokens under node to hash and counts them; a string
// is one token.
func (s sequencer) hashTokens(node *ts.Node, hash *maphash.Hash) int {
	if node.StartByte() == node.EndByte() || s.inComment[node.StartByte()] {
		return 0
	}

	if node.ChildCount() == 0 || strings.Contains(node.Type(s.grammar), stringNode) {
		_, _ = hash.Write(s.src[node.StartByte():node.EndByte()])
		_ = hash.WriteByte(0)

		return 1
	}

	tokens := 0
	for index := range node.ChildCount() {
		tokens += s.hashTokens(node.Child(index), hash)
	}

	return tokens
}
