package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// A proposal replaces one nominal record, not all structurally similar
// records. Separate proposals start from the original declarations.
type representation struct {
	*recordCopy
	pkg          *deadcode.Package
	spec         *ast.TypeSpec
	converters   []*function
	literals     map[*ast.CompositeLit]bool
	dropped      map[*function]bool
	consumers    map[*function]bool
	replacements observe.Lines
	exported     bool
	plan         observe.Refactoring
}

func (d *index) representations() []edit {
	r := recordCopies{declarations: d.declarations, results: make(map[*function][]recordSlot)}
	bySource := make(map[*types.Named][]*recordCopy)
	byTarget := make(map[*types.Named]*representation)

	var order []*representation

	for m := range r.copies(d.functions) {
		if m.instance == nil {
			bySource[m.from] = append(bySource[m.from], m)
			if !directRecordUses(m.fn) {
				continue
			}
		}

		p := byTarget[m.to]
		if p == nil {
			p = r.proposal(m)
			if p == nil {
				continue
			}

			byTarget[m.to] = p
			order = append(order, p)
		}

		if m.from == p.from && slices.Equal(m.slots, p.slots) {
			p.producer(m)
		}
	}

	for _, p := range order {
		p.dependencies(&r)
	}

	d.recordUses(byTarget)

	var out []edit

	for _, p := range order {
		if byTarget[p.to] != nil && len(p.consumers) > 0 {
			p.describe(bySource, byTarget)
			d.checkReaders(p)
			out = append(out, edit{pkg: p.pkg, pos: p.spec.Name.Pos(), plan: p.plan})
		}
	}

	return out
}

func (p *representation) producer(m *recordCopy) {
	if m.instance == nil {
		p.converters = append(p.converters, m.fn)
		return
	}

	if p.literals == nil {
		p.literals = make(map[*ast.CompositeLit]bool)
	}

	p.literals[m.instance] = true
	p.plan.Removed = append(
		p.plan.Removed,
		spanOf(m.fn.pkg, m.instance, m.fn.fn.Name.Name+" literal"),
	)
	p.replacements.Add(m.fn.pkg.FSet, "", m.instance.Pos(), m.instance.Pos()+1)
}

func directRecordUses(owner *function) bool {
	return owner != nil && !owner.routine.CompileOnlyUse &&
		slices.ContainsFunc(owner.routine.Calls, func(site observe.CallSite) bool {
			return site.Production
		})
}

func (r *recordCopies) proposal(m *recordCopy) *representation {
	if m.to.NumMethods() != 0 || m.projection() && m.to.Obj().Exported() {
		return nil
	}

	pkg, spec, observed := r.program.TypeDeclaration(m.to)
	if spec == nil {
		return nil
	}

	// A direct conversion also counts as a whole-record read. It
	// preserves the layout. All other uses still need source checks.
	if observed && !m.sameLayout() {
		return nil
	}

	target := spanOf(pkg, spec, spec.Name.Name)

	return &representation{
		recordCopy: m, pkg: pkg, spec: spec, replacements: make(observe.Lines),
		dropped:   make(map[*function]bool),
		consumers: make(map[*function]bool),
		plan: observe.Refactoring{
			Kind: PassThroughRecord, Target: target, Removed: []observe.Span{target},
		},
	}
}

func (m *recordCopy) sameLayout() bool {
	for i, slot := range m.slots {
		if i != slot.field {
			return false
		}
	}

	return types.Identical(m.from.Underlying(), m.to.Underlying())
}

// Removing the converter can orphan constructors and scalar accessors.
// Keep the replacement type and every helper with another production use.
func (p *representation) dependencies(r *recordCopies) {
	var converters []*ssa.Function
	for _, fn := range p.converters {
		converters = append(converters, fn.routine.Function)
		p.drop(fn)
	}

	helpers, tests := r.program.Bypass(p.from, p.to, converters)

	p.plan.Tests = tests
	for _, fn := range helpers {
		if owner := r.byFunc[fn]; owner != nil && len(r.results[owner]) > 0 && !p.dropped[owner] {
			p.drop(owner)
		}
	}
}

