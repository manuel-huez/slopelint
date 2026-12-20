package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// A part owns the change at one step and the adapter immediately
// before it. A leading adapter can always stay with the caller.
type workflowPart struct {
	before, body []string
	stop         bool
	params       map[string]int // earlier step supplying the same input, or -1
	repeated     []observe.Span
}

// A parameter is paid for once inside the selected region. A use
// before its first step cannot supply that parameter from inside it.
func (p workflowPart) saving(first int) int {
	delta := len(p.repeated) - len(p.before) - len(p.body)
	for _, earlier := range p.params {
		if earlier < first {
			delta--
		}
	}

	return delta
}

func (p workflowPart) additions(first, col int) []string {
	var out []string

	for _, arg := range slices.Sorted(maps.Keys(p.params)) {
		if p.params[arg] < first {
			out = append(
				out,
				fmt.Sprintf(
					"Accept %s of step %d from the caller or preceding callback",
					arg,
					col+1,
				),
			)
		}
	}

	return append(out, p.body...)
}

// The first body supplies the template. Charge a particular source
// line once. Helpers used elsewhere must remain available to their callers.
func (g *workflowGroup) repeatedLines(f *workflowFamily, parts []workflowPart) {
	lines := make(observe.Lines)

	for col := range parts {
		same := !slices.ContainsFunc(
			f.members,
			func(l workflowLane) bool { return l.shared[col].detail != f.members[0].shared[col].detail },
		)
		for i, member := range f.members {
			step := member.shared[col]

			b := g.search.bodies[step.owner()]
			if b != member.root && b.onlyCaller() == nil {
				continue
			}

			positions := b.sourceLines(step, same)

			if col == 0 && member.output != nil {
				lit := member.output.literal

				positions = append(positions, lit.Lbrace, lit.Rbrace)
				for _, field := range lit.Elts {
					positions = append(positions, field.Pos())
				}
			}

			repeated := b.countStep(lines, step, positions)
			if i > 0 {
				parts[col].repeated = append(parts[col].repeated, repeated...)
			}
		}
	}
}

func (g *workflowGroup) estimate(f *workflowFamily, parts []workflowPart) {
	start, last, tail := f.localWork()

	w := g.plan.Workflow
	g.repeatedLines(f, parts)

	first, end := f.boundary(parts[:last], start, tail)
	if first >= end {
		w.Limit = "Keep deferred cleanup in its original function. No independent extraction was found after registration."
		if start == 0 {
			w.Limit = "Keep each early exit with its caller. No independent extraction was found around it."
		}

		return
	}

	if start > 0 {
		w.Limit = "Keep deferred registration and the work before it in their original scope."
	}

	w.FirstStep, w.LastStep = first+1, end

	w.Additions = []string{
		fmt.Sprintf("Define a helper for steps %d–%d using member 1", first+1, end),
	}
	for _, source := range f.external(first, end) {
		w.Additions = append(w.Additions, "Pass "+source+" from the caller")
	}

	for i := first; i < end; i++ {
		if i > first {
			w.Additions = append(w.Additions, parts[i].before...)
		}

		w.Additions = append(w.Additions, parts[i].additions(first, i)...)
		g.plan.Removed = append(g.plan.Removed, parts[i].repeated...)
	}

	var checks []string

	if output := f.members[0].output; output != nil {
		w.Additions = append(w.Additions, "Return the constructed "+output.typ.Obj().Name())
	} else if end < last || tail {
		checks = f.callerChecks(first, end)

		w.Additions = append(w.Additions, "Return intermediate values for the remaining work")
	}

	w.Additions = append(w.Additions, "Close the shared helper")
	for _, name := range g.names {
		w.Additions = append(w.Additions, "Call the helper from "+name)
		for _, check := range checks {
			w.Additions = append(w.Additions, check+name)
		}
	}
}

// A shorter connected section may avoid several adapters. Score every
// bounded interval, charging for values crossing its boundary. Keep
// state transitions together and prefer the larger region on ties.
func (f *workflowFamily) boundary(parts []workflowPart, start int, tail bool) (int, int) {
	if f.state || f.members[0].output != nil {
		if len(parts) > 1 &&
			slices.ContainsFunc(parts[1:], func(p workflowPart) bool { return p.stop }) {
			return 0, 0
		}

		return start, len(parts)
	}

	return f.bestInterval(parts, start, tail)
}

