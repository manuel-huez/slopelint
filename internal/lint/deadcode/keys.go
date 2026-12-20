package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
)

func (l *packageLinter) deadCodeIgnoredIdentPositions() map[token.Pos]struct{} {
	ignored := make(map[token.Pos]struct{})

	l.forEachProductionFunc(func(fn *ast.FuncDecl) {
		if fn.Recv == nil {
			return
		}

		for _, field := range fn.Recv.List {
			ast.Inspect(field.Type, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if ok && ident != nil {
					ignored[ident.Pos()] = struct{}{}
				}

				return true
			})
		}
	})

	return ignored
}

func canonicalDeadCodeObject(obj types.Object) types.Object {
	if fn, ok := obj.(*types.Func); ok && fn != nil {
		return fn.Origin()
	}

	return obj
}

func deadCodeObjectKey(obj types.Object) string {
	obj = canonicalDeadCodeObject(obj)
	if obj == nil {
		return ""
	}

	pkgPath := ""
	if obj.Pkg() != nil {
		pkgPath = obj.Pkg().Path()
	}

	switch obj := obj.(type) {
	case *types.Func:
		return pkgPath + "|func|" + obj.FullName()
	case *types.TypeName:
		if !isPackageLevelDeadCodeObject(obj) {
			return ""
		}

		return pkgPath + "|type|" + obj.Name()
	case *types.Var:
		if obj.IsField() {
			return ""
		}

		if !isPackageLevelDeadCodeObject(obj) {
			return ""
		}

		return pkgPath + "|var|" + obj.Name()
	case *types.Const:
		if !isPackageLevelDeadCodeObject(obj) {
			return ""
		}

		return pkgPath + "|const|" + obj.Name()
	default:
		return pkgPath + "|" + obj.Id()
	}
}

func isPackageLevelDeadCodeObject(obj types.Object) bool {
	return obj != nil &&
		obj.Pkg() != nil &&
		obj.Parent() == obj.Pkg().Scope()
}

func deadCodeStructFieldKeyFromNamed(named *types.Named, fieldName string) string {
	if named == nil {
		return ""
	}

	// A block-local type can shadow a package type with the same fields.
	owner := named.Origin().Obj()
	if !isPackageLevelDeadCodeObject(owner) {
		return ""
	}

	return deadCodeStructFieldKey(owner.Pkg().Path(), owner.Name(), fieldName)
}

func deadCodeStructFieldKey(pkgPath string, typeName string, fieldName string) string {
	if pkgPath == "" || typeName == "" || fieldName == "" || fieldName == "_" {
		return ""
	}

	return pkgPath + "|field|" + typeName + "." + fieldName
}

func namedDeadCodeType(typ types.Type) *types.Named {
	typ = dereferenceDeadCodeType(typ)
	if typ == nil {
		return nil
	}

	named, _ := types.Unalias(typ).(*types.Named)

	return named
}

func deadCodeFuncReceiver(fn *types.Func) *types.Named {
	if fn == nil {
		return nil
	}

	sig, _ := fn.Type().(*types.Signature)
	if sig == nil || sig.Recv() == nil {
		return nil
	}

	return namedDeadCodeType(sig.Recv().Type())
}

func deadCodeStructType(typ types.Type) *types.Struct {
	typ = dereferenceDeadCodeType(typ)
	if typ == nil {
		return nil
	}

	if named, ok := types.Unalias(typ).(*types.Named); ok {
		typ = named.Underlying()
	}

	structType, _ := types.Unalias(typ).Underlying().(*types.Struct)

	return structType
}

func dereferenceDeadCodeType(typ types.Type) types.Type {
	if typ == nil {
		return nil
	}

	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		return types.Unalias(ptr.Elem())
	}

	return typ
}

// Field records the declaration and explicit writes to one named field.
// Aliases and whole-value writes prevent a closed set of assignments.
type Field struct {
	Pkg      *Package
	Node     *ast.Field
	Pos      token.Pos
	Name     string
	Owner    types.Type
	Indirect bool
	Sites    []Write
}

type Write struct {
	Pkg       *Package
	Func      *ast.FuncDecl
	Selector  *ast.SelectorExpr
	Value     ast.Expr
	Caller    string
	InClosure bool
	Test      bool
}

func (g *deadCodeGraph) field(key string) (Field, string) {
	decl := g.candidates[key]
	node, ok := decl.node.(*ast.Field)

	owner := g.candidates[decl.owner].obj
	if !ok || owner == nil {
		return Field{}, ""
	}

	return Field{
		Pkg:   decl.pkg,
		Node:  node,
		Pos:   decl.pos,
		Name:  decl.name,
		Owner: owner.Type(),
	}, decl.owner
}

// Fields visits evaluated production writes and test references.
func (p *Program) Fields(yield func(string, Field) bool) {
	for key, sites := range p.scan.sites {
		f, owner := p.graph.field(key)
		if owner == "" {
			continue
		}

		_, f.Indirect = p.scan.writeAll[owner]
		p.collectWrites(&f, sites)

		if len(f.Sites) > 0 && !yield(key, f) {
			return
		}
	}
}

func (p *Program) collectWrites(f *Field, sites []fieldSite) {
	for _, s := range sites {
		if s.unevaluated || s.use&fieldAssign == 0 && !s.test {
			continue
		}

		if !s.test && s.fn != nil && p.graph.liveFunction(s) == "" {
			continue
		}

		f.Sites = append(
			f.Sites,
			Write{Pkg: s.pkg, Func: s.fn, Caller: s.callerName(), Selector: s.sel,
				Value: s.writtenValue(), InClosure: s.inClosure, Test: s.test},
		)
	}
}

func (site fieldSite) writtenValue() ast.Expr {
	if site.literal != nil {
		return site.literal
	}

	if stmt := site.stmt; stmt != nil && len(stmt.Lhs) == len(stmt.Rhs) {
		for i, lhs := range stmt.Lhs {
			if ast.Unparen(lhs) == site.sel {
				return stmt.Rhs[i]
			}
		}
	}

	return nil
}

// FieldKey resolves a field selected by index in either syntax or SSA.
func FieldKey(t types.Type, path []int) string {
	owner := structFieldOwner(t, path)
	if owner == nil {
		return ""
	}

	record := deadCodeStructType(owner)

	return deadCodeStructFieldKeyFromNamed(owner, record.Field(path[len(path)-1]).Name())
}

func ReadOnlyField(info *types.Info, sel *ast.SelectorExpr, stack []ast.Node) bool {
	use, _ := selectorUse(info, sel, stack)
	return use == fieldRead
}
