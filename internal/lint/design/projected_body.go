package design

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// A virtual copy retains the original statement nodes. No position from
// one package is ever interpreted in the file set of another package.
type projectedBody struct {
	owner   *function
	view    observe.CallProjection
	kept    []ast.Stmt
	cuts    []observe.Exclusion
	choices []token.Pos
}

type bodyGroup struct {
	evaluations int
	body        *projectedBody
	sites       int
	external    bool
	production  bool
}

func (p *projectedBody) block(list []ast.Stmt) bool {
	for i, stmt := range list {
		if p.statement(stmt) {
			if i+1 < len(list) {
				p.omit(list[i+1].Pos(), list[len(list)-1].End())
			}

			return true
		}
	}

	return false
}

func (p *projectedBody) statement(stmt ast.Stmt) bool {
	info := p.owner.routine.Info

	switch x := stmt.(type) {
	case *ast.IfStmt:
		if keep, ok := p.view.Conditions[x.Pos()]; ok && removableInput(info, x.Cond) {
			return p.condition(x, keep)
		}
	case *ast.SwitchStmt:
		if chosen := p.view.Cases[x.Pos()]; chosen.IsValid() && fixedSwitch(info, x) {
			p.omit(x.Tag.Pos(), x.Tag.End())
			return p.selectCase(x.Body, chosen, x.Init)
		}
	case *ast.TypeSwitchStmt:
		if chosen := p.view.Cases[x.Pos()]; chosen.IsValid() {
			// Retain the assertion and its case-specific binding.
			return p.selectCase(x.Body, chosen, x.Init, x.Assign)
		}
	case *ast.ReturnStmt:
		p.kept = append(p.kept, stmt)
		return true
	}

	p.kept = append(p.kept, stmt)

	return false
}

func (p *projectedBody) omit(first, last token.Pos) {
	p.cuts = append(p.cuts, observe.Exclusion{Start: first, End: last})
}

// Keep initializers even if only their success check is fixed. An
// arbitrary expression in a condition could also panic or call user code.
func (p *projectedBody) condition(stmt *ast.IfStmt, keep bool) bool {
	if stmt.Init != nil {
		p.kept = append(p.kept, stmt.Init)
	}

	p.omit(stmt.Cond.Pos(), stmt.Cond.End())

	if keep {
		p.choices = append(p.choices, stmt.Body.Pos())
		if stmt.Else != nil {
			p.omit(stmt.Else.Pos(), stmt.Else.End())
		}

		return p.block(stmt.Body.List)
	}

	p.choices = append(p.choices, stmt.End())
	p.omit(stmt.Body.Pos(), stmt.Body.End())

	if stmt.Else == nil {
		return false
	}

	if b, ok := stmt.Else.(*ast.BlockStmt); ok {
		return p.block(b.List)
	}

	return p.statement(stmt.Else)
}

func (p *projectedBody) selectCase(
	body *ast.BlockStmt,
	chosen token.Pos,
	prefix ...ast.Stmt,
) bool {
	for _, stmt := range prefix {
		if stmt != nil {
			p.kept = append(p.kept, stmt)
		}
	}

	p.choices = append(p.choices, chosen)

	var keep []ast.Stmt

	for _, s := range body.List {
		clause := s.(*ast.CaseClause)
		if clause.Pos() == chosen {
			keep = clause.Body
		} else {
			p.omit(clause.Pos(), clause.End())
		}
	}

	return p.block(keep)
}

// Evaluation of a label, including a nested call that always returns
// the same value, can itself have effects. Go constants have none.
func fixedSwitch(info *types.Info, x *ast.SwitchStmt) bool {
	if x.Tag == nil || !removableInput(info, x.Tag) {
		return false
	}

	for _, s := range x.Body.List {
		for _, label := range s.(*ast.CaseClause).List {
			if info.Types[label].Value == nil {
				return false
			}
		}
	}

	return true
}

func removableInput(info *types.Info, e ast.Expr) bool {
	switch v := ast.Unparen(e).(type) {
	case *ast.Ident, *ast.BasicLit:
		return true
	case *ast.SelectorExpr:
		sel := info.Selections[v]
		if sel == nil {
			return info.Types[v].Value != nil
		}

		return sel.Kind() == types.FieldVal && !sel.Indirect() && removableInput(info, v.X)
	case *ast.UnaryExpr:
		return v.Op == token.NOT && removableInput(info, v.X)
	case *ast.BinaryExpr:
		if slices.Contains(
			[]token.Token{
				token.LAND,
				token.LOR,
				token.EQL,
				token.NEQ,
				token.LSS,
				token.LEQ,
				token.GTR,
				token.GEQ,
			},
			v.Op,
		) {
			_, plain := info.TypeOf(v.X).Underlying().(*types.Basic)
			return plain && removableInput(info, v.X) && removableInput(info, v.Y)
		}
	}

	return false
}

func (p *projectedBody) unusedParams() []*types.Var {
	read := make(map[types.Object]bool)

	ast.Inspect(p.owner.fn.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}

		for _, cut := range p.cuts {
			if n.Pos() >= cut.Start && n.End() <= cut.End {
				return false
			}
		}

		if id, ok := n.(*ast.Ident); ok {
			read[p.owner.routine.Info.Uses[id]] = true
		}

		return true
	})

	var unused []*types.Var

	for param := range p.owner.routine.Function.Signature.Params().Variables() {
		if param.Name() != "" && param.Name() != "_" && !read[param] {
			unused = append(unused, param)
		}
	}

	return unused
}

func (p *projectedBody) constant() string {
	if len(p.kept) != 1 {
		return ""
	}

	result, ok := p.kept[0].(*ast.ReturnStmt)
	if !ok || len(result.Results) != 1 {
		return ""
	}

	e := result.Results[0]
	if p.owner.routine.Info.Types[e].Value == nil {
		return ""
	}

	return types.ExprString(e)
}

func (p *projectedBody) call() observe.SpecializedCall {
	site := p.view.Site
	at := site.Call.Pos()
	name := observe.Enclosing(site.Call.Parent()).Name()

	result := observe.SpecializedCall{
		Caller: observe.Lines(nil).Add(site.Files, name, at, at+1),
		Inputs: p.view.Bindings, Constant: p.constant(),
		Test: site.Test,
	}
	for _, s := range p.kept {
		result.Retained = append(result.Retained, spanOf(p.owner.pkg, s, ""))
	}

	for _, v := range p.unusedParams() {
		result.Unused = append(result.Unused, v.Name())
	}

	return result
}

// A statement can disappear globally only when all copies omit it. In
// one copy a cut can contain the whole block and in another just one
// statement in it. Intersect source ranges instead of adding estimates.
func commonCuts(groups []*bodyGroup) []observe.Exclusion {
	cuts := slices.Clone(groups[0].body.cuts)

	for _, group := range groups[1:] {
		var common []observe.Exclusion

		for _, a := range cuts {
			for _, b := range group.body.cuts {
				start, end := max(a.Start, b.Start), min(a.End, b.End)
				if start < end {
					common = append(common, observe.Exclusion{Start: start, End: end})
				}
			}
		}

		cuts = common
	}

	slices.SortFunc(cuts, func(a, b observe.Exclusion) int { return int(a.Start - b.Start) })

	return cuts
}
