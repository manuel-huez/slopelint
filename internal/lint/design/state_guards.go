package design

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Match a single comma-ok check or all cases of one type switch. A
// mismatch on the first case alone does not select the default.
type dispatch struct {
	at       token.Pos
	cases    []types.Type
	checks   []*ssa.TypeAssert
	isSwitch bool
	other    ast.Node
	partial  bool
}

type assertions map[token.Pos]*dispatch

func (s *stateSlot) routes(d *index, p *observe.Refactoring, field types.Type) {
	outputs := stateOutputs{
		declarations: d.declarations,
		record:       field,
		key:          s.key,
		carrier:      make(map[types.Type]bool),
	}
	cuts := make(removals)
	grouped := make(map[*function][]observe.StateRoute)

	for _, owner := range d.functions {
		checks := s.readers[owner]
		if len(checks) == 0 {
			continue
		}

		sites := owner.assertions(checks)

		slices.SortFunc(checks, func(a, b *ssa.TypeAssert) int { return int(a.Pos() - b.Pos()) })

		seen := make(map[token.Pos]bool)

		for _, check := range checks {
			group := sites[check.Pos()]
			if seen[group.at] {
				continue
			}

			seen[group.at] = true
			route := d.program.Scenarios.TypeInputs(check, group.cases, d.dispatch)
			group.describe(owner, &route)
			route.Transitions = outputs.transitions(owner, group.checks)

			grouped[owner] = append(grouped[owner], route)

			p.Routes = append(p.Routes, route)
			if route.Fallback != nil && !route.Unresolved &&
				len(route.Rejected)+len(route.RejectedTests) == 0 {
				cuts.add(owner, group.other)

				p.Removed = append(p.Removed, *route.Fallback)
			}
		}
	}

	p.Families = d.families(grouped)
	slices.SortFunc(
		p.Routes,
		func(a, b observe.StateRoute) int { return bySource(a.Consumer, b.Consumer) },
	)

	d.recheck(p, cuts)
}

func (group *dispatch) describe(owner *function, in *observe.StateRoute) {
	in.Switch = group.isSwitch

	in.Consumer = observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), group.at, group.at+1)
	for _, t := range group.cases {
		in.Accepts = append(in.Accepts, stateTypeName(t))
	}

	if group.partial {
		in.Unresolved = true
		in.Rejected, in.RejectedTests = nil, nil
	}

	if group.other != nil {
		fallback := spanOf(owner.pkg, group.other, owner.fn.Name.Name+" fallback")
		in.Fallback = &fallback
	}
}

func (owner *function) assertions(checks []*ssa.TypeAssert) assertions {
	sites := make(assertions)
	info := owner.routine.Info
	ast.Inspect(owner.fn.Body, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.TypeSwitchStmt:
			sites.typeSwitch(info, stmt)
		case *ast.IfStmt:
			sites.guard(info, stmt.Init, stmt)
		case *ast.BlockStmt:
			for i, child := range stmt.List {
				if next, ok := child.(*ast.IfStmt); ok && i > 0 && next.Init == nil {
					sites.guard(info, stmt.List[i-1], next)
				}
			}
		}

		return true
	})

	for _, check := range checks {
		group := sites[check.Pos()]
		if group == nil {
			group = &dispatch{at: check.Pos(), cases: []types.Type{check.AssertedType}}
			sites[check.Pos()] = group
		}

		group.checks = append(group.checks, check)
	}

	return sites
}

func (sites assertions) typeSwitch(info *types.Info, stmt *ast.TypeSwitchStmt) {
	g := &dispatch{at: stmt.Switch, isSwitch: true}
	for _, c := range stmt.Body.List {
		branch := c.(*ast.CaseClause)
		if branch.List == nil {
			if len(branch.Body) > 0 {
				g.other = branch
			}

			continue
		}

		sites[branch.Case] = g

		for _, e := range branch.List {
			t := info.TypeOf(e)
			if !info.Types[e].IsType() || types.IsInterface(t) || !stateShape(t, false) {
				g.partial = true
				continue
			}

			g.cases = append(g.cases, t)
		}
	}
}

func (sites assertions) guard(info *types.Info, prev ast.Stmt, stmt *ast.IfStmt) {
	a, ok := prev.(*ast.AssignStmt)
	if !ok || a.Tok != token.DEFINE || len(a.Lhs) != 2 || len(a.Rhs) != 1 {
		return
	}

	x, ok := ast.Unparen(a.Rhs[0]).(*ast.TypeAssertExpr)
	if !ok || x.Type == nil {
		return
	}

	name, ok := a.Lhs[1].(*ast.Ident)
	if !ok || info.Defs[name] == nil {
		return
	}

	if other := rejection(info, stmt, info.Defs[name]); other != nil {
		sites[x.Lparen] = &dispatch{
			at:    x.Lparen,
			cases: []types.Type{info.TypeOf(x.Type)},
			other: other,
		}
	}
}

func rejection(info *types.Info, stmt *ast.IfStmt, result types.Object) ast.Node {
	cond := ast.Unparen(stmt.Cond)
	other := stmt.Else

	if neg, ok := cond.(*ast.UnaryExpr); ok && neg.Op == token.NOT {
		cond = ast.Unparen(neg.X)
		other = stmt.Body
	}

	if id, ok := cond.(*ast.Ident); ok && info.ObjectOf(id) == result {
		return other
	}

	return nil
}
