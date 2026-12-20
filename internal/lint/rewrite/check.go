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
	"go/token"
	"go/types"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Package includes all files from one compilation, including any test files.
type Package struct {
	FSet      *token.FileSet
	Files     []*ast.File
	TypesPkg  *types.Package
	TypesInfo *types.Info
	// Input objects whose linkage or definition depends on the build.
	Excluded map[types.Object]bool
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
}

// Measure reparses edits without checking types. Use it to recount an already
// verified rewrite. Its result has nil TypesPkg and TypesInfo.
func (p Package) Measure(edits []Edit) (*Result, error) {
	if p.FSet == nil || len(edits) == 0 {
		return nil, errors.New("need a file set and edits")
	}

	changes, err := p.group(edits)
	if err != nil {
		return nil, err
	}

	r := new(Result)
	r.FSet = token.NewFileSet()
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
			path, _ := strconv.Unquote(spec.Path.Value)
			imported[dependency{path, test}] = true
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

func (r *Result) apply(i int, f *token.File, batch []Edit) error {
	src, err := source(f, r.Files[i])
	if err != nil {
		return err
	}

	slices.SortFunc(batch, func(a, b Edit) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})

	var buf bytes.Buffer

	offset := 0

	for j, e := range batch {
		start := f.Offset(e.Start)
		if start < offset || j > 0 && e.Start == e.End && e.Start == batch[j-1].Start {
			return errors.New("overlapping edits")
		}

		buf.Write(src[offset:start])
		buf.WriteString(e.Text)
		offset = f.Offset(e.End)
	}

	buf.Write(src[offset:])

	updated, err := parser.ParseFile(r.FSet, f.Name(), buf.Bytes(), parseMode)
	if err != nil {
		return err
	}

	if !strings.HasSuffix(f.Name(), "_test.go") {
		if err := measure(f, r.Files[i], &r.BeforeLines, &r.BeforeDecisions); err != nil {
			return err
		}

		after := r.FSet.File(updated.Pos())
		if err := measure(after, updated, &r.AfterLines, &r.AfterDecisions); err != nil {
			return err
		}
	}

	r.Files[i] = updated

	return nil
}

func measure(f *token.File, file *ast.File, lines, decisions *int) error {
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

	for n := range ast.Preorder(file) {
		switch n.(type) {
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

type imports map[string]*types.Package

func (deps imports) Import(path string) (*types.Package, error) {
	if pkg := deps[path]; pkg != nil && path != "C" {
		return pkg, nil
	}

	return nil, fmt.Errorf("unsupported import %q", path)
}