func (p *representation) drop(owner *function) {
	p.dropped[owner] = true
	p.exported = p.exported || owner.fn.Name.IsExported()
	p.plan.Removed = append(p.plan.Removed, spanOf(owner.pkg, owner.fn, owner.fn.Name.Name))
}

// Check source uses too. A generated declaration, an indirect caller or a
// second way of constructing the target can keep its identity observable.
func (d *index) recordUses(active map[*types.Named]*representation) {
	for _, pkg := range d.program.Packages {
		if pkg == nil {
			continue
		}

		for _, decl := range pkg.ProductionDecls {
			if len(active) == 0 {
				return
			}

			var owner *function

			if fn, ok := decl.(*ast.FuncDecl); ok {
				if obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok {
					owner = d.byKey[obj.FullName()]
				}
			}

			ast.PreorderStack(decl, nil, func(node ast.Node, stack []ast.Node) bool {
				expr, ok := node.(ast.Expr)
				if !ok {
					return true
				}

				tv := pkg.TypesInfo.Types[expr]

				typ := d.Named(tv.Type)
				if p := active[typ]; p != nil && !p.dropped[owner] &&
					!p.accept(d.declarations, owner, expr, tv.IsType(), stack) {
					delete(active, typ)
				}

				return true
			})
		}
	}
}

func (p *representation) accept(
	d *declarations,
	owner *function,
	expr ast.Expr,
	isType bool,
	stack []ast.Node,
) bool {
	if owner == nil || owner.routine.TargetDependent || len(stack) == 0 {
		return false
	}

	if p.projection() && owner != p.fn {
		return false
	}

	if isType {
		return p.typeUse(owner, expr, stack)
	}

	if !p.original(d, owner, expr, stack) {
		return false
	}

	if sel, ok := stack[len(stack)-1].(*ast.SelectorExpr); ok {
		return p.read(owner, sel, stack[:len(stack)-1])
	}

	return p.forward(d, owner.pkg, expr, stack[len(stack)-1])
}

// A conversion must be one of the checked producers. Replacing it
// cannot change the relative order of effects in the statement.
func (p *representation) original(
	d *declarations,
	owner *function,
	expr ast.Expr,
	stack []ast.Node,
) bool {
	switch x := expr.(type) {
	case *ast.CompositeLit:
		if !p.literals[x] || laterEffect(expr, stack) {
			return false
		}
	case *ast.CallExpr:
		if !p.conversion(d, owner, x) || laterEffect(expr, stack) {
			return false
		}

		p.change(owner, x.Fun)
	}

	return true
}

func (p *representation) conversion(d *declarations, owner *function, call *ast.CallExpr) bool {
	if !slices.Contains(p.converters, d.callee(owner.pkg, call)) {
		return false
	}

	info := owner.routine.Info
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && len(call.Args) == 0 {
		return info.Selections[sel] != nil && info.Selections[sel].Kind() == types.MethodVal &&
			d.Named(info.TypeOf(sel.X)) == p.from
	}

	return len(call.Args) == 1 && d.Named(info.TypeOf(call.Args[0])) == p.from
}

// Replacing project(x) with x removes the call's sequencing point.
// A later reset(&x) in the same statement could then run before the read.
func laterEffect(expr ast.Expr, stack []ast.Node) bool {
	for _, parent := range slices.Backward(stack) {
		stmt, ok := parent.(ast.Stmt)
		if !ok {
			continue
		}

		// Nested statements run after this expression. The hazard is
		// limited to peers evaluated in the same statement.
		found := false

		ast.Inspect(stmt, func(node ast.Node) bool {
			if found || node == nil {
				return false
			}

			switch op := node.(type) {
			case *ast.BlockStmt, *ast.FuncLit:
				return false
			case *ast.CallExpr:
				found = op.Pos() >= expr.End()
			case *ast.UnaryExpr:
				found = op.Op == token.ARROW && op.Pos() >= expr.End()
			}

			return !found
		})

		return found
	}

	return false
}

