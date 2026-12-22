package rewrite

import (
	"errors"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// Reuse reports a previously verified edit, or returns a callback to
// publish the result only after type checking and validation succeed.
type Reuse func(Proposal) (bool, func())

// Directive marks a declaration with special execution or linkage rules.
func Directive(doc *ast.CommentGroup) bool {
	if doc != nil {
		for _, c := range doc.List {
			if strings.HasPrefix(c.Text, "//go:") || strings.HasPrefix(c.Text, "//export ") {
				return true
			}
		}
	}

	return false
}

// Proposal is one independent change against the original build. Validate
// checks extra conditions on each edited package after resolving all calls.
type Proposal struct {
	Packages []Package
	Edits    map[*types.Package][]Edit
	Importer types.Importer
	Proof    string
	Validate func(Package) bool
}

// Verify measures the edit once. Stop before type checking if there is no
// reduction. A cached proof still needs the current source positions.
func (p Proposal) Verify(reuse Reuse) *observe.Implementation {
	syntax, change, err := p.measure()
	if err != nil || !change.Improves() {
		return nil
	}

	var remember func()

	if reuse != nil {
		var hit bool

		hit, remember = reuse(p)
		if hit {
			return change
		}
	}

	checked, err := checkSet(p.Packages, syntax, p.Importer)
	if err != nil || len(checked) != len(syntax) {
		return nil
	}

	if p.Validate != nil {
		for _, result := range checked {
			if !p.Validate(*result) {
				return nil
			}
		}
	}

	if remember != nil {
		remember()
	}

	return change
}

func (p Proposal) measure() (map[*types.Package]*Package, *observe.Implementation, error) {
	changes := p.changed()
	if len(changes) == 0 || len(changes) != len(p.Edits) {
		return nil, nil, errors.New("need edits for loaded packages")
	}

	syntax := make(map[*types.Package]*Package, len(changes))

	change := &observe.Implementation{
		Proof:       p.Proof,
		Assumptions: []string{"Checked for the selected Go build and loaded source files only."},
	}
	for _, src := range changes {
		result, err := src.rewrite(p.Edits[src.TypesPkg], change)
		if err != nil {
			return nil, nil, err
		}

		syntax[src.TypesPkg] = result
	}

	return syntax, change, nil
}

func (p Proposal) changed() []Package {
	var changed []Package

	for _, original := range p.Packages {
		if len(p.Edits[original.TypesPkg]) > 0 {
			changed = append(changed, original)
		}
	}

	slices.SortFunc(
		changed,
		func(a, b Package) int { return strings.Compare(a.TypesPkg.Path(), b.TypesPkg.Path()) },
	)

	return changed
}

// record adds the original positions and the measured change for one
// package in a checked edit. The new syntax has different byte offsets.
func (m measurement) record(p Package, edits []Edit) {
	for _, name := range slices.Sorted(maps.Keys(m.exports)) {
		qualified := p.TypesPkg.Path() + "." + name
		switch m.exports[name] {
		case 1:
			m.Delta.Introduced = append(m.Delta.Introduced, qualified)
		case -1:
			m.Delta.Retired = append(m.Delta.Retired, qualified)
		}
	}

	for _, edit := range edits {
		m.Edits = append(m.Edits, observe.SourceEdit{
			Package: p.TypesPkg.Path(), From: edit.Start, To: edit.End,
			Start: p.FSet.PositionFor(edit.Start, false).String(),
			End:   p.FSet.PositionFor(edit.End, false).String(),
			Text:  edit.Text,
		})
	}
}

// End is the insertion point past the last declaration and its comments.
func End(file *ast.File) token.Pos {
	end := file.End()
	if n := len(file.Comments); n != 0 {
		end = max(end, file.Comments[n-1].End())
	}

	return end
}

// File returns the compiled file containing the original position.
func (p Package) File(pos token.Pos) *ast.File {
	for _, file := range p.Files {
		if file.FileStart <= pos && pos < file.FileEnd {
			return file
		}
	}

	return nil
}

// Unqualify renders a declaration moved into the package it previously
// imported. Only package selectors resolved by the caller lose their prefix.
func (p Package) Unqualify(start, end token.Pos, selectors []*ast.SelectorExpr) string {
	f := p.FSet.File(start)
	if f == nil || f != p.FSet.File(end) || start >= end {
		return ""
	}

	original := p.File(start)
	if original == nil {
		return ""
	}

	src, err := source(f, original)
	if err != nil {
		return ""
	}

	var code strings.Builder

	for _, sel := range selectors {
		if sel.Pos() < start || sel.End() > end {
			return ""
		}

		code.Write(src[f.Offset(start):f.Offset(sel.Pos())])
		start = sel.Sel.Pos()
	}

	code.Write(src[f.Offset(start):f.Offset(end)])

	return code.String()
}
