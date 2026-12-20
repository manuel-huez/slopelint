package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Removing a mode switch can duplicate work at the callers. Evaluate one
// copy for each distinct path and charge for a helper if callers share it.
func (d *index) layers(cases observe.Scenarios) []edit {
	var out []edit

	for _, owner := range d.functions {
		r := owner.routine
		if len(r.Calls) == 0 || len(r.Function.Blocks) < 2 || r.Function.Signature.Variadic() {
			continue
		}

		before, ok := layerDecisions(owner.fn.Body)
		if !ok || before == 0 {
			continue
		}

		layer := layerPlan{
			chain: d.forwarders(owner),
			plan: observe.Refactoring{
				Kind:          SpecializeLayer,
				DecisionCount: &observe.DecisionCount{Before: before},
			},
		}

		views := cases.Project(layer.functions())
		if layer.split(views) && layer.improves(d) {
			out = append(
				out,
				edit{pkg: owner.pkg, pos: owner.fn.Name.Pos(), plan: layer.plan},
			)
		}
	}

	return out
}

// A layer can have several entry points. Cross only wrappers that
// forward their parameters in order, optionally binding literal modes.
// Keep an open wrapper at the boundary, with its own call still counted.
func (d *index) forwarders(root *function) []*function {
	chain := []*function{root}
	for i := 0; i < len(chain); i++ {
		owner := chain[i]
		for _, site := range owner.routine.Calls {
			if len(chain) >= root.routine.Limit {
				return chain
			}

			parent := d.byFunc[site.Call.Parent()]
			if parent == nil || parent.pkg != root.pkg || slices.Contains(chain, parent) {
				continue
			}

			if forwardsCall(parent, site.Call) {
				chain = append(chain, parent)
			}
		}
	}

	return chain
}

func forwardsCall(owner *function, call *ssa.Call) bool {
	r := owner.routine

	fn := r.Function
	if len(r.Calls) == 0 || len(fn.Blocks) != 1 || r.CompileOnlyUse || fn.Signature.Variadic() ||
		len(owner.fn.Body.List) != 1 {
		return false
	}

	if !types.Identical(fn.Signature.Results(), call.Call.Signature().Results()) ||
		!forwardsParams(fn, call) {
		return false
	}

	switch stmt := owner.fn.Body.List[0].(type) {
	case *ast.ReturnStmt:
		return len(stmt.Results) == 1 && isCallAt(stmt.Results[0], call.Pos())
	case *ast.ExprStmt:
		return isCallAt(stmt.X, call.Pos())
	}

	return false
}

func forwardsParams(fn *ssa.Function, call *ssa.Call) bool {
	// SSA can fold len(f()) into a constant while retaining an
	// effectful call to f. A pure forwarder cannot have that prefix.
	for _, ins := range fn.Blocks[0].Instrs {
		switch ins.(type) {
		case *ssa.Extract, *ssa.Return, *ssa.DebugRef:
		default:
			if ins != call {
				return false
			}
		}
	}

	param := 0

	for _, arg := range call.Call.Args {
		if _, ok := arg.(*ssa.Const); ok {
			continue
		}

		if param >= len(fn.Params) || arg != fn.Params[param] {
			return false
		}

		param++
	}

	return param == len(fn.Params)
}

func isCallAt(expr ast.Expr, pos token.Pos) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	return ok && call.Lparen == pos
}

// Count decisions, not paths. Skip code whose scope, recovery or jump
// targets would need to be rewritten in order to inline it.
func layerDecisions(body ast.Node) (int, bool) {
	n := 0

	for node := range ast.Preorder(body) {
		switch x := node.(type) {
		case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.ForStmt, *ast.RangeStmt:
			n++
		case *ast.LabeledStmt,
			*ast.BranchStmt,
			*ast.DeferStmt,
			*ast.GoStmt,
			*ast.FuncLit,
			*ast.SelectStmt:
			return 0, false
		case *ast.ReturnStmt:
			if len(x.Results) == 0 {
				return 0, false
			}
		}
	}

	return n, true
}

type layerPlan struct {
	chain  []*function
	groups []*bodyGroup
	plan   observe.Refactoring
}

func (l *layerPlan) split(views []observe.CallProjection) bool {
	core := l.chain[0]

	for _, view := range views {
		site := view.Site
		if site.Call.Parent() == core.routine.Function || !site.Call.Pos().IsValid() {
			return false
		}

		copy := &projectedBody{owner: core, view: view}
		copy.block(core.fn.Body.List)

		if len(copy.choices) == 0 {
			return false
		}

		call := copy.call()
		if !keepEvaluations(site, &call) {
			return false
		}

		l.plan.Callers = append(l.plan.Callers, call)

		group := l.group(copy)
		group.sites++
		group.evaluations += len(call.Evaluations)
		group.production = group.production || site.Production
		group.external = group.external || site.Call.Parent().Pkg != core.routine.Function.Pkg
	}

	if len(l.groups) == 0 {
		return false
	}

	for _, group := range l.groups {
		if !group.production {
			return false
		}

		group.charge(&l.plan)
	}

	return l.plan.Before > l.plan.After
}

func (l *layerPlan) group(body *projectedBody) *bodyGroup {
	for _, g := range l.groups {
		if slices.Equal(g.body.choices, body.choices) {
			if g.body.view.Site.Test {
				g.body = body
			}

			return g
		}
	}

	g := &bodyGroup{body: body}
	l.groups = append(l.groups, g)

	return g
}