func (p *representation) forward(
	d *declarations,
	pkg *deadcode.Package,
	expr ast.Expr,
	parent ast.Node,
) bool {
	switch parent := parent.(type) {
	case *ast.ParenExpr:
		return true
	case *ast.AssignStmt:
		return p.assignment(d, pkg, expr, parent)
	case *ast.CallExpr:
		if p.projection() {
			return false
		}

		fn := d.callee(pkg, parent)

		i := slices.Index(parent.Args, expr)
		if !directRecordUses(fn) || i < 0 {
			return false
		}

		params := fn.routine.Function.Signature.Params()

		return i < params.Len() && d.Named(params.At(i).Type()) == p.to
	}

	return false
}

func (p *representation) assignment(
	d *declarations,
	pkg *deadcode.Package,
	expr ast.Expr,
	parent *ast.AssignStmt,
) bool {
	if len(parent.Lhs) != len(parent.Rhs) {
		return false
	}

	i := slices.Index(parent.Rhs, expr)
	if i < 0 {
		i = slices.Index(parent.Lhs, expr)
		if i < 0 || d.Named(pkg.TypesInfo.TypeOf(parent.Rhs[i])) != p.to {
			return false
		}
	}

	id, _ := parent.Lhs[i].(*ast.Ident)

	if id == nil {
		return false
	}

	v, ok := pkg.TypesInfo.ObjectOf(id).(*types.Var)

	return ok && v.Parent() != nil && v.Parent() != pkg.TypesPkg.Scope() &&
		d.Named(v.Type()) == p.to
}

func (p *representation) typeUse(owner *function, expr ast.Expr, stack []ast.Node) bool {
	// A literal's type is part of the expression being replaced.
	if lit, ok := stack[len(stack)-1].(*ast.CompositeLit); ok {
		return p.literals[lit]
	}

	fn, pkg := owner.fn, owner.pkg

	switch parent := stack[len(stack)-1].(type) {
	case *ast.Field:
		if p.projection() || parent.Type != expr || !directRecordUses(owner) ||
			!slices.Contains(fn.Type.Params.List, parent) {
			return false
		}
	case *ast.ValueSpec:
		if parent.Type != expr || len(parent.Values) != 0 {
			return false
		}
	default:
		return false
	}

	if !p.visible(pkg) {
		return false
	}

	p.change(owner, expr)

	return true
}

func (p *representation) visible(pkg *deadcode.Package) bool {
	from := p.from.Obj()

	return from.Pkg().Path() == pkg.ImportPath ||
		from.Exported() && slices.ContainsFunc(pkg.TypesPkg.Imports(),
			func(imp *types.Package) bool { return imp.Path() == from.Pkg().Path() })
}

func (p *representation) read(owner *function, sel *ast.SelectorExpr, stack []ast.Node) bool {
	info := owner.pkg.TypesInfo

	s := info.Selections[sel]
	if s == nil || s.Kind() != types.FieldVal || len(s.Index()) != 1 {
		return false
	}

	source := p.sourceField(s.Index()[0])
	if !deadcode.ReadOnlyField(info, sel, stack) ||
		(!source.Exported() && source.Pkg() != owner.pkg.TypesPkg) {
		return false
	}

	if source.Name() != sel.Sel.Name {
		p.change(owner, sel.Sel)
	} else if !p.consumers[owner] {
		span := spanOf(owner.pkg, sel.Sel, owner.fn.Name.Name)
		p.plan.Evidence = append(p.plan.Evidence, span)
	}

	p.consumers[owner] = true

	return true
}

