// Package outline describes source files in a language-neutral shape: their
// functions, types, comment groups, and top-level declarations. Go fills it
// from go/ast; TypeScript, Python and Rust fill it from tree-sitter syntax trees,
// which also yield the structural smells their syntax alone proves.
package outline

import (
	"path"
	"slices"
	"strings"
)

// Language names a source language.
type Language string

// Supported languages. TSX files use the TypeScript language.
const (
	Go         Language = "go"
	TypeScript Language = "typescript"
	Python     Language = "python"
	Rust       Language = "rust"
)

// Pos is a source position. Line and Column are 1-based; Column counts bytes.
type Pos struct {
	Offset int
	Line   int
	Column int
}

// File is the outline of one source file.
type File struct {
	Lines int
	// Start anchors file-level findings.
	Start Pos
	// Test marks test and test-support code.
	Test      bool
	Generated bool
	Funcs     []Func
	Types     []Type
	Comments  []Comment
	Decls     []Decl
	Handlers  []Handler
	// Tests are the test cases of a test file.
	Tests  []Test
	Blocks []Block
	Smells []Smell
	// SplitHelpers are file-local functions that one other top-level
	// function calls once. TypeScript and Rust only: Python modules import
	// and tests patch even underscore names.
	SplitHelpers []SplitHelper
	// Imports are module imports used to detect cross-file import cycles.
	Imports []Import
	// Publics and Uses find unused public functions across Rust crates.
	Publics []PublicFunction
	Uses    Uses
}

// Import is one module import statement in a TypeScript or Python file.
type Import struct {
	Pos      Pos
	Path     string
	Relative int
	Names    []string
}

// SplitHelper is a single-use helper and its caller, for code review to
// judge whether the helper is a piece of the caller.
type SplitHelper struct {
	// Pos is the helper's name.
	Pos        Pos
	Helper     Decl
	Caller     Decl
	CallerName string
	// Passed counts the caller's names the call passes.
	Passed int
}

// Func is one function, method, or function literal.
type Func struct {
	// Name is empty for literals.
	Name string
	// Pos is the name, or the start of a literal.
	Pos       Pos
	StartLine int
	// Statements counts the statements in the body, nested functions
	// included. Formatting does not change it, unlike a line count.
	Statements int
	// Callback marks a function its file only passes as a value and never
	// calls, as when it is registered with a framework, or a method of a Rust
	// trait impl. Its parameters are then fixed elsewhere. Unset for Go.
	Callback bool
	// Test marks test code inside a production Rust file.
	Test bool
	// Largest are the top-level statements that hold the most statements,
	// so a long function's report names where its size is.
	Largest []StatementBlock
	// Movable are closures that use nothing from their function, so they
	// can move out of it.
	Movable []StatementBlock
	Params  int
	Results int
	Body    bool
	// Literal marks an anonymous function value: a Go func literal, an inline
	// TypeScript callback, or a Python lambda.
	Literal bool
	// Receiver names the type or class that owns a method. For Go it also
	// names the package type a plain function takes a pointer to first.
	Receiver string
}

// StatementBlock is one top-level statement of a function and how many
// statements it holds, itself included.
type StatementBlock struct {
	Line       int
	Statements int
}

const largestStatementBlocks = 3

// LargestStatements returns the blocks holding more than one statement,
// largest first, at most three.
func LargestStatements(blocks []StatementBlock) []StatementBlock {
	blocks = slices.DeleteFunc(slices.Clone(blocks), func(block StatementBlock) bool {
		return block.Statements <= 1
	})
	slices.SortStableFunc(
		blocks,
		func(a, b StatementBlock) int { return b.Statements - a.Statements },
	)

	return blocks[:min(len(blocks), largestStatementBlocks)]
}

// Type is one type or class that can own methods. Embeds names the
// same-package Go types it embeds, or the same-file classes it extends,
// whose methods it gains. Fields names the same-package Go types its named
// fields hold.
type Type struct {
	Name   string
	Pos    Pos
	Embeds []string
	Fields []string
}

// Comment is one group of adjacent comments, or one Python docstring.
type Comment struct {
	Pos     Pos
	EndLine int
	// Suppression marks a group whose first comment silences a check.
	Suppression bool
}

// Decl is the line range of one top-level statement, including the comment
// group directly above it.
type Decl struct {
	StartLine int
	EndLine   int
	// Test marks test code inside a production Rust file.
	Test bool
}

type lineRanges []Decl

func (ranges lineRanges) hold(line int) bool {
	return slices.ContainsFunc(ranges, func(each Decl) bool {
		return each.StartLine <= line && line <= each.EndLine
	})
}

// Compare orders declarations by first line, for slices.SortFunc.
func (decl Decl) Compare(other Decl) int {
	return decl.StartLine - other.StartLine
}

// LanguageFor returns the language of a TypeScript, Python or Rust file that
// slopelint lints, or "" for other files, including declaration files and
// generated or minified bundles named by convention.
func LanguageFor(name string) Language {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))

	switch {
	case strings.HasSuffix(base, ".d.ts") || strings.HasSuffix(base, ".gen.ts") ||
		strings.Contains(base, ".min."):
		return ""
	case strings.HasSuffix(base, ".ts") || strings.HasSuffix(base, ".tsx"):
		return TypeScript
	case strings.HasSuffix(base, ".py"):
		return Python
	case strings.HasSuffix(base, ".rs"):
		return Rust
	default:
		return ""
	}
}

// generatedMarkerLines bounds the header that may carry a generated marker.
const generatedMarkerLines = 5

// Generated reports whether the first lines of src mark it as generated.
func Generated(src []byte) bool {
	header := string(src)
	for range generatedMarkerLines {
		line, rest, _ := strings.Cut(header, "\n")
		if strings.Contains(line, "@generated") || strings.Contains(line, "DO NOT EDIT") ||
			strings.Contains(line, "Code generated") {
			return true
		}

		header = rest
	}

	return false
}

// TestFile reports a test or test-support file. It mirrors each
// ecosystem's test discovery: Go _test.go files, Jest and Vitest names and
// __tests__ directories, pytest names, tests directories, and conftest.py.
// Cargo builds tests and benches directories apart from the crate; a tests.rs
// or _test.rs module holds the unit tests of the file beside it.
func TestFile(name string) bool {
	name = strings.ReplaceAll(name, "\\", "/")
	dirs := strings.Split(path.Dir(name), "/")
	base := path.Base(name)

	switch LanguageFor(name) {
	case Go, "":
		return strings.HasSuffix(base, "_test.go")
	case TypeScript:
		stem := strings.TrimSuffix(strings.TrimSuffix(base, ".tsx"), ".ts")

		return strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec") ||
			slices.Contains(dirs, "__tests__")
	case Rust:
		return rsTestFile.MatchString(name)
	case Python:
	}

	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") ||
		base == "conftest.py" || slices.Contains(dirs, "tests")
}

func lineCount(src []byte) int {
	lines := strings.Count(string(src), "\n")
	if len(src) > 0 && src[len(src)-1] != '\n' {
		lines++
	}

	return lines
}