// A callback cannot return from its caller. Never cross an unmatched
// early exit. A connected section on either side can still be priced.
func (f *workflowFamily) bestInterval(parts []workflowPart, start int, tail bool) (int, int) {
	lo, hi, best := 0, 0, math.MinInt

	for i := start; i < len(parts); i++ {
		delta := len(parts[i].before)
		for j := i; j < len(parts); j++ {
			p := parts[j]
			if j > i && p.stop {
				break
			}

			delta += p.saving(i)

			end := j + 1
			if end-i < workflowStages || delta < best {
				continue
			}

			if !f.extractable(i, end) {
				continue
			}

			score := delta - f.transfers(i, end, tail || end < len(parts))

			if score > best || score == best && end-i > hi-lo {
				lo, hi, best = i, end, score
			}
		}
	}

	return lo, hi
}

func (f *workflowFamily) transfers(first, end int, remaining bool) int {
	count := len(f.external(first, end))
	if remaining {
		count += 1 + len(f.callerChecks(first, end))*len(f.members)
	}

	return count
}

// A caller with work left must stop if the helper exits early. A
// single check per outcome in each caller can cover multiple exits.
func (f *workflowFamily) callerChecks(first, end int) []string {
	var fail, stop bool

	for _, l := range f.members {
		for _, step := range l.shared[first:end] {
			if step.checksError() {
				fail = true
			} else if step.earlyExit() {
				stop = true
			}
		}
	}

	var checks []string
	if fail {
		checks = append(
			checks,
			"Propagate errors before the remaining work in ",
			"Return the error in ",
			"Close the error check in ",
		)
	}

	if stop {
		checks = append(
			checks,
			"Check the helper's stop result in ",
			"Return early in ",
			"Close the stop check in ",
		)
	}

	return checks
}

func (step *workflowStep) checksError() bool {
	return strings.HasPrefix(step.action, "check error ==")
}

func (step *workflowStep) earlyExit() bool {
	cond, ok := step.ins.(*ssa.If)
	if !ok {
		return false
	}

	other := 0
	if step.taken {
		other = 1
	}

	instructions := cond.Block().Succs[other].Instrs
	_, returns := instructions[len(instructions)-1].(*ssa.Return)

	return returns
}

// Standalone calls and writes are possible boundaries. Do not start
// inside a helper's return or end on one operand of a condition.
func (f *workflowFamily) extractable(first, end int) bool {
	l := f.members[0]
	if !l.shared[first].anchor {
		return false
	}

	last := l.shared[end-1]
	if _, guard := last.ins.(*ssa.If); !last.anchor && !guard {
		return false
	}

	return l.connected(f.links, f.reuse, first, end)
}

func (f *workflowFamily) external(first, end int) []string {
	var params []string

	for _, e := range f.links {
		if e.from < first && e.to >= first && e.to < end {
			key := e.source()
			if !slices.Contains(params, key) {
				params = append(params, key)
			}
		}
	}

	return params
}

// A direct return of the final call already supplies the helper's
// output. An aggregate assembled by the caller still needs a transfer.
func (l workflowLane) returnsCall() bool {
	n := len(l.shared)
	exit := l.shared[n-1].ins.(*ssa.Return)

	call, ok := l.shared[n-2].ins.(*ssa.Call)
	if !ok || exit.Parent() != l.root.fn || call.Parent() != exit.Parent() {
		return false
	}

	for i, v := range exit.Results {
		if producer, slot := observe.ResultCallSlot(v); producer != call || slot != i {
			return false
		}
	}

	return true
}

// A deferred call belongs to the function that registered it, never
// to an ordinary adapter. Leave the prefix through that registration
// in place. A registration in a nested frame blocks this extraction.
func (l workflowLane) localPrefix() (int, bool) {
	first, after := 0, 0
	for _, step := range l.path {
		if after == len(l.shared) {
			return first, true
		}

		if step == l.shared[after] {
			after++
		}

		if _, deferred := step.ins.(*ssa.Defer); deferred {
			if step.owner() != l.root.fn {
				return len(l.shared), true
			}

			first = after
		}
	}

	return first, false
}

// Keep terminal returns local, even if the types agree.
func (f *workflowFamily) localWork() (int, int, bool) {
	first, last := 0, len(f.members[0].shared)
	tail := false

	for _, member := range f.members {
		keep, more := member.localPrefix()
		first = max(first, keep)
		tail = tail || more
	}

	if f.state && first > 0 {
		return last, last, true
	}

	if _, returned := f.members[0].shared[last-1].ins.(*ssa.Return); returned {
		last--
		tail = tail ||
			slices.ContainsFunc(f.members, func(l workflowLane) bool { return !l.returnsCall() })
	}

	return first, last, tail
}

