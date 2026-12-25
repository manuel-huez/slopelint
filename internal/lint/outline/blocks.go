package outline

import (
	"bytes"
	"hash/maphash"
	"strconv"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Block is one outermost named function or method, or one TypeScript test
// call, as semantic similarity compares it.
type Block struct {
	// Symbol is unique in its file: Name, Receiver.Name, or test "title",
	// with #2, #3, ... on repeats.
	Symbol string
	// Name is the name of a function or method; tests have none.
	Name   string
	Method bool
	Pos    Pos
	// Content runs from the start of the line that names the block to its
	// end, without comments, docstrings, a leading export or pub, and the first
	// line's indentation, so a method and a function compare alike.
	Content string
	// Test marks test code inside a production Rust file.
	Test bool
	// Sequences are the statement lists of production code, outer lists
	// first.
	Sequences [][]Statement
}

type pendingBlock struct {
	symbol string
	name   string
	method bool
	anchor *ts.Node
	node   *ts.Node
}

// block queues a block for finishBlocks unless it lies in another block: an
// inner function is part of its outer block. The walk visits outer nodes
// first.
func (w *walker) block(block pendingBlock) {
	for parent := block.node.Parent(); parent != nil; parent = parent.Parent() {
		if w.blockSpans[[2]uint32{parent.StartByte(), parent.EndByte()}] {
			return
		}
	}

	if w.blockSpans == nil {
		w.blockSpans = make(map[[2]uint32]bool)
	}

	w.blockSpans[[2]uint32{block.node.StartByte(), block.node.EndByte()}] = true
	w.blocks = append(w.blocks, block)
}

// NumberRepeat counts name in seen and, from its second use on, returns it
// with sep and its count, so repeated names stay unique.
func NumberRepeat(seen map[string]int, name, sep string) string {
	seen[name]++
	if count := seen[name]; count > 1 {
		return name + sep + strconv.Itoa(count)
	}

	return name
}

func (w *walker) finishBlocks() {
	if len(w.blocks) == 0 {
		return
	}

	seen := make(map[string]int)
	comment := make([]bool, len(w.src)+1)

	for _, each := range w.comments {
		for offset := each.start; offset < each.end; offset++ {
			comment[offset] = true
		}
	}

	for _, pending := range w.blocks {
		symbol := NumberRepeat(seen, pending.symbol, "#")

		start := min(pending.anchor.StartByte(), pending.node.StartByte())
		start = uint32(bytes.LastIndexByte(w.src[:start], '\n') + 1)

		// An export changes no behavior, so a copy that is exported and one
		// that is not compare alike.
		content := blockContent(w.src[:pending.node.EndByte()], start, comment)
		content = strings.TrimPrefix(strings.TrimPrefix(content, "export "), "default ")
		content = rsVisibility.ReplaceAllString(content, "")

		test := w.testCode.hold(w.pos(pending.anchor).Line)

		var sequences [][]Statement
		if !w.file.Test && !test {
			sequences = sequencer{w.syntax, comment}.sequences(pending.node)
		}

		w.file.Blocks = append(w.file.Blocks, Block{
			Symbol:    symbol,
			Name:      pending.name,
			Method:    pending.method,
			Pos:       w.pos(pending.anchor),
			Content:   content,
			Test:      test,
			Sequences: sequences,
		})
	}
}

func blockContent(src []byte, start uint32, comment []bool) string {
	var (
		lines  []string
		prefix string
	)

	for lineStart := int(start); lineStart < len(src); {
		lineEnd := len(src)
		if newline := bytes.IndexByte(src[lineStart:], '\n'); newline >= 0 {
			lineEnd = lineStart + newline
		}

		var line strings.Builder

		for offset := lineStart; offset < lineEnd; offset++ {
			if !comment[offset] {
				line.WriteByte(src[offset])
			}
		}

		text := strings.TrimRight(line.String(), " \t")
		if len(lines) == 0 {
			prefix = text[:len(text)-len(strings.TrimLeft(text, " \t"))]
		}

		if text != "" || len(bytes.TrimSpace(src[lineStart:lineEnd])) == 0 {
			lines = append(lines, strings.TrimPrefix(text, prefix))
		}

		lineStart = lineEnd + 1
	}

	return strings.Join(lines, "\n")
}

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
