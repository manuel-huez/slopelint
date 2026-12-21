package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/delivery"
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
	cond     ast.Expr
	keep     bool
	partial  bool
}

type assertions map[token.Pos]*dispatch

func (s *stateSlot) routes(d *index, p *observe.Refactoring, field deadcode.Field) {
	outputs := stateOutputs{
		declarations: d.declarations,
		record:       field.Owner,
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
			if seen[group.at] || p == nil && group.other == nil {
				continue
			}

			seen[group.at] = true

			route := d.route(owner, check, group)

			if p == nil {
				continue
			}

			route.Transitions = outputs.transitions(owner, group.checks)

			grouped[owner] = append(grouped[owner], route)

			p.Routes = append(p.Routes, route)
			if group.removable(route) {
				cuts.add(owner, group.other)

				p.Removed = append(p.Removed, *route.Fallback)
			}
		}
	}

	if p == nil {
		return
	}

	p.Families = d.families(grouped)
	slices.SortFunc(
		p.Routes,
		func(a, b observe.StateRoute) int { return observe.BySource(a.Consumer, b.Consumer) },
	)

	d.recheck(p, cuts, field.Pkg.MaxStates)
}

func (d *index) route(owner *function, check *ssa.TypeAssert, group *dispatch) observe.StateRoute {
	route := d.program.Scenarios.TypeInputs(check, group.cases, d.dispatch)
	if route.Unresolved && !owner.routine.TargetDependent && !owner.routine.CompileOnlyUse {
		if d.delivery == nil {
			d.delivery = delivery.New(d.program, d.Packages, check.Parent().Prog)
		}

		d.delivery.Trace(owner.routine.Limit, check, group.cases, &route)
	}

	group.describe(owner, &route)

	if group.removable(route) && route.Delivery != nil {
		d.reportGuard(owner, group, route)
	}

	return route
}

func (group *dispatch) removable(route observe.StateRoute) bool {
	return group.other != nil && !route.Unresolved &&
		len(route.Rejected)+len(route.RejectedTests) == 0
}

func (d *index) reportGuard(owner *function, group *dispatch, route observe.StateRoute) {
	if _, seen := owner.routine.Arms[group.cond]; seen {
		return
	}

	arm := observe.Arm{Kind: "redundant_default", Pos: group.other.Pos()}
	what := "the default case"

	if group.cond != nil {
		arm = observe.Arm{Kind: "redundant_condition", Pos: group.cond.Pos(), Keep: group.keep}
		what = "the failed type assertion branch"
	}

	if !d.program.RecordFallback(owner.routine.Function, arm, group.other, route.Delivery) {
		return
	}

	msg := fmt.Sprintf(
		"in %q, %s is unreachable. All queued and direct inputs in production and tests match the handled types",
		owner.fn.Name.Name,
		what,
	)
	d.guards = append(
		d.guards,
		deadcode.Finding{Kind: arm.Kind, Pos: arm.Pos, FSet: owner.pkg.FSet, Message: msg},
	)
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
			if !info.Types[e].IsType() || types.IsInterface(t) || !astutil.StateShape(t, false) {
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
			cond:  stmt.Cond,
			keep:  other == stmt.Else,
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
