package sharing

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// A column contains the type from each implementation at one position.
// The same column in a parameter, callback and result uses one type variable.
type column []types.Type

type parameter struct {
	name   string
	actual column
	bound  string
}

type parameters struct {
	pkg        *types.Package
	qualifiers []types.Qualifier
	vars       []parameter
	used       map[string]bool
}

func (p *parameters) fresh(base string) string {
	name := base
	for i := 2; p.used[name] || p.pkg.Scope().Lookup(name) != nil; i++ {
		name = base + strconv.Itoa(i)
	}

	p.used[name] = true

	return name
}

func (p *parameters) name(t types.Type) string {
	return types.TypeString(t, p.qualifiers[0])
}

// Qualified names are file-local. A parser and the type it returns can
// have different import names in two of the original wrappers.
func qualifier(info *types.Info, file *ast.File, owner *types.Package) types.Qualifier {
	aliases := make(map[*types.Package]string, len(file.Imports))
	for _, spec := range file.Imports {
		if name := info.PkgNameOf(spec); name != nil {
			aliases[name.Imported()] = name.Name()
		}
	}

	return func(p *types.Package) string {
		if p == owner {
			return ""
		}

		if alias, ok := aliases[p]; ok {
			return alias
		}

		return p.Path()
	}
}

func (c column) fixed() bool {
	for _, other := range c[1:] {
		if !types.Identical(c[0], other) {
			return false
		}
	}

	return true
}

func (c column) elements() (string, column) {
	next := make(column, len(c))

	var prefix string

	for i, t := range c {
		var part string

		switch typ := types.Unalias(t).(type) {
		case *types.Pointer:
			part, next[i] = "*", typ.Elem()
		case *types.Slice:
			part, next[i] = "[]", typ.Elem()
		default:
			return "", nil
		}

		if i > 0 && part != prefix {
			return "", nil
		}

		prefix = part
	}

	return prefix, next
}

func (p *parameters) unify(c column) string {
	if c.fixed() {
		return p.name(c[0])
	}

	if prefix, elems := c.elements(); elems != nil {
		return prefix + p.unify(elems)
	}

	for _, v := range p.vars {
		if slices.EqualFunc(c, v.actual, types.Identical) {
			return v.name
		}
	}

	name := p.fresh("T")
	p.vars = append(p.vars, parameter{name: name, actual: c})

	return name
}

func (p *parameters) types(index int) string {
	if len(p.vars) == 0 {
		return ""
	}

	names := make([]string, len(p.vars))
	for i, v := range p.vars {
		if index < 0 {
			names[i] = v.name + " " + v.bound
		} else {
			names[i] = types.TypeString(v.actual[index], p.qualifiers[index])
		}
	}

	return "[" + strings.Join(names, ", ") + "]"
}

// Infer the operations that the common body actually uses. A parser
// that only assigns T needs no restrictions on T. A method call needs
// the corresponding method in the constraint, with its concrete signature.
func (h *helper) constraints(info *types.Info) {
	first := h.members[0]
	for i, v := range h.vars {
		var terms []string
		if operationsOn(info, first.fn.Body, v.actual[0]) {
			terms = append(terms, v.operatorConstraint())
		}

		for _, a := range first.atoms {
			if a.role != "method" {
				continue
			}

			sig := a.obj.(*types.Func).Signature()
			if !types.Identical(sig.Recv().Type(), v.actual[0]) {
				continue
			}

			method := a.obj.Name() + strings.TrimPrefix(h.parameters.name(sig), "func")
			if !slices.Contains(terms, method) {
				terms = append(terms, method)
			}
		}

		switch {
		case len(terms) == 0:
			h.vars[i].bound = "any"
		case len(terms) == 1 && !strings.Contains(terms[0], "("):
			h.vars[i].bound = terms[0]
		default:
			h.vars[i].bound = "interface{" + strings.Join(terms, ";") + "}"
		}
	}
}

func operationsOn(info *types.Info, body *ast.BlockStmt, t types.Type) bool {
	for n := range ast.Preorder(body) {
		var x ast.Expr

		switch v := n.(type) {
		case *ast.BinaryExpr:
			x = v.X
		case *ast.UnaryExpr:
			if v.Op != token.AND {
				x = v.X
			}
		case *ast.IncDecStmt:
			x = v.X
		case *ast.SwitchStmt:
			x = v.Tag
		case *ast.MapType:
			x = v.Key
		}

		if x != nil && types.Identical(info.TypeOf(x), t) {
			return true
		}
	}

	return false
}

func (v parameter) operatorConstraint() string {
	first := v.actual[0].Underlying()
	if basic, ok := first.(*types.Basic); ok && basic.Kind() != types.UnsafePointer &&
		!slices.ContainsFunc(
			v.actual,
			func(t types.Type) bool { return !types.Identical(t.Underlying(), basic) },
		) {
		return "~" + basic.Name()
	}

	return "comparable"
}

type signatures []*types.Signature

func (p *parameters) tuple(sigs signatures, list func(*types.Signature) *types.Tuple) []string {
	parts := make([]string, list(sigs[0]).Len())
	for i := range parts {
		values := make(column, len(sigs))
		for j, s := range sigs {
			values[j] = list(s).At(i).Type()
		}

		parts[i] = p.unify(values)
	}

	return parts
}

func (p *parameters) returns(sigs signatures) string {
	parts := p.tuple(sigs, (*types.Signature).Results)
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return " " + parts[0]
	}

	return " (" + strings.Join(parts, ", ") + ")"
}

func callable(t types.Type) *types.Signature {
	sig, ok := t.(*types.Signature)
	if !ok || sig.Recv() != nil || sig.TypeParams().Len() != 0 || sig.Variadic() {
		return nil
	}

	return sig
}

func (p *parameters) callback(c column) string {
	sigs := make(signatures, len(c))
	for i, t := range c {
		sig := callable(t)
		if sig == nil {
			return ""
		}

		if i > 0 &&
			(sig.Params().Len() != sigs[0].Params().Len() || sig.Results().Len() != sigs[0].Results().Len()) {
			return ""
		}

		sigs[i] = sig
	}

	args := p.tuple(sigs, (*types.Signature).Params)

	return "func(" + strings.Join(args, ", ") + ")" + p.returns(sigs)
}
