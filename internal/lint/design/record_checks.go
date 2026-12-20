package design

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

func (d *index) checkReaders(p *representation) {
	if len(p.converters) == 0 {
		return
	}

	cuts := make(removals)
	for _, owner := range slices.SortedFunc(maps.Keys(p.consumers), func(a, b *function) int { return strings.Compare(a.key, b.key) }) {
		p.validations(d.declarations, owner, cuts)
	}

	d.recheck(&p.plan, cuts)
}

// Reapply caller guards after projecting fields through a converter.
// Match only a scalar comparison on the same immutable SSA argument.
// Similar names or two reads through a pointer are insufficient.
type fieldCheck struct {
	base    *ssa.Parameter
	field   int
	op      token.Token
	literal constant.Value
}

func checkedField(branch *ssa.If) (fieldCheck, bool) {
	cmp, ok := branch.Cond.(*ssa.BinOp)
	if !ok {
		return fieldCheck{}, false
	}

	value, scalar := cmp.Y.(*ssa.Const)
	if !scalar || value.Value == nil {
		return fieldCheck{}, false
	}

	v, path := observe.ValueOrigin(cmp.X)

	base, ok := v.(*ssa.Parameter)
	if !ok || len(path) != 1 {
		return fieldCheck{}, false
	}

	return fieldCheck{base, path[0], cmp.Op, value.Value}, true
}

func (want fieldCheck) before(call *ssa.Call) token.Pos {
	for block := call.Block().Idom(); block != nil; block = block.Idom() {
		test, ok := block.Instrs[len(block.Instrs)-1].(*ssa.If)
		if !ok || !edgeDominates(block.Succs[1], call.Block()) {
			continue
		}

		prior, known := checkedField(test)
		if known && prior.base == want.base && prior.field == want.field &&
			prior.op == want.op && constant.Compare(prior.literal, token.EQL, want.literal) {
			return test.Cond.Pos()
		}
	}

	return token.NoPos
}

// All calls, including test calls, must use this converter and have a
// dominating rejection of the same input. A single open edge keeps the check.
func (p *representation) previous(
	d *declarations,
	reader *function,
	test fieldCheck,
) []observe.Span {
	fn := reader.routine.Function

	i := slices.Index(fn.Params, test.base)
	if i < 0 || d.Named(test.base.Type()) != p.to {
		return nil
	}

	test.field = p.slots[test.field].field

	var out []observe.Span

	for _, site := range reader.routine.Calls {
		if site.TargetDependent || i >= len(site.Call.Call.Args) {
			return nil
		}

		conversion, ok := site.Call.Call.Args[i].(*ssa.Call)
		if !ok || len(conversion.Call.Args) != 1 ||
			!slices.Contains(p.converters, d.byFunc[d.program.Scenarios.Callee(conversion)]) {
			return nil
		}

		v, path := observe.ValueOrigin(conversion.Call.Args[0])

		test.base, ok = v.(*ssa.Parameter)
		if !ok || len(path) != 0 {
			return nil
		}

		at := test.before(site.Call)
		if !at.IsValid() {
			return nil
		}

		out = append(
			out,
			observe.Lines(nil).Add(site.Files, site.Call.Parent().Name()+" validation", at, at+1),
		)
	}

	return out
}

func (p *representation) validations(d *declarations, owner *function, cuts removals) {
	if !directRecordUses(owner) {
		return
	}

	guards := fieldGuards(owner)
	for _, b := range owner.routine.Function.Blocks {
		branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}

		stmt := guards[branch.Cond.Pos()]

		test, known := checkedField(branch)
		if stmt == nil || !known {
			continue
		}

		if earlier := p.previous(d, owner, test); len(earlier) > 0 {
			cuts.add(owner, stmt)

			p.plan.Evidence = append(p.plan.Evidence, earlier...)
			span := spanOf(owner.pkg, stmt, owner.name()+" repeated check")

			p.plan.Removed = append(p.plan.Removed, span)
			text := fmt.Sprintf("All calls to %s already exclude %s on the original field %s.",
				owner.name(), types.ExprString(stmt.Cond), p.sourceField(test.field).Name())
			p.plan.Steps = append(p.plan.Steps, text)
		}
	}
}

func fieldGuards(owner *function) map[token.Pos]*ast.IfStmt {
	guards := make(map[token.Pos]*ast.IfStmt)

	for n := range ast.Preorder(owner.fn.Body) {
		stmt, ok := n.(*ast.IfStmt)
		if !ok || stmt.Init != nil || stmt.Else != nil {
			continue
		}

		if cmp, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr); ok &&
			removableInput(owner.routine.Info, cmp) {
			guards[cmp.OpPos] = stmt
		}
	}

	return guards
}
