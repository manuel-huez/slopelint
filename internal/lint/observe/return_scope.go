package observe

import (
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/go/ssa"
)

// Replay all original scores before narrowing the edit to a single return.
// Other exits of the same function can compute unrelated penalties.
func (q *query) noteScore(ret *ssa.Return, v shape) {
	if q.largeReturns == nil || ret.Parent() != q.target {
		return
	}

	if _, hi, ok := v.bounds(); !ok || hi > 1 {
		q.largeReturns[ret] = true
	}
}

// inputScope checks what the scorer can return for small inputs. Only the
// length of the direct slice field is fixed. Other arguments, fields and
// the list elements are unknown.
func (p *Probe) inputScope(param *types.Var, field *types.Selection, files *token.FileSet) string {
	if param == nil || field == nil || len(field.Index()) != 1 {
		return ""
	}

	if _, ok := param.Type().Underlying().(*types.Struct); !ok {
		return ""
	}

	if _, ok := field.Type().Underlying().(*types.Slice); !ok {
		return ""
	}

	for i, formal := range p.Target.Params {
		if formal.Object() == param {
			return p.lengthScope(i, field.Index()[0], param.Name()+"."+field.Obj().Name(), files)
		}
	}

	return ""
}

func (p *Probe) lengthScope(arg, field int, name string, files *token.FileSet) string {
	args := make([]shape, len(p.Target.Params))
	args[arg] = shape{}.with(field, shape{kind: list})
	q := p.newQuery()

	result := q.run(p.Target, args)
	if !result.numeric() || result.n != 0 || q.steps < 0 {
		return ""
	}

	msg := fmt.Sprintf(". %s returns 0 when %s is empty", p.Target.Name(), name)
	if p.choice.at == nil || p.cap != "" {
		return msg
	}

	loc := files.PositionFor(p.choice.at.Pos(), false)
	if !loc.IsValid() {
		return msg
	}

	args[arg] = shape{}.with(field, shape{kind: list, n: 1})
	q = p.newQuery()
	q.focus(p.choice.at.Block())

	_, hi, ok := q.run(p.Target, args).bounds()
	if !ok || q.steps < 0 || hi > 1 {
		return msg
	}

	return msg + fmt.Sprintf(
		". Only %s:%d can exceed 1 in this call. That return is already at most 1 for one item",
		filepath.Base(loc.Filename),
		loc.Line,
	)
}

// Keep all predecessors of the selected return, including loops. A path
// that cannot reach this statement cannot affect a bound on its value.
func (q *query) focus(exit *ssa.BasicBlock) {
	q.toReturn = map[*ssa.BasicBlock]bool{exit: true}

	pending := []*ssa.BasicBlock{exit}
	for len(pending) > 0 {
		last := len(pending) - 1
		block := pending[last]
		pending = pending[:last]

		for _, pred := range block.Preds {
			if !q.toReturn[pred] {
				q.toReturn[pred] = true
				pending = append(pending, pred)
			}
		}
	}
}

func (q *query) excluded(block *ssa.BasicBlock) bool {
	return q.toReturn != nil && block.Parent() == q.target && !q.toReturn[block]
}