func (b *workflowBody) countStep(
	lines observe.Lines,
	step *workflowStep,
	positions []token.Pos,
) []observe.Span {
	files := b.owner.routine.Files

	var spans []observe.Span

	caption := b.fn.String() + " " + step.description()

	for _, pos := range positions {
		if !pos.IsValid() || files.File(pos) == nil {
			continue
		}

		n := len(lines)

		span := lines.Add(files, caption, pos, pos+1)
		if len(lines) > n {
			spans = append(spans, span)
		}
	}

	return spans
}

// Charge a repeated operation at its source, including simple arguments
// on separate lines. Never swallow an entire callback or record literal
// into the enclosing call. Nested operations have their own evidence.
func (b *workflowBody) sourceLines(step *workflowStep, same bool) []token.Pos {
	switch site := step.ins.(type) {
	case ssa.CallInstruction:
		if !step.anchor {
			return nil
		}

		return step.callLines(site)
	case *ssa.Store:
		return []token.Pos{step.position()}
	case *ssa.If:
		if same && step.checksError() {
			return b.guardLines(step.position())
		}
	}

	return nil
}

// Three nested calls in one expression are not a workflow. Count
// distinct statements and the separate fields of a constructed record.
// Use syntax rather than line breaks, including for compact one-line Go.
func (l workflowLane) substantial() bool {
	sites := map[ast.Node]bool{}
	writes := 0
	local := false

	for _, step := range l.shared {
		if !step.anchor {
			continue
		}

		switch op := step.ins.(type) {
		case *ssa.Store:
			writes++
		case ssa.CallInstruction:
			step.locate(op)

			if step.statement != nil {
				sites[step.statement] = true
			}
		}
		// Forwarding to a matching helper is not another implementation.
		local = local || step.owner() == l.root.fn
		if local && len(sites)+writes >= workflowStages {
			return true
		}
	}

	return false
}

func (step *workflowStep) locate(site ssa.CallInstruction) {
	if step.call != nil {
		return
	}

	pos := site.Common().Pos()

	ast.PreorderStack(step.owner().Syntax(), nil, func(n ast.Node, stack []ast.Node) bool {
		if pos < n.Pos() || pos >= n.End() {
			return false
		}

		call, ok := n.(*ast.CallExpr)
		if !ok || call.Lparen != pos {
			return true
		}

		step.call = call

		for i, node := range slices.Backward(stack) {
			switch node.(type) {
			case *ast.KeyValueExpr:
				if i > 0 {
					step.literal, _ = stack[i-1].(*ast.CompositeLit)
				}

				step.statement = node

				return false
			case ast.Stmt:
				step.statement = node
				return false
			}
		}

		return false
	})
}

func (step *workflowStep) callLines(site ssa.CallInstruction) []token.Pos {
	out := []token.Pos{site.Common().Pos()}
	step.locate(site)

	if step.call == nil {
		return out
	}

	for _, arg := range step.call.Args {
		switch arg.(type) {
		case *ast.BasicLit, *ast.Ident, *ast.SelectorExpr:
			out = append(out, arg.Pos())
		}
	}

	return append(out, step.call.Rparen)
}

// Only the identical, immediate error exit belongs to a shared check.
// A different return, cleanup call or wrapped error stays local.
func (b *workflowBody) guardLines(pos token.Pos) []token.Pos {
	for node := range ast.Preorder(b.fn.Syntax()) {
		branch, ok := node.(*ast.IfStmt)
		if !ok || branch.Init != nil || branch.Else != nil || len(branch.Body.List) != 1 {
			continue
		}

		cmp, ok := branch.Cond.(*ast.BinaryExpr)
		if !ok || cmp.OpPos != pos || cmp.Op != token.NEQ {
			continue
		}

		exit, ok := branch.Body.List[0].(*ast.ReturnStmt)
		if ok && simpleExit(exit) {
			return []token.Pos{branch.Pos(), exit.Pos(), branch.Body.Rbrace}
		}
	}

	return nil
}

func simpleExit(exit *ast.ReturnStmt) bool {
	for _, v := range exit.Results {
		if _, ok := v.(*ast.Ident); !ok {
			return false
		}
	}

	return true
}
