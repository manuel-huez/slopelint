package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

func literalFields(
	lit *ast.CompositeLit,
	structType *types.Struct,
	visit func(ast.Expr, *types.Var, string),
) {
	positionalIndex := 0

	for _, elt := range lit.Elts {
		if keyValue, ok := elt.(*ast.KeyValueExpr); ok {
			visit(
				keyValue.Value,
				compositeLitField(structType, keyValue.Key),
				compositeLitFieldName(keyValue.Key),
			)

			continue
		}

		if positionalIndex < structType.NumFields() {
			field := structType.Field(positionalIndex)
			visit(elt, field, field.Name())
		}

		positionalIndex++
	}
}

// compositeLitField returns the field a key names, which an embedded struct
// may declare.
func compositeLitField(structType *types.Struct, key ast.Expr) *types.Var {
	ident, ok := key.(*ast.Ident)
	if !ok || ident == nil {
		return nil
	}

	if structType.NumFields() == 0 {
		return nil
	}

	pkg := structType.Field(0).Pkg()
	obj, _, _ := types.LookupFieldOrMethod(structType, false, pkg, ident.Name)
	field, _ := obj.(*types.Var)

	return field
}

func compositeLitFieldName(key ast.Expr) string {
	ident, ok := key.(*ast.Ident)
	if !ok || ident == nil {
		return ""
	}

	return ident.Name
}

// Implicit conversions determine both the method set a program needs
// and which fields can be read through a whole value. Keep the dependencies
// on the expression or return statement, not on its enclosing function.
func implicitConversions(
	info *types.Info,
	n ast.Node,
	stack []ast.Node,
	convert func(types.Type, types.Type),
) {
	switch n := n.(type) {
	case *ast.ValueSpec:
		if n.Type != nil {
			targets := slices.Repeat([]types.Type{info.TypeOf(n.Type)}, len(n.Names))
			convertAll(targets, exprTypes(info, n.Values), convert)
		}
	case *ast.ReturnStmt:
		convertAll(enclosingResults(info, stack), exprTypes(info, n.Results), convert)
	case *ast.SendStmt, *ast.IndexExpr:
		collectionConversions(info, n, convert)
	case *ast.CompositeLit:
		elementConversions(info, n, convert)
	case *ast.BinaryExpr, *ast.CaseClause:
		comparisonConversions(info, n, stack, convert)
	}
}

func comparisonConversions(
	info *types.Info,
	n ast.Node,
	stack []ast.Node,
	convert func(types.Type, types.Type),
) {
	switch n := n.(type) {
	case *ast.BinaryExpr:
		if n.Op == token.EQL || n.Op == token.NEQ {
			compareTypes(info.TypeOf(n.X), info.TypeOf(n.Y), convert)
		}
	case *ast.CaseClause:
		// A case's immediate parent is the switch body.
		const switchDepth = 2
		if len(stack) < switchDepth {
			return
		}

		sw, ok := stack[len(stack)-switchDepth].(*ast.SwitchStmt)
		if !ok || sw.Tag == nil {
			return
		}

		for _, expr := range n.List {
			compareTypes(info.TypeOf(sw.Tag), info.TypeOf(expr), convert)
		}
	}
}

func compareTypes(a, b types.Type, convert func(types.Type, types.Type)) {
	if a != nil && b != nil {
		if types.IsInterface(a) {
			convert(a, b)
		} else if types.IsInterface(b) {
			convert(b, a)
		}
	}
}

func collectionConversions(info *types.Info, n ast.Node, convert func(types.Type, types.Type)) {
	switch n := n.(type) {
	case *ast.SendStmt:
		for _, typ := range collectionTypes(info.TypeOf(n.Chan)) {
			if ch, ok := typ.(*types.Chan); ok {
				convert(ch.Elem(), info.TypeOf(n.Value))
			}
		}
	case *ast.IndexExpr:
		for _, typ := range collectionTypes(info.TypeOf(n.X)) {
			if m, ok := typ.(*types.Map); ok {
				convert(m.Key(), info.TypeOf(n.Index))
			}
		}
	}
}

// For a generic send or lookup retain every possible element or key
// type from the constraint. Intersections can only narrow that set.
func collectionTypes(t types.Type) []types.Type {
	if t == nil {
		return nil
	}

	typ := types.Unalias(t).Underlying()
	if _, abstract := typ.(*types.Interface); !abstract {
		return []types.Type{typ}
	}

	var out []types.Type

	seen := make(map[types.Type]bool)

	pending := []types.Type{typ}
	for len(pending) > 0 {
		curr := pending[len(pending)-1].Underlying()
		pending = pending[:len(pending)-1]

		if seen[curr] {
			continue
		}

		seen[curr] = true
		switch v := curr.(type) {
		case *types.Interface:
			pending = slices.AppendSeq(pending, v.EmbeddedTypes())
		case *types.Union:
			for term := range v.Terms() {
				pending = append(pending, term.Type())
			}
		default:
			out = append(out, v)
		}
	}

	return out
}

func elementConversions(
	info *types.Info,
	lit *ast.CompositeLit,
	convert func(types.Type, types.Type),
) {
	typ := dereferenceDeadCodeType(info.TypeOf(lit))
	if typ == nil {
		return
	}

	switch typ := typ.Underlying().(type) {
	case *types.Struct:
		literalFields(lit, typ, func(value ast.Expr, field *types.Var, _ string) {
			if field != nil {
				convert(field.Type(), info.TypeOf(value))
			}
		})
	case *types.Map:
		for _, elt := range lit.Elts {
			if pair, ok := elt.(*ast.KeyValueExpr); ok {
				convert(typ.Key(), info.TypeOf(pair.Key))
				convert(typ.Elem(), info.TypeOf(pair.Value))
			}
		}
	case interface{ Elem() types.Type }: // slice or array
		for _, elt := range lit.Elts {
			if pair, ok := elt.(*ast.KeyValueExpr); ok {
				elt = pair.Value
			}

			convert(typ.Elem(), info.TypeOf(elt))
		}
	}
}
