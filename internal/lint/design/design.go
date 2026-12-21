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

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/delivery"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

const (
	NarrowState      = "narrow_state"
	RepeatedWorkflow = "repeated_workflow"
)

// Keep design proposals separate from proven guard cuts. All alternatives
// share the same live declarations, typed calls, field uses and test roots.
type index struct {
	delivery    *delivery.Index
	guards      []deadcode.Finding
	calls       map[string]*invocation
	dispatch    observe.DispatchInputs
	stateStores map[string][]*ssa.Store
	instances   map[string][]typeArguments
	*declarations
	functions []*function
	fields    map[string]deadcode.Field
}

type declarations struct {
	program *deadcode.Program
	byFunc  map[*ssa.Function]*function
	byKey   map[string]*function
	astutil.Packages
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
		declarations: &declarations{program: program, Packages: make(astutil.Packages),
			byFunc: make(map[*ssa.Function]*function),
			byKey:  make(map[string]*function)},
		fields: maps.Collect(program.Fields),
	}

	for _, pkg := range program.Packages {
		if pkg != nil && pkg.TypesPkg != nil {
			d.Packages[pkg.ImportPath] = pkg.TypesPkg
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

	proposals := append(d.narrowStates(), d.workflows()...)
	findings := d.guards

	for _, e := range proposals {
		findings = append(findings, e.finding(report))
	}

	return findings
}

func spanOf(pkg *deadcode.Package, n ast.Node, name string) observe.Span {
	return observe.Lines(nil).Add(pkg.FSet, name, n.Pos(), n.End())
}

// Every proposal starts from the original program. Count each physical
// line just once, even when removing a helper also removes a nested guard.
func (e edit) finding(report *observe.Report) deadcode.Finding {
	p := e.plan
	p.Position = e.pkg.FSet.PositionFor(e.pos, false).String()

	if len(p.Removed) > 0 {
		p.RemovedLines = countLines(p.Removed)
		p.Limits = append(
			p.Limits,
			"Removed lines measure unreachable fallback spans and their dependencies. The cost of the new typed boundary is unknown.",
		)
	}

	if report != nil {
		report.Refactorings = append(report.Refactorings, p)
	}

	message := strings.TrimSuffix(p.Action, ".")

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

// A second incoming edge at a join can bypass the condition.
func edgeDominates(edge, target *ssa.BasicBlock) bool {
	return len(edge.Preds) == 1 && edge.Dominates(target)
}

func (d *index) recheck(p *observe.Refactoring, cuts removals, limit int) {
	if len(cuts) == 0 {
		return
	}

	result := d.program.FallbackImpact(
		observe.Removal{Position: p.Target.Position, Kind: p.Kind},
		cuts,
		limit,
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
