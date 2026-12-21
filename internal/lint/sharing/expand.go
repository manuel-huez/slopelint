package sharing

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// Compare a typed re-expansion at every call site. The common body is
// checked against the OLD tree, independently of the shape index. Names
// bound by the helper are substituted by object identity, never spelling.
func (h *helper) verify(p rewrite.Package) bool {
	fn := function(p, h.name)
	if fn == nil || !h.search.FitsHelper(p, fn) {
		return false
	}

	for i, m := range h.members {
		if !h.checkMember(p, fn, m, i) {
			return false
		}
	}

	return true
}

func (h *helper) checkMember(p rewrite.Package, fn *ast.FuncDecl, orig *pattern, index int) bool {
	start := orig.site.Start
	if start == token.NoPos {
		start = orig.fn.Body.Pos()
	}

	call := p.Call(start, orig.prefix)
	if call == nil || len(call.Args) != len(h.args) {
		return false
	}

	id := astutil.CalleeIdent(call.Fun)
	if id == nil || p.TypesInfo.Uses[id] != p.TypesInfo.Defs[fn.Name] {
		return false
	}

	b := scope(p, fn)
	if !h.bindTypes(b, id, index) || !h.bindValues(b, call, orig, index) {
		return false
	}

	return orig.matches(b)
}

// Strip only the return added for live locals, then prove each returned
// value refers to the same binding as in the original statement list.
func (m *pattern) matches(b *bindings) bool {
	var ret *ast.ReturnStmt

	if len(m.outputs) > 0 {
		fn := *b.decl
		body := *fn.Body
		last := len(body.List) - 1

		ret, _ = body.List[last].(*ast.ReturnStmt)
		if ret == nil || len(ret.Results) != len(m.outputs) {
			return false
		}

		body.List = body.List[:last]
		body.Rbrace = ret.Pos()
		fn.Body = &body
		b.decl = &fn
	}

	expanded := b.describe()
	if expanded == nil || m.shape != expanded.shape ||
		!slices.EqualFunc(
			m.atoms,
			expanded.atoms,
			func(x, y atom) bool { return x.binding == y.binding },
		) {
		return false
	}

	for i, slot := range m.outputs {
		id, ok := ret.Results[i].(*ast.Ident)
		if !ok || b.identify(id) != slot {
			return false
		}
	}

	return true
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

func sameResults(a, b *types.Signature) bool {
	if a.Results().Len() != b.Results().Len() {
		return false
	}

	for i := range a.Results().Len() {
		if !sameType(a.Results().At(i).Type(), b.Results().At(i).Type()) {
			return false
		}
	}

	return true
}

func (h *helper) bindValues(
	b *bindings,
	call *ast.CallExpr,
	orig *pattern, index int,
) bool {
	fn := b.info.Defs[b.decl.Name].(*types.Func).Signature()
	site := b.info.TypeOf(call.Fun).(*types.Signature)

	caller := &bindings{decl: orig.fn, info: b.info, objects: make(map[types.Object]binding)}
	if !sameResults(orig.signature, site) {
		return false
	}

	for i, arg := range call.Args {
		// Reject implicit interface boxing, conversions, and other changes
		// to the types under which the original operation ran.
		if !types.Identical(b.info.TypeOf(arg), site.Params().At(i).Type()) {
			return false
		}

		var key binding

		if i < h.inputs {
			id, ok := arg.(*ast.Ident)
			if !ok || id.Name != orig.inputs[i].Name() ||
				!sameType(orig.inputs[i].Type(), b.info.TypeOf(arg)) {
				return false
			}

			if v, ok := b.info.Uses[id].(*types.Var); !ok || v.Parent() == v.Pkg().Scope() {
				return false
			}

			key = binding{role: inputRole, name: strconv.Itoa(i)}
		} else {
			value, _ := caller.atom(arg)

			key = value.binding
			if key != h.args[i].bindings[index] {
				return false
			}
		}

		b.objects[fn.Params().At(i)] = key
	}

	return true
}