func (g *bodyGroup) charge(p *observe.Refactoring) {
	body := g.body
	if !g.external && body.constant() != "" {
		// The expression can replace every call without another
		// declaration. Keep the evaluations of nontrivial arguments.
		p.AddedLines += g.evaluations
		return
	}

	lines := make(observe.Lines)

	files := body.owner.routine.Files
	for _, stmt := range body.kept {
		lines.Add(files, "", stmt.Pos(), stmt.End())
		n, _ := layerDecisions(stmt)
		p.After += n
	}

	p.AddedLines += len(lines)

	if g.sites > 1 || g.external {
		// Keep a specialized entry point for shared or cross-package calls.
		fn := body.owner.fn
		header := observe.Lines(nil).Add(files, "", fn.Pos(), fn.Body.Lbrace+1)
		p.AddedLines += header.Lines + 1 // Closing brace.

		return
	}

	p.AddedLines += g.evaluations

	if len(body.kept) == 1 {
		// One expression can take the place of the old call on its line.
		switch body.kept[0].(type) {
		case *ast.ReturnStmt, *ast.ExprStmt:
			p.AddedLines--
		}
	}
}

// Use the original expression too. An SSA constant can be the
// result of evaluating a non-constant operand, e.g. len(audit()).
func keepEvaluations(site *observe.CallSite, out *observe.SpecializedCall) bool {
	args := site.Syntax.Args

	raw := site.Call.Call.Args
	if len(raw) != len(args) {
		sel, ok := ast.Unparen(site.Syntax.Fun).(*ast.SelectorExpr)
		if !ok || len(raw) != len(args)+1 || site.Call.Call.Signature().Recv() == nil {
			return false
		}

		args = append([]ast.Expr{sel.X}, args...)
	}

	for i, e := range args {
		tv := site.Info.Types[e]
		if tv.Value != nil || tv.IsNil() {
			continue
		}

		if _, id := ast.Unparen(e).(*ast.Ident); id {
			switch raw[i].(type) {
			case *ssa.Const, *ssa.Parameter, *ssa.Function:
				continue
			}
		}

		span := observe.Lines(nil).Add(site.Files, types.ExprString(e), e.Pos(), e.End())
		out.Evaluations = append(out.Evaluations, span)
	}

	return true
}

func (l *layerPlan) improves(d *index) bool {
	p := &l.plan

	core := l.chain[0]
	for _, owner := range l.chain {
		span := spanOf(owner.pkg, owner.fn, owner.fn.Name.Name)
		p.Removed = append(p.Removed, span)
	}

	p.Target = p.Removed[0]

	l.dependents(d, core)

	// A fixed guard on its own already has a diagnostic. When every
	// caller takes the same path, require a second declaration to go.
	if len(l.groups) == 1 && len(l.chain) == 1 && (p.Impact == nil || len(p.Impact.Unused) == 0) {
		return false
	}

	if countLines(p.Removed) <= p.AddedLines {
		return false
	}

	paths := "the only selected path"
	if len(l.groups) > 1 {
		paths = fmt.Sprintf("%d caller paths", len(l.groups))
	}

	p.Action = fmt.Sprintf("Specialize %s for %s. Decisions fall from %d to %d",
		p.Target.Name, paths, p.Before, p.After)
	p.Limits = append(
		p.Limits,
		"Preserve argument evaluation, result types, scope and error behavior. Share repeated work except for constant results.",
	)

	return true
}

func (l *layerPlan) functions() []*ssa.Function {
	functions := make([]*ssa.Function, len(l.chain))
	for i, owner := range l.chain {
		functions[i] = owner.routine.Function
	}

	return functions
}

// Keep dependencies of every surviving copy, including tests. Feed only
// the common cuts into the ordinary deletion and caller recheck engine.
func (l *layerPlan) dependents(d *index, core *function) {
	functions := l.functions()
	cuts := make(removals)
	cuts[functions[0]] = commonCuts(l.groups)
	l.dropOptions(cuts, d, core)
	d.impact(&l.plan, functions, cuts)
}

// A record used only to select a mode can lose its final reference when
// the callers pass direct literals. Leave computed or aliased arguments
// in place. The normal graph keeps types with other surviving clients.
func (l *layerPlan) dropOptions(c removals, d *index, core *function) {
	if len(l.chain) != 1 {
		return
	}

	params := core.routine.Function.Signature.Params()
	for i := range params.Len() {
		v := params.At(i)
		if _, ok := v.Type().Underlying().(*types.Struct); !ok {
			continue
		}

		if !slices.ContainsFunc(l.groups, func(g *bodyGroup) bool {
			return !slices.Contains(g.body.unusedParams(), v)
		}) {
			c.dropOption(d, core, v, i)
		}
	}
}

func (c removals) dropOption(d *index, core *function, v *types.Var, i int) {
	for _, field := range core.fn.Type.Params.List {
		if len(field.Names) == 1 && core.routine.Info.Defs[field.Names[0]] == v {
			c.add(core, field)
		}
	}

	for _, site := range core.routine.Calls {
		owner := d.byFunc[site.Call.Parent()]
		if owner == nil || site.Test {
			continue
		}

		if args := site.Syntax.Args; len(args) == core.routine.Function.Signature.Params().Len() {
			lit, ok := ast.Unparen(args[i]).(*ast.CompositeLit)
			if ok && simpleOptions(site.Info, lit) {
				c.add(owner, lit)
			}
		}
	}
}

func simpleOptions(info *types.Info, lit *ast.CompositeLit) bool {
	for _, e := range lit.Elts {
		if item, ok := e.(*ast.KeyValueExpr); ok {
			e = item.Value
		}

		if info.Types[e].Value == nil {
			return false
		}
	}

	return true
}
