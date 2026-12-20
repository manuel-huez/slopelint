package lint

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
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
		c[dst.TypesPkg] = append(c[dst.TypesPkg], group.addImports(file))
	}

	// Insert after the last declaration, past any trailing comment on it.
	pos := file.End()
	if n := len(file.Comments); n != 0 {
		pos = max(pos, file.Comments[n-1].End())
	}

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
		!retainedImport(r.to, nil, strconv.Quote(path), nil) {
		return false
	}

	r.imports[name] = path

	return true
}

func (r *relocation) addImports(file *ast.File) rewrite.Edit {
	specs := slices.Sorted(maps.Values(r.imports))
	for i, path := range specs {
		specs[i] = strconv.Quote(path)
	}

	for _, decl := range file.Decls {
		if imp, ok := decl.(*ast.GenDecl); ok && imp.Tok == token.IMPORT && imp.Lparen.IsValid() {
			pos := imp.Lparen + 1
			return rewrite.Edit{Start: pos, End: pos, Text: "\n\t" + strings.Join(specs, "\n\t")}
		}
	}

	pos := file.Name.End()

	return rewrite.Edit{
		Start: pos,
		End:   pos,
		Text:  "\n\nimport " + strings.Join(specs, "\nimport "),
	}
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

// A redirected call can be the last use of an import in a file. Remove
// the spec only if another production file retains the dependency. This
// keeps the package initialization graph unchanged.
func (c sourceChanges) clearImports(p rewrite.Package) {
	byFile := map[*ast.File][]rewrite.Edit{}

	for _, e := range c[p.TypesPkg] {
		if f := p.File(e.Start); f != nil {
			byFile[f] = append(byFile[f], e)
		}
	}

	for f, batch := range byFile {
		for _, spec := range f.Imports {
			if spec.Doc != nil || spec.Comment != nil || !removedImport(p, f, spec, batch) {
				continue
			}

			if retainedImport(p, f, spec.Path.Value, byFile) {
				c.replace(p, importNode(f, spec), "")
			}
		}
	}
}

func retainedImport(
	p rewrite.Package,
	edited *ast.File,
	path string,
	changed map[*ast.File][]rewrite.Edit,
) bool {
	for _, file := range p.Files {
		if file != edited && !strings.HasSuffix(p.FSet.File(file.Pos()).Name(), "_test.go") &&
			slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
				return spec.Path.Value == path && !removedImport(p, file, spec, changed[file])
			}) {
			return true
		}
	}

	return false
}

func removedImport(
	p rewrite.Package,
	file *ast.File,
	spec *ast.ImportSpec,
	edits []rewrite.Edit,
) bool {
	if len(edits) == 0 {
		return false
	}

	pkg := p.TypesInfo.PkgNameOf(spec)
	if pkg == nil || pkg.Name() == "." || pkg.Name() == "_" {
		return false
	}

	used := false

	for n := range ast.Preorder(file) {
		id, ok := n.(*ast.Ident)
		if !ok || p.TypesInfo.Uses[id] != pkg {
			continue
		}

		used = true

		if !slices.ContainsFunc(edits, func(e rewrite.Edit) bool {
			return e.Start <= id.Pos() && e.End >= id.End() &&
				!strings.HasPrefix(e.Text, pkg.Name()+".")
		}) {
			return false
		}
	}

	return used
}

// A single import includes the keyword. A grouped spec does not.
func importNode(file *ast.File, spec *ast.ImportSpec) ast.Node {
	for _, decl := range file.Decls {
		imp, ok := decl.(*ast.GenDecl)
		if ok && imp.Tok == token.IMPORT && len(imp.Specs) == 1 && imp.Specs[0] == spec {
			return imp
		}
	}

	return spec
}
