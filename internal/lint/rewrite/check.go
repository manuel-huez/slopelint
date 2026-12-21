// Package rewrite checks proposed Go edits against a loaded package in memory.
package rewrite

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// Package includes all files from one compilation, including any test files.
type Package struct {
	FSet      *token.FileSet
	Files     []*ast.File
	TypesPkg  *types.Package
	TypesInfo *types.Info
	// Input objects whose linkage or definition depends on the build.
	Excluded map[types.Object]bool
	// Source offsets of edits in the reparsed tree, indexed by original position.
	replacements map[token.Pos]token.Pos
}

// Edit replaces [Start, End) in the original file. Equal positions insert text.
type Edit struct {
	Start, End token.Pos
	Text       string
}

// Result contains the new syntax and totals for edited production files.
// Unchanged syntax trees and imported types are shared and must stay read-only.
type Result struct {
	Package
	BeforeLines, AfterLines         int
	BeforeDecisions, AfterDecisions int
	Delta                           observe.Cost
	exports                         map[string]int
}

// Measure orders edits by source position and reparses them without
// checking types. Its result has nil TypesPkg and TypesInfo.
func (p Package) Measure(edits []Edit) (*Result, error) {
	if p.FSet == nil || len(edits) == 0 {
		return nil, errors.New("need a file set and edits")
	}

	// Use the same order for source ranges, the reparse and the proof key.
	slices.SortFunc(edits, Edit.compare)

	changes, err := p.group(edits)
	if err != nil {
		return nil, err
	}

	r := &Result{exports: make(map[string]int)}
	r.FSet = token.NewFileSet()
	r.replacements = make(map[token.Pos]token.Pos)
	r.Files = slices.Clone(p.Files)

	// Preserve the positions of unchanged syntax and imported objects. Parse
	// replacements into fresh intervals so a growing file cannot overlap them.
	for f := range p.FSet.Iterate {
		if len(changes[f]) == 0 {
			r.FSet.AddExistingFiles(f)
		}
	}

	for i, file := range p.Files {
		f := p.FSet.File(file.FileStart)
		if batch := changes[f]; len(batch) != 0 {
			if err := r.apply(i, f, batch); err != nil {
				return nil, fmt.Errorf("rewrite %s: %w", f.Name(), err)
			}
		}
	}

	if !maps.Equal(p.imports(), r.imports()) {
		return nil, errors.New("rewrite changes the package initialization graph")
	}

	return r, nil
}

type dependency struct {
	path string
	test bool
}

// Two edits may each move the last reference in their file. A successful
// type check does not tell us that a dependency's init functions still run.
func (p Package) imports() map[dependency]bool {
	imported := make(map[dependency]bool)

	for _, file := range p.Files {
		test := strings.HasSuffix(p.FSet.File(file.Pos()).Name(), "_test.go")
		for _, spec := range file.Imports {
			imported[dependency{importPath(spec), test}] = true
		}
	}

	return imported
}

func (p Package) group(edits []Edit) (map[*token.File][]Edit, error) {
	changes := make(map[*token.File][]Edit)

	for _, file := range p.Files {
		if file == nil {
			return nil, errors.New("missing compiled Go file")
		}

		f := p.FSet.File(file.FileStart)
		if f == nil || !strings.HasSuffix(f.Name(), ".go") ||
			f.Pos(0) != file.FileStart || f.Pos(f.Size()) != file.FileEnd {
			return nil, errors.New("missing compiled Go source positions")
		}

		changes[f] = nil
	}

	for _, e := range edits {
		f := p.FSet.File(e.Start)
		if _, ok := changes[f]; !ok || e.Start > e.End || p.FSet.File(e.End) != f {
			return nil, errors.New("edit extends outside a compiled Go file")
		}

		changes[f] = append(changes[f], e)
	}

	return changes, nil
}

const parseMode = parser.ParseComments | parser.SkipObjectResolution

// A matching length alone would permit an edit to target stale syntax. Parse
// at the original base to compare the tokens, their byte positions and comments.
func source(f *token.File, original *ast.File) ([]byte, error) {
	if ast.IsGenerated(original) {
		return nil, errors.New("cannot edit generated Go source")
	}

	stat, err := os.Stat(f.Name())
	if err != nil {
		return nil, err
	}

	if !stat.Mode().IsRegular() || stat.Size() != int64(f.Size()) {
		return nil, errors.New("source unavailable or changed")
	}

	src, err := os.ReadFile(f.Name())
	if err != nil {
		return nil, err
	}

	set := token.NewFileSet()
	if f.Base() > set.Base() {
		set.AddFile("", f.Base()-1, 0)
	}

	parsed, err := parser.ParseFile(set, f.Name(), src, parseMode)
	if err != nil {
		return nil, err
	}

	if !slices.Equal(f.Lines(), set.File(parsed.Pos()).Lines()) ||
		!reflect.DeepEqual(original, parsed) {
		return nil, errors.New("source differs from loaded syntax")
	}

	return src, nil
}

