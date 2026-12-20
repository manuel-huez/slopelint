package rewrite

import (
	"go/ast"
	"go/token"
	"go/types"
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

// Verify measures the exact sources of a successful proof. Even on a
// cache hit no proposed source text or position is loaded from disk.
func (p Proposal) Verify(reuse Reuse) *observe.Implementation {
	var (
		hit      bool
		remember func()
	)
	if reuse != nil {
		hit, remember = reuse(p)
	}

	changed := p.changed()
	if len(changed) == 0 || len(changed) != len(p.Edits) {
		return nil
	}

	results, err := p.results(changed, hit)
	if err != nil || len(results) != len(changed) {
		return nil
	}

	change := &observe.Implementation{
		Proof:       p.Proof,
		Assumptions: []string{"Checked for the selected Go build and loaded source files only."},
	}

	for i, original := range changed {
		result := results[i]
		if !hit && p.Validate != nil && !p.Validate(result.Package) {
			return nil
		}

		original.record(change, p.Edits[original.TypesPkg], result)
	}

	if remember != nil {
		remember()
	}

	return change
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

func (p Proposal) results(changed []Package, hit bool) ([]*Result, error) {
	if !hit {
		return CheckSet(p.Packages, p.Edits, p.Importer)
	}

	results := make([]*Result, len(changed))
	for i, original := range changed {
		r, err := original.Measure(p.Edits[original.TypesPkg])
		if err != nil {
			return nil, err
		}

		results[i] = r
	}

	return results, nil
}

// record adds the original positions and the measured change for one
// package in a checked edit. The new syntax has different byte offsets.
func (p Package) record(change *observe.Implementation, edits []Edit, next *Result) {
	change.BeforeLines += next.BeforeLines
	change.AfterLines += next.AfterLines
	change.Before += next.BeforeDecisions

	change.After += next.AfterDecisions
	for _, edit := range edits {
		change.Edits = append(change.Edits, observe.SourceEdit{
			Package: p.TypesPkg.Path(), From: edit.Start, To: edit.End,
			Start: p.FSet.PositionFor(edit.Start, false).String(),
			End:   p.FSet.PositionFor(edit.End, false).String(),
			Text:  edit.Text,
		})
	}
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
