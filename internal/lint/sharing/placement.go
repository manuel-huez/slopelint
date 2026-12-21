package sharing

import (
	"go/ast"

	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
	"golang.org/x/tools/go/types/typeutil"
)

// A replacement evaluates only values already available at the site.
type replacement struct {
	Site
	pkg       *rewrite.Package
	prefix    string
	arguments []string
	result    types.Type
}

// An existing function can be made visible to callers in other packages.
// A new function is inserted only in the package that declares its type.
type destination struct {
	pkg         *rewrite.Package
	name        string
	existing    *ast.FuncDecl
	file        *ast.File
	declaration string
}

func (x *index) replace(dst destination, uses []replacement, proof string) (Match, bool) {
	if !ast.IsExported(dst.name) &&
		slices.ContainsFunc(uses, func(v replacement) bool { return v.pkg != dst.pkg }) {
		dst.name = rewrite.PublicName(dst.name)
		if !ast.IsExported(dst.name) {
			return Match{}, false
		}
	}

	edits := make(map[*types.Package][]rewrite.Edit)

	m := Match{Name: dst.name, Action: "Reuse"}
	if dst.existing != nil {
		m.Members = append(m.Members, Site{Decl: dst.existing})
		if dst.name != dst.existing.Name.Name && !dst.pkg.Expose(dst.existing, dst.name, edits) {
			return Match{}, false
		}
	} else {
		m.priority = construction
		m.Action = "Construct the repeated value with"

		if !dst.insert(edits) {
			return Match{}, false
		}
	}

	if !dst.calls(uses, edits, &m) || !x.reserve(dst.pkg.TypesPkg) {
		return Match{}, false
	}

	for pkg, batch := range edits {
		edits[pkg] = x.pkgs[pkg.Path()].ClearImports(batch)
	}

	proposal := rewrite.Proposal{
		Proof:    proof,
		Edits:    edits,
		Packages: x.Packages,
		Importer: x.Importer,
		Validate: dst.verify(uses),
	}

	m.Change = proposal.Verify(x.Reuse)
	if m.Change == nil {
		return Match{}, false
	}

	m.Change.Assumptions = append(
		m.Change.Assumptions,
		"Review package visibility and callers outside this build. Calls must not depend on stack frames or caller identity.",
	)

	return m, true
}

func (d destination) verify(uses []replacement) func(rewrite.Package) bool {
	return func(p rewrite.Package) bool {
		for _, u := range uses {
			if u.pkg.TypesPkg.Path() == p.TypesPkg.Path() && !u.bound(p, d) {
				return false
			}
		}

		return true
	}
}

// Even a successful type check can silently box an argument into an
// interface or resolve a call to a different declaration.
func (v replacement) bound(p rewrite.Package, d destination) bool {
	c := p.Call(v.Start, v.prefix)
	if c == nil {
		return false
	}

	f, ok := typeutil.Callee(p.TypesInfo, c).(*types.Func)
	if !ok || f.Pkg() == nil || f.Pkg().Path() != d.pkg.TypesPkg.Path() ||
		f.Parent() != f.Pkg().Scope() ||
		f.Name() != d.name {
		return false
	}

	sig, ok := p.TypesInfo.TypeOf(c.Fun).(*types.Signature)
	if !ok || sig.Params().Len() != len(c.Args) || !v.matchesResult(sig) {
		return false
	}

	for i, arg := range c.Args {
		if !types.Identical(p.TypesInfo.TypeOf(arg), sig.Params().At(i).Type()) {
			return false
		}
	}

	return true
}

func (v replacement) matchesResult(sig *types.Signature) bool {
	if v.result == nil {
		return sig.Results().Len() == 0
	}

	return sig.Results().Len() == 1 && sameType(sig.Results().At(0).Type(), v.result)
}

func (d destination) insert(edits map[*types.Package][]rewrite.Edit) bool {
	if d.pkg.TypesPkg.Scope().Lookup(d.name) != nil || d.file == nil || ast.IsGenerated(d.file) {
		return false
	}

	code := formatted("func " + d.name + d.declaration)
	if code == "" {
		return false
	}

	at := rewrite.End(d.file)
	edits[d.pkg.TypesPkg] = []rewrite.Edit{{Start: at, End: at, Text: "\n\n" + code}}

	return true
}

func (d destination) calls(
	uses []replacement,
	edits map[*types.Package][]rewrite.Edit,
	m *Match,
) bool {
	imported := make(rewrite.CallImports)

	for _, v := range uses {
		p := v.pkg

		ref := rewrite.ReferenceAt(p.TypesPkg, v.Start, d.pkg.TypesPkg, d.name)
		if !imported.Ensure(*p, v.Start, ref, edits) {
			return false
		}

		text := v.prefix + ref.Name + "(" + strings.Join(v.arguments, ", ") + ")"
		edits[p.TypesPkg] = append(
			edits[p.TypesPkg],
			rewrite.Edit{Start: v.Start, End: v.End, Text: text},
		)
		m.Members = append(m.Members, v.Site)
		f := p.FSet.File(v.Start)
		m.Repeated += f.Line(v.End-1) - f.Line(v.Start) + 1
	}

	return true
}
