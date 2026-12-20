// Package design compares alternative designs against the live, typed program.
package design

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

const (
	NarrowState       = "narrow_state"
	RepeatedWorkflow  = "repeated_workflow"
	PassThroughRecord = "pass_through_record"
	SpecializeLayer   = "specialize_layer"
)

// Keep design proposals separate from proven guard cuts. All alternatives
// share the same live declarations, typed calls, field uses and test roots.
type index struct {
	calls       map[string]*invocation
	dispatch    observe.DispatchInputs
	stateStores map[string][]*ssa.Store
	instances   map[string][]typeArguments
	*declarations
	functions []*function
	fields    map[string]deadcode.Field
}

type declarations struct {
	program  *deadcode.Program
	byFunc   map[*ssa.Function]*function
	byKey    map[string]*function
	packages map[string]*types.Package
}

type function struct {
	key     string
	pkg     *deadcode.Package
	fn      *ast.FuncDecl
	routine observe.Routine
}

type edit struct {
	pkg  *deadcode.Package
	pos  token.Pos
	plan observe.Refactoring
}

// Analyze issues conditional simplifications. None of these alternatives
// changes reachability for the other analyses in this scan.
func Analyze(program *deadcode.Program, report *observe.Report) []deadcode.Finding {
	d := index{
		declarations: &declarations{program: program, packages: make(map[string]*types.Package),
			byFunc: make(map[*ssa.Function]*function),
			byKey:  make(map[string]*function)},
		fields: maps.Collect(program.Fields),
	}

	for _, pkg := range program.Packages {
		if pkg != nil && pkg.TypesPkg != nil {
			d.packages[pkg.ImportPath] = pkg.TypesPkg
		}
	}

	for pkg, r := range program.Functions {
		fn := r.Function.Syntax().(*ast.FuncDecl)
		owner := &function{
			pkg:     pkg,
			fn:      fn,
			routine: r,
			key:     r.Function.Object().(*types.Func).FullName(),
		}
		d.functions = append(d.functions, owner)
		d.byFunc[r.Function] = owner
		d.byKey[owner.key] = owner
	}

	slices.SortFunc(d.functions, func(a, b *function) int {
		return cmp.Or(
			cmp.Compare(a.pkg.ImportPath, b.pkg.ImportPath),
			cmp.Compare(a.fn.Pos(), b.fn.Pos()),
		)
	})

	return d.findings(program.Scenarios, report)
}

func packageType(t *types.Named) bool {
	o := t.Obj()
	return o.Pkg() != nil && o.Parent() == o.Pkg().Scope()
}

// Export data can supply distinct go/types objects for one package
// declaration. Keep aliases, local declarations and instantiations apart.
func (d *declarations) named(t types.Type) *types.Named {
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}

	o := named.Obj()
	if !packageType(named) || named.TypeArgs().Len() > 0 {
		return named
	}

	pkg := d.packages[o.Pkg().Path()]
	if pkg == nil || pkg == o.Pkg() {
		return named
	}

	if original, ok := pkg.Scope().Lookup(o.Name()).(*types.TypeName); ok {
		if resolved, ok := original.Type().(*types.Named); ok {
			return resolved
		}
	}

	return named
}

func (d *declarations) callee(pkg *deadcode.Package, call *ast.CallExpr) *function {
	fn := typeutil.StaticCallee(pkg.TypesInfo, call)
	if fn == nil {
		return nil
	}

	return d.byKey[fn.FullName()]
}

func spanOf(pkg *deadcode.Package, n ast.Node, name string) observe.Span {
	return observe.Lines(nil).Add(pkg.FSet, name, n.Pos(), n.End())
}

func (d *index) findings(cases observe.Scenarios, report *observe.Report) []deadcode.Finding {
	families := [][]edit{
		d.narrowStates(),
		d.representations(),
		d.workflows(),
		d.layers(cases),
	}

	var findings []deadcode.Finding

	for _, proposals := range families {
		for _, edit := range proposals {
			findings = append(findings, edit.finding(report))
		}
	}

	return findings
}

// Every proposal starts from the original program. Count each physical
// line just once, even when removing a helper also removes a nested guard.
func (e edit) finding(report *observe.Report) deadcode.Finding {
	p := e.plan
	p.Position = e.pkg.FSet.PositionFor(e.pos, false).String()
	p.RemovedLines = countLines(p.Removed)

	if p.Kind == NarrowState {
		if p.RemovedLines > 0 {
			p.Limits = append(
				p.Limits,
				"Removed lines measure unreachable fallback spans and their dependencies. The cost of the new typed boundary is unknown.",
			)
		}
	} else {
		p.NetLines = p.RemovedLines - p.AddedLines
	}

	if report != nil {
		report.Refactorings = append(report.Refactorings, p)
	}

	message := strings.TrimSuffix(p.Action, ".")
	if p.Kind != NarrowState {
		message += observe.LineEstimate(p.NetLines)
	}

	return deadcode.Finding{Kind: p.Kind, Pos: e.pos, FSet: e.pkg.FSet, Message: message}
}

func countLines(spans []observe.Span) int {
	lines := make(observe.Lines)

	for _, span := range spans {
		for i := range span.Lines {
			lines[token.Position{Filename: span.Start.Filename, Line: span.Start.Line + i}] = struct{}{}
		}
	}

	return len(lines)
}

type removals map[*ssa.Function][]observe.Exclusion

func (c removals) add(owner *function, n ast.Node) {
	fn := owner.routine.Function
	c[fn] = append(c[fn], observe.Exclusion{Start: n.Pos(), End: n.End()})
}

// Apply the proven exclusions to a private view of the existing call graph.
// The enclosing structural change and its costs remain a separate estimate.
func (d *index) impact(p *observe.Refactoring, functions []*ssa.Function, cuts removals) {
	result := d.program.Specialize(
		observe.Removal{Position: p.Target.Position, Kind: p.Kind},
		functions,
		cuts,
	)
	p.Tests = slices.Concat(p.Tests, result.Tests, result.TestHelpers)
	p.Removed = append(p.Removed, result.Unused...)

	for _, more := range result.Cascade {
		p.Removed = append(p.Removed, more.Statements)
		p.Removed = append(p.Removed, more.Unused...)
	}

	if result.Lines > 0 || len(result.TestOnly) > 0 || len(result.Signatures) > 0 {
		p.Impact = &result
	}
}

// A second incoming edge at a join can bypass the condition.
func edgeDominates(edge, target *ssa.BasicBlock) bool {
	return len(edge.Preds) == 1 && edge.Dominates(target)
}

func (d *index) recheck(p *observe.Refactoring, cuts removals) {
	if len(cuts) == 0 {
		return
	}

	var roots []*ssa.Function

	for _, f := range d.functions {
		if len(cuts[f.routine.Function]) > 0 {
			roots = append(roots, f.routine.Function)
		}
	}

	d.impact(p, roots, cuts)
}
