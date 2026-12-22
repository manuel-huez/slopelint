// Package design checks the types written to and received through interface fields.
package design

import (
	"cmp"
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

const NarrowState = "narrow_state"

// Keep design proposals separate from proven guard cuts. All alternatives
// share the same live declarations, typed calls, field uses and test roots.
type index struct {
	delivery    *delivery.Index
	findings    []deadcode.Finding
	report      *observe.Report
	dispatch    observe.DispatchInputs
	stateStores map[string][]*ssa.Store
	instances   map[string][]typeArguments
	functions   []*function
	program     *deadcode.Program
	byFunc      map[*ssa.Function]*function
	byKey       map[string]*function
	astutil.Packages
}

type function struct {
	key     string
	pkg     *deadcode.Package
	fn      *ast.FuncDecl
	routine observe.Routine
}

func (owner *function) name() string {
	if owner.fn.Recv != nil {
		return owner.key
	}

	return owner.fn.Name.Name
}

// Analyze reports repeated type checks and proven unreachable queue fallbacks.
func Analyze(program *deadcode.Program, report *observe.Report) []deadcode.Finding {
	d := index{
		program:  program,
		report:   report,
		Packages: make(astutil.Packages),
		byFunc:   make(map[*ssa.Function]*function),
		byKey:    make(map[string]*function),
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

	d.narrowStates()

	return d.findings
}

func spanOf(pkg *deadcode.Package, n ast.Node, name string) observe.Span {
	return observe.Lines(nil).Add(pkg.FSet, name, n.Pos(), n.End())
}

// A fallback and the helpers it makes unreachable can overlap.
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

	p.RemovedLines = countLines(p.Removed)

	if result.Lines > 0 || len(result.TestOnly) > 0 || len(result.Signatures) > 0 {
		p.Impact = &result
	}
}