func (a Edit) compare(b Edit) int {
	return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
}

func (r *Result) apply(i int, f *token.File, batch []Edit) error {
	src, err := source(f, r.Files[i])
	if err != nil {
		return err
	}

	var buf bytes.Buffer

	offset := 0

	for j, e := range batch {
		start := f.Offset(e.Start)
		if start < offset || j > 0 && e.Start == e.End && e.Start == batch[j-1].Start {
			return errors.New("overlapping edits")
		}

		buf.Write(src[offset:start])
		r.replacements[e.Start] = token.Pos(r.FSet.Base() + buf.Len())
		buf.WriteString(e.Text)
		offset = f.Offset(e.End)
	}

	buf.Write(src[offset:])

	updated, err := parser.ParseFile(r.FSet, f.Name(), buf.Bytes(), parseMode)
	if err != nil {
		return err
	}

	if !strings.HasSuffix(f.Name(), "_test.go") {
		if err := r.measure(f, r.Files[i], -1); err != nil {
			return err
		}

		after := r.FSet.File(updated.Pos())
		if err := r.measure(after, updated, 1); err != nil {
			return err
		}
	}

	r.Files[i] = updated

	return nil
}

// Call retrieves the typed call at the expected offset within a replacement.
func (p Package) Call(start token.Pos, prefix string) *ast.CallExpr {
	at, ok := p.replacements[start]
	if !ok {
		return nil
	}

	at += token.Pos(len(prefix))

	var call *ast.CallExpr

	file := p.File(at)
	if file == nil {
		return nil
	}

	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil || n.Pos() > at || n.End() <= at {
			return false
		}

		if c, ok := n.(*ast.CallExpr); ok && c.Pos() == at {
			call = c
			return false
		}

		return true
	})

	return call
}

func (r *Result) measure(f *token.File, file *ast.File, sign int) error {
	lines, decisions := &r.BeforeLines, &r.BeforeDecisions
	if sign > 0 {
		lines, decisions = &r.AfterLines, &r.AfterDecisions
	}

	delta := &r.Delta
	// format.Node can add a temporary file when it sorts imports.
	set := token.NewFileSet()
	set.AddExistingFiles(f)

	var buf bytes.Buffer
	if err := format.Node(&buf, set, file); err != nil {
		return err
	}

	for line := range bytes.Lines(buf.Bytes()) {
		if len(bytes.TrimSpace(line)) != 0 {
			*lines++
		}
	}

	delta.Tokens += sign * tokenCount(buf.Bytes())

	delta.Imports += sign * len(file.Imports)
	for n := range ast.Preorder(file) {
		switch v := n.(type) {
		case *ast.CallExpr:
			delta.Calls += sign
			delta.Arguments += sign * len(v.Args)
		case *ast.FuncDecl:
			delta.Functions += sign
			if v.Recv == nil && v.Name.IsExported() {
				r.exports[v.Name.Name] += sign
			}

			delta.Parameters += sign * v.Type.Params.NumFields()
		case *ast.IfStmt,
			*ast.ForStmt,
			*ast.RangeStmt,
			*ast.SwitchStmt,
			*ast.TypeSwitchStmt,
			*ast.SelectStmt:
			*decisions++
		}
	}

	return nil
}

// Do not charge a line break as syntax or count comments as code.
func tokenCount(src []byte) int {
	var lex scanner.Scanner
	lex.Init(token.NewFileSet().AddFile("", -1, len(src)), src, nil, 0)

	count := 0

	for {
		_, tok, lit := lex.Scan()
		if tok == token.EOF {
			return count
		}

		if tok != token.SEMICOLON || lit != "\n" {
			count++
		}
	}
}

type imports map[string]*types.Package

func (deps imports) Import(path string) (*types.Package, error) {
	if pkg := deps[path]; pkg != nil && path != "C" {
		return pkg, nil
	}

	return nil, fmt.Errorf("unsupported import %q", path)
}
