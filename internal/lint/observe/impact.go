package observe

import (
	"fmt"
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// Trace both results through every use in each applicable caller. A path
// ends when the two values become equal or the value is discarded. Any
// other observation (including a changed branch, panic or escape) vetoes
// the whole edit. The proof does not assume a particular assertion style.
type impact struct {
	suite    suite
	steps    int
	active   map[ssa.Value]bool
	evidence string
	tests    bool
}

func (p *impact) returned(in *sample, slot int, d results) bool {
	if in == nil || len(in.clients) == 0 {
		return false
	}

	for _, client := range in.clients {
		value := resultValue(client.site.Call, slot)
		if !p.tests && client.site.TargetDependent || value == nil ||
			!p.unseen(value, d, client.caller, client.site.Files) {
			return false
		}
	}

	return true
}

func (p *impact) unseen(v ssa.Value, d results, in *sample, files *token.FileSet) bool {
	if p.active[v] || v.Referrers() == nil {
		return false
	}

	p.steps -= 1 + len(*v.Referrers())
	if p.steps < 0 {
		return false
	}

	p.active[v] = true
	defer delete(p.active, v)

	for _, ref := range *v.Referrers() {
		if !in.reaches(ref) {
			continue
		}

		if !p.follow(v, ref, d, in, files) {
			return false
		}
	}

	return true
}

func (p *impact) follow(
	v ssa.Value,
	ref ssa.Instruction,
	d results,
	in *sample,
	files *token.FileSet,
) bool {
	switch use := ref.(type) {
	case *ssa.Return:
		for i, result := range use.Results {
			if result == v && !p.returned(in, i, d) {
				return false
			}
		}

		return true
	case *ssa.MakeInterface:
		return p.tests && diagnosticArgument(use)
	case *ssa.Call:
		if lengthOperand(use) == nil {
			return p.argument(v, use, d, in, files)
		}
	}

	next := totalOperation(ref)
	if next == nil {
		return false
	}

	result := results{in.project(v, next, d.original), in.project(v, next, d.modified)}
	if result.identical() {
		p.note(next, result.original, files)
		return true
	}

	return p.unseen(next, result, in, files)
}

// Observe a helper's parameter in the body that was indexed for this
// call. Only this call can receive a result from this invocation.
func (p *impact) argument(
	v ssa.Value,
	call *ssa.Call,
	d results,
	in *sample,
	files *token.FileSet,
) bool {
	target := p.suite[call.Call.StaticCallee()]
	if target == nil || call.Call.Value == v || len(target.Function.Params) != len(call.Call.Args) {
		return false
	}

	callee := &sample{
		clients:  []client{{site: &CallSite{Call: call, Files: files}, caller: in}},
		literals: make(map[ssa.Value]fact),
	}
	for i, arg := range call.Call.Args {
		if arg != v {
			callee.literals[target.Function.Params[i]] = in.operand(arg, v, fact{})
		}
	}

	for i, arg := range call.Call.Args {
		if arg == v && !p.unseen(target.Function.Params[i], d, callee, target.Files) {
			return false
		}
	}

	return true
}

// Only the changed operand and literal constants may constrain a projection.
// Another expression might itself depend on this edit, e.g. a second
// changed tuple slot. Giving it the old result would be unsound.
func (in *sample) project(from, to ssa.Value, value fact) fact {
	switch op := to.(type) {
	case *ssa.Phi, *ssa.ChangeType:
		return value
	case *ssa.Call:
		return value.size()
	case *ssa.BinOp:
		return evaluateBinary(op, in.operand(op.X, from, value), in.operand(op.Y, from, value))
	case *ssa.UnOp:
		if b, ok := value.boolean(); ok && op.Op == token.NOT {
			return truth(!b)
		}
	}

	return fact{}
}

func (in *sample) operand(x, from ssa.Value, value fact) fact {
	if x == from {
		return value
	}

	if c, ok := x.(*ssa.Const); ok {
		return constantFact(c)
	}

	if in != nil {
		return in.literals[x]
	}

	return fact{}
}

func (p *impact) note(v ssa.Value, result fact, files *token.FileSet) {
	if p.evidence != "" || !v.Pos().IsValid() {
		return
	}

	if _, ok := result.boolean(); ok {
		p.evidence = fmt.Sprintf(
			"The check at %s treats both results alike. ",
			sourcePoint(files, v.Pos()),
		)
	}
}
