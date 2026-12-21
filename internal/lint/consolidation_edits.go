package lint

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
	"github.com/manuel-huez/slopelint/internal/lint/smells"
)

// Mutually exclusive alternatives are always checked against the same
// original program. No interaction between two suggestions is assumed.
type editIndex struct {
	reuse    rewrite.Reuse
	external types.Importer
	packages []rewrite.Package
	byPath   map[string]rewrite.Package
	bySet    map[*token.FileSet]rewrite.Package
	owners   map[ast.Decl]rewrite.Package
	at       map[token.Position]ast.Decl
}

func indexEdits(pkgs []*smells.Package, load *packageLoadContext, reuse rewrite.Reuse) *editIndex {
	x := &editIndex{
		reuse:  reuse,
		byPath: make(map[string]rewrite.Package),
		bySet:  make(map[*token.FileSet]rewrite.Package),
		owners: make(map[ast.Decl]rewrite.Package),
		at:     make(map[token.Position]ast.Decl),
	}

	if load != nil {
		x.external = load.importer(token.NewFileSet(), nil)
	}

	for _, pkg := range pkgs {
		p := rewrite.Package{
			FSet:      pkg.FSet,
			Files:     pkg.CompiledFiles,
			TypesPkg:  pkg.TypesPkg,
			TypesInfo: pkg.TypesInfo,
			Excluded:  pkg.Excluded,
		}
		x.byPath[p.TypesPkg.Path()] = p
		x.bySet[p.FSet] = p

		x.packages = append(x.packages, p)

		for _, decl := range pkg.ProductionDecls {
			_, _, pos := deletionTarget(decl)
			if !pos.IsValid() {
				continue
			}

			x.owners[decl] = p
			x.at[p.FSet.PositionFor(pos, false)] = decl
		}
	}

	return x
}

// Match the reachability graph's positions. Leave methods, initializers,
// iota groups and multi-name declarations intact. A method can hide a
// promoted method only in one build, and a var can run code at init time.
func deletionTarget(decl ast.Decl) (*ast.Ident, *ast.CommentGroup, token.Pos) {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil {
			return d.Name, d.Doc, d.Pos()
		}
	case *ast.GenDecl:
		if len(d.Specs) != 1 || d.Lparen.IsValid() {
			break
		}

		switch spec := d.Specs[0].(type) {
		case *ast.TypeSpec:
			return spec.Name, d.Doc, spec.Pos()
		case *ast.ValueSpec:
			if d.Tok == token.CONST && len(spec.Names) == 1 {
				return spec.Names[0], d.Doc, spec.Pos()
			}
		}
	}

	return nil, nil, token.NoPos
}

type sourceChanges map[*types.Package][]rewrite.Edit

func (c sourceChanges) replace(p rewrite.Package, n ast.Node, text string) {
	c[p.TypesPkg] = append(c[p.TypesPkg], rewrite.Edit{Start: n.Pos(), End: n.End(), Text: text})
}

func (c sourceChanges) remove(p rewrite.Package, d ast.Decl) bool {
	name, doc, _ := deletionTarget(d)

	if name == nil || p.Excluded[p.TypesInfo.Defs[name]] || rewrite.Directive(doc) ||
		types.Universe.Lookup(name.Name) != nil {
		return false
	}

	start := d.Pos()
	if doc != nil {
		start = doc.Pos()
	}

	c[p.TypesPkg] = append(c[p.TypesPkg], rewrite.Edit{Start: start, End: d.End()})

	return true
}

func (x *editIndex) verifyMerges(
	plans []smells.Plan, options, chosen []deadcode.Merge,
) {
	for i := range chosen {
		a, b := options[i], options[i+len(chosen)]
		if a.MoveTo != nil && b.MoveTo == nil {
			a, b = b, a
		}

		for _, m := range []deadcode.Merge{a, b} {
			if m.Impact == nil {
				continue
			}

			if change := x.redirect(m); change != nil {
				plans[i].Proposal.Implementation = change
				chosen[i] = m

				break
			}
		}
	}
}

// Several proposals may append new declarations to the same file.
// Combine those insertions in proposal order. The usual overlap and
// name checks still apply to the rest of the batch.
func (c sourceChanges) include(p rewrite.Package, edit observe.SourceEdit) {
	batch := c[p.TypesPkg]
	if edit.From == edit.To && rewrite.End(p.File(edit.From-1)) == edit.From {
		for i, prev := range batch {
			if prev.Start == edit.From && prev.End == edit.From {
				batch[i].Text += edit.Text
				return
			}
		}
	}

	c[p.TypesPkg] = append(batch, rewrite.Edit{Start: edit.From, End: edit.To, Text: edit.Text})
}

// Do not sum independent forecasts. Overlapping ranges, helper collisions
// and incompatible edits prevent a joint line count.
func (x *editIndex) combined(report *observe.Report) {
	changes := make(sourceChanges)
	count := 0
	edits := 0

	for _, p := range report.Consolidations {
		if p.Implementation == nil {
			continue
		}

		count++

		edits += len(p.Implementation.Edits)
		for _, e := range p.Implementation.Edits {
			changes.include(x.byPath[e.Package], e)
		}
	}

	if count <= 1 {
		return
	}

	if result := x.check(
		changes,
		"Check all proposed implementations together",
	); result != nil {
		report.Combined = &observe.Combined{
			Proposals: count, EditCount: edits, Measured: result.Measured,
		}
	}
}

func (x *editIndex) redirect(m deadcode.Merge) *observe.Implementation {
	c := make(sourceChanges)

	p, ok := x.owners[m.Drop]
	if !ok || !c.remove(p, m.Drop) || m.MoveTo != nil && !x.move(c, m) {
		return nil
	}

	if !x.redirectCalls(c, m) {
		return nil
	}

	for pkg := range c {
		c[pkg] = x.byPath[pkg.Path()].ClearImports(c[pkg])
	}

	change := x.check(
		c,
		"All direct references resolve to the equivalent implementation. The changed packages and their callers type-check.",
	)
	if change != nil {
		change.Assumptions = append(
			change.Assumptions,
			"All callers must be in the analyzed build.",
		)
	}

	return change
}

func (x *editIndex) redirectCalls(c sourceChanges, m deadcode.Merge) bool {
	if m.Name != m.Keep.Name.Name {
		p, ok := x.owners[m.Keep]
		if !ok || !p.Expose(m.Keep, m.Name, c) {
			return false
		}
	}

	imported := make(rewrite.CallImports)

	for _, call := range m.Calls {
		caller, ok := x.bySet[call.Files]
		if !ok || !imported.Ensure(caller, call.Syntax.Fun.Pos(), call.Callee, c) {
			return false
		}

		c.replace(caller, call.Syntax.Fun, call.Callee.Name)
	}

	for _, unused := range m.Impact.Unused {
		if decl := x.at[unused.Start]; decl != nil && !c.remove(x.owners[decl], decl) {
			return false
		}
	}

	return true
}

func (x *editIndex) check(c sourceChanges, proof string) *observe.Implementation {
	return rewrite.Proposal{
		Packages: x.packages,
		Edits:    c,
		Importer: x.external,
		Proof:    proof,
	}.Verify(
		x.reuse,
	)
}
