package observe

import (
	"fmt"
	"go/token"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// An edit redirects one edge after its condition has been evaluated.
// The paths must return immediately or meet at the same program point.
// In the latter case the only values that can differ are the join's Phis.
type alternative struct {
	branch  *ssa.If
	values  []branchValue
	returns [2]token.Pos
}

type branchValue struct {
	sides  [2]ssa.Value
	result int
	join   *ssa.Phi
}

func compareArms(branch *ssa.If) alternative {
	a := alternative{branch: branch}
	b := branch.Block()
	left, right := b.Succs[0], b.Succs[1]

	x, y := pureExit(left), pureExit(right)
	if x != nil && y != nil {
		a.returns = [2]token.Pos{x.Pos(), y.Pos()}
		for i, v := range x.Results {
			if v != y.Results[i] {
				a.values = append(
					a.values,
					branchValue{sides: [2]ssa.Value{v, y.Results[i]}, result: i},
				)
			}
		}

		return a
	}

	join, first := mergePoint(b, left, right)
	if join == nil {
		return a
	}

	for _, ins := range join.Instrs {
		phi, ok := ins.(*ssa.Phi)
		if !ok {
			break
		}

		l, r := phi.Edges[first], phi.Edges[1-first]
		if l != r {
			a.values = append(a.values, branchValue{sides: [2]ssa.Value{l, r}, join: phi})
		}
	}

	return a
}

func pureExit(b *ssa.BasicBlock) *ssa.Return {
	if len(b.Succs) != 0 || !pureArm(b) {
		return nil
	}

	ret, _ := b.Instrs[len(b.Instrs)-1].(*ssa.Return)

	return ret
}

func pureArm(b *ssa.BasicBlock) bool {
	if len(b.Preds) != 1 {
		return false
	}

	for _, ins := range b.Instrs[:len(b.Instrs)-1] {
		if totalOperation(ins) == nil {
			return false
		}
	}

	return true
}

func mergePoint(origin, left, right *ssa.BasicBlock) (*ssa.BasicBlock, int) {
	var join, first *ssa.BasicBlock

	switch {
	case jumpsTo(left, right):
		join, first = right, left
	case jumpsTo(right, left):
		join, first = left, origin
	case len(left.Succs) == 1 && jumpsTo(left, left.Succs[0]) && jumpsTo(right, left.Succs[0]):
		join, first = left.Succs[0], left
	default:
		return nil, 0
	}

	if join == origin || len(join.Preds) != 2 {
		return nil, 0
	}

	return join, slices.Index(join.Preds, first)
}

func jumpsTo(b, target *ssa.BasicBlock) bool {
	return len(b.Succs) == 1 && b.Succs[0] == target && pureArm(b)
}

func (r *routine) comparisons(s suite) []Gap {
	var out []Gap

	for _, block := range r.Function.Blocks {
		branch, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok || r.tests.choices[branch] != either || r.production.choices[branch] == 0 {
			continue
		}

		a := compareArms(branch)
		if !slices.ContainsFunc(a.values, func(v branchValue) bool {
			return v.join != nil || !slices.Contains(r.Reported, v.result)
		}) {
			continue
		}

		if gap := r.bestChange(s, a); gap.Pos.IsValid() {
			out = append(out, gap)
		}
	}

	return out
}

// Test both directions. One change may preserve only the test outcomes
// while keeping the other result also preserves production behavior.
func (r *routine) bestChange(s suite, a alternative) Gap {
	var best Gap

	for keep := 1; keep >= 0; keep-- {
		proof := impact{
			suite:  s,
			tests:  true,
			steps:  instructionBudget,
			active: make(map[ssa.Value]bool),
		}
		if !proof.unchanged(&r.tests, a, keep) {
			continue
		}

		evidence := proof.evidence
		proof.tests = false

		equivalent := proof.unchanged(&r.production, a, keep)
		if equivalent || !best.Pos.IsValid() {
			best = r.changeGap(a, keep, evidence, equivalent)
		}

		if equivalent {
			break
		}
	}

	return best
}

func (p *impact) unchanged(paths *paths, a alternative, keep int) bool {
	for _, input := range paths.inputs {
		if !input.reaches(a.branch) {
			continue
		}

		values := input.args.bind(paths.Function, nil)

		choice, known := values.get(a.branch.Cond).boolean()
		if known && choice == (keep == 0) {
			continue
		}

		for _, v := range a.values {
			change := results{values.get(v.sides[1-keep]), values.get(v.sides[keep])}
			if change.identical() {
				continue
			}

			if v.join != nil {
				if !p.unseen(v.join, change, input, paths.Files) {
					return false
				}
			} else if !p.returned(input, v.result, change) {
				return false
			}
		}
	}

	return true
}

// Never infer identity from equal nilness, length or an unknown value.
type results struct{ original, modified fact }

func (d results) identical() bool {
	return (d.original.IsNil() || d.original.Value != nil) && d.original.same(d.modified)
}

func (r *routine) changeGap(a alternative, keep int, evidence string, equivalent bool) Gap {
	pos := a.branch.Cond.Pos()
	if _, ok := a.branch.Cond.(*ssa.Parameter); ok {
		pos = token.NoPos
		if list := (decision{source: a.branch.Cond}).positions(r.Info); len(list) == 1 {
			pos = list[0]
		}
	}

	var action string

	switch {
	case a.returns[keep].IsValid():
		before, after := a.returns[1-keep], a.returns[keep]
		pos = before
		action = fmt.Sprintf(
			"using the return at %s instead of %s",
			sourcePoint(r.Files, after),
			sourcePoint(r.Files, before),
		)
	default:
		action = fmt.Sprintf("always taking the %t edge of this decision", keep == 0)
	}

	if label := a.description(keep); label != "" {
		action += " (" + label + ")"
	}

	kind := "unasserted_branch"
	detail := "cannot change the analyzed Go test outcomes. " + evidence + "Add a test that distinguishes the results or simplify the branch if unsupported."

	if equivalent {
		kind = "redundant_branch"
		detail = "preserves the results observed by all analyzed production and test callers. Simplify the branch."
	}

	return Gap{
		Pos:   pos,
		Files: r.Files,
		Kind:  kind,
		Message: fmt.Sprintf(
			"in %q, %s %s Preserve the condition's effects",
			r.Function.Name(),
			action,
			detail,
		),
	}
}

func (a alternative) description(keep int) string {
	if len(a.values) != 1 {
		return ""
	}

	values := a.values[0].sides

	x, ok := values[1-keep].(*ssa.Const)
	if !ok {
		return ""
	}

	y, ok := values[keep].(*ssa.Const)
	if !ok {
		return ""
	}

	const maxLabel = 80

	left, right := scalarLiteral(x.Value), scalarLiteral(y.Value)
	if left == "" || right == "" || left == right || len(left)+len(right) > maxLabel {
		return ""
	}

	return left + " becomes " + right
}

func sourcePoint(files *token.FileSet, pos token.Pos) string {
	p := files.PositionFor(pos, false)
	return fmt.Sprintf("%s:%d:%d", filepath.Base(p.Filename), p.Line, p.Column)
}
