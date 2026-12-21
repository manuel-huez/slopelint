package sharing

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// A section has one entry and falls through to the next statement.
// Return locals used later, and every rewritten scalar. A captured or
// addressable input could expose intermediate writes through an alias.
type section struct {
	replacement
	pattern *pattern
	outputs []*types.Var
	writes  bool
}

func (x *index) section(b *Block, stmts []Statement) *section {
	s := &section{
		Site: Site{b.Decl, stmts[0].Node.Pos(), stmts[len(stmts)-1].Node.End()},
		pkg:  x.pkgs[b.Pkg.Path()],
	}
	if s.commented() || rewrite.Directive(b.Decl.Doc) {
		return nil
	}

	fn := *b.Decl
	fn.Body = &ast.BlockStmt{Lbrace: s.Start - 1, Rbrace: s.End}
	env := scope(*s.pkg, &fn)

	count := 0
	for _, st := range stmts {
		count += st.Nodes
		if st.Exits || count > maxNodes {
			return nil
		}

		fn.Body.List = append(fn.Body.List, st.Node)
		for n := range ast.Preorder(st.Node) {
			if !s.accept(n, b, env) {
				return nil
			}
		}
	}

	if len(env.inputs) > x.ParamLimit {
		return nil
	}

	s.pattern = env.describe()
	if s.pattern == nil {
		return nil
	}

	s.bindResults(env)

	return s
}

func (s *section) bindResults(env *bindings) {
	m := s.pattern

	m.site = s.Site
	if len(s.outputs) == 0 {
		return
	}

	names := make([]string, len(s.outputs))
	for i, out := range s.outputs {
		m.outputs = append(m.outputs, env.objects[out])
		names[i] = out.Name()
	}

	operator := " := "
	if s.writes {
		operator = " = "
	}

	s.prefix = strings.Join(names, ", ") + operator
	m.prefix = s.prefix
}

func (s *section) accept(n ast.Node, b *Block, env *bindings) bool {
	if !movable(env.info, n) {
		return false
	}

	switch v := n.(type) {
	case *ast.FuncLit, *ast.ReturnStmt, *ast.SendStmt:
		return false
	case *ast.BranchStmt:
		return v.Label == nil
	case *ast.RangeStmt:
		return v.Tok != token.ASSIGN
	case *ast.AssignStmt:
		for _, lhs := range v.Lhs {
			if !s.assigned(env.info, lhs) {
				return false
			}
		}
	case *ast.IncDecStmt:
		return s.assigned(env.info, v.X)
	case *ast.Ident:
		return s.variable(v, b, env)
	}

	return true
}

func (s *section) assigned(info *types.Info, e ast.Expr) bool {
	switch v := ast.Unparen(e).(type) {
	case *ast.Ident:
		if v.Name == "_" {
			return true
		}

		obj, ok := info.ObjectOf(v).(*types.Var)

		return ok && (s.declares(obj) || s.update(obj))
	case *ast.StarExpr:
		return true
	case *ast.SelectorExpr:
		_, ptr := info.TypeOf(v.X).Underlying().(*types.Pointer)
		return ptr
	case *ast.IndexExpr:
		switch info.TypeOf(v.X).Underlying().(type) {
		case *types.Map, *types.Slice:
			return true
		}
	}

	return false
}
func (s *section) declares(v *types.Var) bool { return s.Start <= v.Pos() && v.Pos() < s.End }

// An unnamed scalar has no pointer methods. A named result, on the
// other hand, can expose a partial write when the caller recovers.
func (s *section) update(v *types.Var) bool {
	if _, ok := v.Type().(*types.Basic); !ok || v.Kind() == types.ResultVar ||
		len(s.outputs) > 0 && !s.writes {
		return false
	}

	if !slices.Contains(s.outputs, v) {
		s.outputs = append(s.outputs, v)
	}

	s.writes = true

	return true
}

func (s *section) exportLocal(v *types.Var, uses []token.Pos) bool {
	if len(uses) == 0 || uses[len(uses)-1] < s.End {
		return true
	}

	if s.writes || !canPass(v.Type()) {
		return false
	}

	s.outputs = append(s.outputs, v)

	return true
}

func (s *section) variable(id *ast.Ident, b *Block, env *bindings) bool {
	v, ok := env.info.ObjectOf(id).(*types.Var)
	if !ok || v.IsField() || id.Name == "_" {
		return true
	}

	if _, escaped := b.Escaped[v]; escaped || v.Kind() == types.PackageVar {
		return false
	}

	if s.declares(v) {
		return env.info.Defs[id] == nil || s.exportLocal(v, b.Uses[v])
	}

	if _, known := env.objects[v]; !known {
		if !canPass(v.Type()) || !rewrite.Visible(s.pkg.TypesPkg, s.Start, v.Name(), v) {
			return false
		}

		env.objects[v] = binding{role: inputRole, name: strconv.Itoa(len(env.inputs))}
		env.inputs = append(env.inputs, v)
	}

	return true
}

// Copy only a scalar or a reference. A struct or array can retain
// addresses into the caller's storage or contain a lock.
func canPass(t types.Type) bool {
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return false
	}

	switch t.Underlying().(type) {
	case *types.Basic, *types.Map, *types.Slice, *types.Pointer, *types.Chan, *types.Interface:
		return true
	}

	return false
}