func (p *representation) change(owner *function, n ast.Node) {
	span := spanOf(owner.pkg, n, owner.fn.Name.Name)
	p.plan.Evidence = append(p.plan.Evidence, span)
}

func (p *representation) sourceField(i int) *types.Var {
	return p.from.Underlying().(*types.Struct).Field(p.slots[i].field)
}

func (p *representation) describe(
	bySource map[*types.Named][]*recordCopy,
	active map[*types.Named]*representation,
) {
	from, to := p.name(p.from), p.name(p.to)

	var names []string

	for _, fn := range p.converters {
		names = append(names, fn.fn.Name.Name)
	}

	if len(p.literals) > 0 {
		names = append(names, "inline field copies")
	}

	p.plan.Action = fmt.Sprintf(
		"Use %s in place of %s and bypass %s",
		from,
		to,
		strings.Join(names, ", "),
	)
	p.plan.Steps = []string{
		"Pass the original value to each reader. Update its field selections and keep every check without a matching caller guard.",
	}

	if p.projection() {
		p.plan.Steps = []string{
			"Read the original fields locally. Preserve the value at the copy site and keep additional fields private.",
		}
		p.plan.Limits = append(
			p.plan.Limits,
			"The original record has extra fields. Keep them inside the function and check the cost of copying the larger value.",
		)
	}

	output := p.to.Underlying().(*types.Struct)
	for i := range p.slots {
		target, source := output.Field(i).Name(), p.sourceField(i).Name()
		diff := fmt.Sprintf("%s.%s comes from %s.%s", to, target, from, source)
		p.plan.Differences = append(p.plan.Differences, diff)
	}

	p.paths(bySource, active)
	p.plan.AddedLines = len(p.replacements)

	if len(p.plan.Tests) > 0 {
		p.plan.Steps = append(
			p.plan.Steps,
			"Move any useful assertions in the listed tests to the surviving readers.",
		)
	}

	if p.exported || p.to.Obj().Exported() {
		p.plan.Limits = append(
			p.plan.Limits,
			"Check users of exported names outside the analyzed program.",
		)
	}
}

func (p *representation) name(typ *types.Named) string {
	return types.TypeString(typ, types.RelativeTo(p.pkg.TypesPkg))
}

// Compose each consumer's field indexes with the previous mapping. Follow
// a longer chain only while each intermediate has a verified producer.
func (p *representation) paths(
	bySource map[*types.Named][]*recordCopy,
	active map[*types.Named]*representation,
) {
	path := []string{p.name(p.from), p.name(p.to)}
	seen := map[*types.Named]bool{p.from: true, p.to: true}
	current, slots := p, p.slots

	// Report a full chain at its first step only. Each later proposal
	// still shows its direct composition in the original program.
	for current != nil {
		var tail *recordCopy

		for _, next := range bySource[current.to] {
			if !current.consumers[next.fn] || seen[next.to] {
				continue
			}

			mapped := make([]recordSlot, len(slots))
			fields := make([]string, len(slots))
			dest := next.to.Underlying().(*types.Struct)

			for i, slot := range next.slots {
				mapped[i] = slots[slot.field]
				field := dest.Field(i).Name()
				origin := p.from.Underlying().(*types.Struct).Field(mapped[i].field).Name()
				fields[i] = fmt.Sprintf("%s.%s from %s.%s", p.name(next.to), field, path[0], origin)
			}

			via := fmt.Sprintf("%s carries %s.", next.fn.fn.Name.Name, strings.Join(fields, ", "))
			p.plan.Steps = append(p.plan.Steps, via)

			if len(bySource[current.to]) == 1 {
				tail = next
				slots = mapped
			}
		}

		if tail == nil {
			break
		}

		path = append(path, p.name(tail.to))
		if active[p.from] != nil {
			break
		}

		seen[tail.to] = true
		current = active[tail.to]
	}

	p.plan.Steps = append(p.plan.Steps, strings.Join(path, " → "))
}
