package rewrite

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// PublicName keeps the original spelling apart from its first rune.
func PublicName(name string) string {
	first, n := utf8.DecodeRuneInString(name)

	return string(unicode.ToUpper(first)) + name[n:]
}

// Expose updates a private declaration and all of its direct references.
// A function value can escape to a caller whose use is unknown.
func (p Package) Expose(fn *ast.FuncDecl, name string, edits map[*types.Package][]Edit) bool {
	if p.TypesPkg.Scope().Lookup(name) != nil || fn.Doc != nil {
		return false
	}

	obj := p.TypesInfo.Defs[fn.Name]
	calls := map[*ast.Ident]bool{}

	for _, f := range p.Files {
		for n := range ast.Preorder(f) {
			if c, ok := n.(*ast.CallExpr); ok {
				if id := astutil.CalleeIdent(c.Fun); id != nil && p.TypesInfo.Uses[id] == obj {
					calls[id] = true
				}
			}
		}
	}

	for id, used := range p.TypesInfo.Uses {
		if used != obj {
			continue
		}

		if !calls[id] || !Visible(p.TypesPkg, id.Pos(), name, nil) {
			return false
		}

		edits[p.TypesPkg] = append(
			edits[p.TypesPkg],
			Edit{Start: id.Pos(), End: id.End(), Text: name},
		)
	}

	edits[p.TypesPkg] = append(
		edits[p.TypesPkg],
		Edit{Start: fn.Name.Pos(), End: fn.Name.End(), Text: name},
	)

	return true
}

// Visible tests the binding at the original call, including local shadowing.
// A nil binding means that a proposed name must still be free.
func Visible(p *types.Package, pos token.Pos, name string, want types.Object) bool {
	scope := p.Scope().Innermost(pos)
	if scope == nil {
		return false
	}

	_, obj := scope.LookupParent(name, pos)

	return obj == want
}

// Reference is the spelling at this call and any file import it needs.
type Reference struct {
	Name       string
	dependency *types.Package
}

// ReferenceAt uses the file's actual qualifier. A new import is possible
// only if the caller already depends on the package.
func ReferenceAt(
	caller *types.Package,
	pos token.Pos,
	target *types.Package,
	name string,
) Reference {
	if caller.Path() == target.Path() {
		if Visible(caller, pos, name, caller.Scope().Lookup(name)) {
			return Reference{Name: name}
		}

		return Reference{}
	}

	if !ast.IsExported(name) {
		return Reference{}
	}

	scope := caller.Scope().Innermost(pos)
	if scope == nil {
		return Reference{}
	}

	if ref, found := importedReference(scope, caller, target, name, pos); found {
		return ref
	}

	if !slices.ContainsFunc(
		caller.Imports(),
		func(used *types.Package) bool { return used.Path() == target.Path() },
	) ||
		!Visible(caller, pos, target.Name(), nil) {
		return Reference{}
	}

	return Reference{Name: target.Name() + "." + name, dependency: target}
}

func importedReference(
	scope *types.Scope,
	caller, target *types.Package,
	name string,
	pos token.Pos,
) (Reference, bool) {
	file := scope
	for file.Parent() != nil && file.Parent() != caller.Scope() {
		file = file.Parent()
	}

	// A dot import already binds the function without a qualifier.
	if fn, ok := file.Lookup(name).(*types.Func); ok && fn.Pkg() != nil &&
		fn.Pkg().Path() == target.Path() {
		if _, obj := scope.LookupParent(name, pos); obj == fn {
			return Reference{Name: name}, true
		}

		return Reference{}, true
	}

	for _, alias := range file.Names() {
		imp, ok := file.Lookup(alias).(*types.PkgName)
		if !ok || imp.Imported().Path() != target.Path() {
			continue
		}

		if _, obj := scope.LookupParent(alias, pos); obj == imp {
			return Reference{Name: alias + "." + name}, true
		}

		return Reference{}, true
	}

	return Reference{}, false
}

// CallImports adds a dependency once per file for one target.
type CallImports map[*ast.File]bool

func (seen CallImports) Ensure(
	p Package,
	at token.Pos,
	ref Reference,
	edits map[*types.Package][]Edit,
) bool {
	if ref.Name == "" {
		return false
	}

	if dep := ref.dependency; dep != nil {
		f := p.File(at)
		if f == nil || !p.Imports(dep.Path()) {
			return false
		}

		if !seen[f] {
			edits[p.TypesPkg] = append(
				edits[p.TypesPkg],
				AddImports(f, map[string]string{dep.Name(): dep.Path()}),
			)
			seen[f] = true
		}
	}

	return true
}
