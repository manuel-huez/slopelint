package sharing

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// Compare a typed re-expansion at every call site. The common body is
// checked against the OLD tree, independently of the shape index. Names
// bound by the helper are substituted by object identity, never spelling.
func (h *helper) verify(p rewrite.Package) bool {
	var shared *ast.FuncDecl

	byName := make(map[string]*ast.FuncDecl)

	for _, file := range p.Files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}

			obj := p.TypesInfo.Defs[fn.Name].(*types.Func)

			byName[obj.FullName()] = fn
			if fn.Recv == nil && fn.Name.Name == h.name {
				shared = fn
			}
		}
	}

	if shared == nil {
		return false
	}

	for i, m := range h.members {
		wrapper := byName[m.fullName]
		if wrapper == nil || !h.checkMember(p, shared, wrapper, i) {
			return false
		}
	}

	return true
}

func wrapperCall(fn *ast.FuncDecl) *ast.CallExpr {
	if fn.Body == nil || len(fn.Body.List) != 1 {
		return nil
	}

	var e ast.Expr

	switch stmt := fn.Body.List[0].(type) {
	case *ast.ReturnStmt:
		if len(stmt.Results) != 1 {
			return nil
		}

		e = stmt.Results[0]
	case *ast.ExprStmt:
		e = stmt.X
	}

	call, _ := e.(*ast.CallExpr)

	return call
}

func calledName(fn ast.Expr) *ast.Ident {
	switch x := fn.(type) {
	case *ast.IndexExpr:
		fn = x.X
	case *ast.IndexListExpr:
		fn = x.X
	}

	id, _ := fn.(*ast.Ident)

	return id
}

func (h *helper) checkMember(p rewrite.Package, shared, wrapper *ast.FuncDecl, index int) bool {
	call := wrapperCall(wrapper)
	if call == nil || len(call.Args) != len(h.args) {
		return false
	}

	id := calledName(call.Fun)
	if id == nil || p.TypesInfo.Uses[id] != p.TypesInfo.Defs[shared.Name] {
		return false
	}

	b := scope(p, shared)

	orig := h.members[index]
	if !h.bindTypes(b, id, index) || !h.bindValues(b, call, wrapper, index) {
		return false
	}

	expanded := b.describe()

	return expanded != nil && orig.shape == expanded.shape &&
		slices.EqualFunc(orig.atoms, expanded.atoms, func(x, y atom) bool {
			return x.binding == y.binding
		})
}

func (h *helper) bindTypes(b *bindings, id *ast.Ident, index int) bool {
	formal := b.info.Defs[b.decl.Name].(*types.Func).Signature().TypeParams()

	actual := b.info.Instances[id].TypeArgs
	if formal.Len() != len(h.vars) || actual.Len() != formal.Len() {
		return false
	}

	for i, v := range h.vars {
		typ := actual.At(i)
		if types.TypeString(typ, nil) != types.TypeString(v.actual[index], nil) {
			return false
		}
		// A type parameter can also occur in a declaration inside the body.
		if o, ok := typ.(*types.Named); ok {
			b.objects[formal.At(i).Obj()] = packageBinding(o.Obj())
		}
	}

	return true
}

func (h *helper) bindValues(
	b *bindings,
	call *ast.CallExpr,
	wrapper *ast.FuncDecl,
	index int,
) bool {
	fn := b.info.Defs[b.decl.Name].(*types.Func).Signature()
	site := b.info.TypeOf(call.Fun).(*types.Signature)
	caller := &bindings{decl: wrapper, info: b.info, objects: make(map[types.Object]binding)}
	signature := b.info.Defs[wrapper.Name].(*types.Func).Signature()
	caller.arguments(signature)

	if len(caller.inputs) != h.inputs || !types.Identical(signature.Results(), site.Results()) {
		return false
	}

	for i, arg := range call.Args {
		// Reject implicit interface boxing, conversions, and other changes
		// to the types under which the original operation ran.
		if !types.Identical(b.info.TypeOf(arg), site.Params().At(i).Type()) {
			return false
		}

		value, _ := caller.atom(arg)

		key := value.binding
		if i < h.inputs {
			if key.role != "input" || caller.inputs[i].Name() != h.args[i].actual[index] {
				return false
			}
		} else if key != h.args[i].bindings[index] {
			return false
		}

		b.objects[fn.Params().At(i)] = key
	}

	return true
}
