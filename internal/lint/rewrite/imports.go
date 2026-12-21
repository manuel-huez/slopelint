package rewrite

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// AddImports inserts existing dependencies into another source file.
// The caller checks that the package names remain visible and unambiguous.
func AddImports(file *ast.File, paths map[string]string) Edit {
	specs := slices.Sorted(maps.Values(paths))
	for i, path := range specs {
		specs[i] = strconv.Quote(path)
	}

	for _, decl := range file.Decls {
		if imp, ok := decl.(*ast.GenDecl); ok && imp.Tok == token.IMPORT && imp.Lparen.IsValid() {
			pos := imp.Lparen + 1
			return Edit{Start: pos, End: pos, Text: "\n\t" + strings.Join(specs, "\n\t") + "\n"}
		}
	}

	pos := file.Name.End()

	return Edit{
		Start: pos,
		End:   pos,
		Text:  "\n\nimport " + strings.Join(specs, "\nimport "),
	}
}

func importPath(spec *ast.ImportSpec) string {
	path, _ := strconv.Unquote(spec.Path.Value)

	return path
}

// Imports reports a production dependency in the selected build.
func (p Package) Imports(path string) bool {
	return retainedImport(p, nil, path, nil)
}

// A redirected call can be the last use of an import in a file. Remove
// the spec only if another production file retains the dependency. This
// keeps the package initialization graph unchanged.
func (p Package) ClearImports(edits []Edit) []Edit {
	byFile := map[*ast.File][]Edit{}

	for _, e := range edits {
		if f := p.File(e.Start); f != nil {
			byFile[f] = append(byFile[f], e)
		}
	}

	for f, batch := range byFile {
		for _, spec := range f.Imports {
			if spec.Doc != nil || spec.Comment != nil || !removedImport(p, f, spec, batch) {
				continue
			}

			if retainedImport(p, f, importPath(spec), byFile) {
				n := importNode(f, spec)
				edits = append(edits, Edit{Start: n.Pos(), End: n.End()})
			}
		}
	}

	return edits
}

func retainedImport(
	p Package,
	edited *ast.File,
	path string,
	changed map[*ast.File][]Edit,
) bool {
	for _, file := range p.Files {
		if file != edited && !strings.HasSuffix(p.FSet.File(file.Pos()).Name(), "_test.go") &&
			slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
				return importPath(spec) == path && !removedImport(p, file, spec, changed[file])
			}) {
			return true
		}
	}

	return false
}

func removedImport(
	p Package,
	file *ast.File,
	spec *ast.ImportSpec,
	edits []Edit,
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

		if !slices.ContainsFunc(edits, func(e Edit) bool {
			return e.Start <= id.Pos() && e.End >= id.End() &&
				!strings.Contains(e.Text, pkg.Name()+".")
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
