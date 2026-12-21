package lint

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// Move a whole implementation to the package of its input and result.
// Do not invent a new import edge. Keep qualified dependencies bound to
// the same packages, and reject shadowing when removing a qualifier.
func (x *editIndex) move(c sourceChanges, m deadcode.Merge) bool {
	src := x.owners[m.Keep]

	dst, ok := x.byPath[m.MoveTo.Pkg().Path()]
	if !ok || dst.TypesPkg.Scope().Lookup(m.Keep.Name.Name) != nil {
		return false
	}

	typ := dst.TypesPkg.Scope().Lookup(m.MoveTo.Name())
	if typ == nil {
		return false
	}

	file := methodOwner(dst, typ)
	if file == nil || len(file.Decls) == 0 {
		return false
	}

	group := relocation{
		from:    src,
		to:      dst,
		version: dst.TypesInfo.FileVersions[file],
		scope:   dst.TypesPkg.Scope().Innermost(file.Name.Pos()),
		todo:    []*ast.FuncDecl{m.Keep},
		names:   map[string]bool{m.Keep.Name.Name: true},
		imports: make(map[string]string),
	}
	if group.scope == nil {
		return false
	}

	var code strings.Builder

	for len(group.todo) > 0 {
		fn := group.todo[0]
		group.todo = group.todo[1:]

		if !c.remove(src, fn) {
			return false
		}

		start := c[src.TypesPkg][len(c[src.TypesPkg])-1].Start

		text := group.declaration(fn, start)
		if text == "" {
			return false
		}

		code.WriteString("\n\n")
		code.WriteString(text)
	}

	if len(group.imports) != 0 {
		c[dst.TypesPkg] = append(c[dst.TypesPkg], rewrite.AddImports(file, group.imports))
	}

	// Insert after the last declaration, past any trailing comment on it.
	pos := rewrite.End(file)

	c[dst.TypesPkg] = append(
		c[dst.TypesPkg],
		rewrite.Edit{Start: pos, End: pos, Text: code.String()},
	)

	return true
}

// Prefer the file implementing the named type over a file that merely
// declares it. Ignore generated methods and in-package tests.
func methodOwner(dst rewrite.Package, typ types.Object) *ast.File {
	file := dst.File(typ.Pos())

	t, ok := typ.Type().(*types.Named)
	if !ok {
		return file
	}

	counts := make(map[*ast.File]int)

	for method := range t.Methods() {
		f := dst.File(method.Pos())
		if f == nil || dst.Excluded[method] || ast.IsGenerated(f) ||
			strings.HasSuffix(dst.FSet.File(f.Pos()).Name(), "_test.go") {
			continue
		}

		counts[f]++
	}

	for _, f := range dst.Files {
		if counts[f] > counts[file] {
			file = f
		}
	}

	if file == nil || ast.IsGenerated(file) {
		return nil
	}

	return file
}

type relocation struct {
	version  string
	from, to rewrite.Package
	scope    *types.Scope
	todo     []*ast.FuncDecl
	names    map[string]bool
	imports  map[string]string
}

func (r *relocation) declaration(fn *ast.FuncDecl, start token.Pos) string {
	if !r.supported(fn) {
		return ""
	}

	var qualifiers []*ast.SelectorExpr

	for n := range ast.Preorder(fn) {
		switch expr := n.(type) {
		case *ast.SelectorExpr:
			id, ok := expr.X.(*ast.Ident)
			if !ok {
				continue
			}

			pkg, ok := r.from.TypesInfo.Uses[id].(*types.PkgName)
			if !ok || pkg.Imported().Path() != r.to.TypesPkg.Path() {
				continue
			}

			if !r.canUnqualify(expr) {
				return ""
			}

			qualifiers = append(qualifiers, expr)
		case *ast.Ident:
			if !r.bound(r.from.TypesInfo.Uses[expr]) {
				return ""
			}
		case *ast.GoStmt, *ast.DeferStmt, *ast.TypeSpec, *ast.StructType, *ast.InterfaceType:
			return ""
		}
	}

	return r.from.Unqualify(start, fn.End(), qualifiers)
}

// A dot import or an anonymous type with private fields can change
// identity after a move even when the edited program type-checks.
func (r *relocation) supported(fn *ast.FuncDecl) bool {
	file := r.from.File(fn.Pos())

	return file != nil && r.from.TypesInfo.FileVersions[file] == r.version &&
		!slices.ContainsFunc(
			file.Imports,
			func(spec *ast.ImportSpec) bool { return spec.Name != nil && spec.Name.Name == "." },
		)
}

func (r *relocation) canUnqualify(sel *ast.SelectorExpr) bool {
	name := sel.Sel.Name

	scope := r.from.TypesPkg.Scope().Innermost(sel.Pos())
	if scope == nil || r.scope.Lookup(name) != nil {
		return false
	}

	_, obj := scope.LookupParent(name, sel.Pos())

	return obj == nil || obj.Parent() == types.Universe
}

func (r *relocation) bound(obj types.Object) bool {
	if obj == nil {
		return true
	}

	if pkg, ok := obj.(*types.PkgName); ok {
		if pkg.Imported().Path() == r.to.TypesPkg.Path() {
			return true
		}

		return r.importName(pkg)
	}

	if obj.Parent() == types.Universe {
		_, there := r.scope.LookupParent(obj.Name(), token.NoPos)
		return obj == there
	}

	if obj.Pkg() != r.from.TypesPkg || obj.Parent() != r.from.TypesPkg.Scope() {
		return true
	}

	helper, ok := obj.(*types.Func)

	return ok && r.include(helper)
}

// The dependency must already be in this production package. An extra
// file-level import may not hide a different meaning of the same name.
func (r *relocation) importName(pkg *types.PkgName) bool {
	name, path := pkg.Name(), pkg.Imported().Path()
	if _, obj := r.scope.LookupParent(name, token.NoPos); obj != nil {
		dest, ok := obj.(*types.PkgName)
		return ok && dest.Imported().Path() == path
	}

	if added, ok := r.imports[name]; ok {
		return added == path
	}

	if name != pkg.Imported().Name() || r.names[name] ||
		!r.to.Imports(path) {
		return false
	}

	r.imports[name] = path

	return true
}

// A private comparator or predicate moves with the algorithm. Its deletion
// has to compile too, so another user of that helper disqualifies the move.
func (r *relocation) include(helper *types.Func) bool {
	const maxDeclarations = 8

	if r.names[helper.Name()] {
		return true
	}

	if helper.Exported() || len(r.names) >= maxDeclarations ||
		r.to.TypesPkg.Scope().Lookup(helper.Name()) != nil ||
		r.scope.Lookup(helper.Name()) != nil {
		return false
	}

	file := r.from.File(helper.Pos())
	if file == nil {
		return false
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Body != nil && r.from.TypesInfo.Defs[fn.Name] == helper {
			r.names[helper.Name()] = true
			r.todo = append(r.todo, fn)

			return true
		}
	}

	return false
}
