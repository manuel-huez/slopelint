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
	Indirect bool
	Sites    []Write
}

type Write struct {
	Pkg      *Package
	Func     *ast.FuncDecl
	Selector *ast.SelectorExpr
	Value    ast.Expr
	Caller   string
	Test     bool
}

// Field looks up evaluated writes only for fields used by a type assertion
// or reached by following a copy of such a field.
func (p *Program) Field(key string) (Field, bool) {
	decl := p.graph.candidates[key]

	node, ok := decl.node.(*ast.Field)
	if !ok || decl.owner == "" || p.graph.candidates[decl.owner].obj == nil {
		return Field{}, false
	}

	f := Field{Pkg: decl.pkg, Node: node, Pos: decl.pos, Name: decl.name}

	_, f.Indirect = p.scan.writeAll[decl.owner]
	for _, s := range p.scan.sites[key] {
		if s.unevaluated || s.use&fieldAssign == 0 && !s.test {
			continue
		}

		if !s.test && s.fn != nil && p.graph.liveFunction(s) == "" {
			continue
		}

		f.Sites = append(
			f.Sites,
			Write{Pkg: s.pkg, Func: s.fn, Caller: s.callerName(), Selector: s.sel,
				Value: s.writtenValue(), Test: s.test},
		)
	}

	return f, len(f.Sites) > 0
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
