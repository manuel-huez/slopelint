package observe

import (
	"fmt"
	"go/token"
	"maps"

	"golang.org/x/tools/go/ssa"
)

// Every use must be safe. Work forwards to find effects, then backwards
// from each consumer to see what the two alternatives make it observe.
// A changed branch, possible panic or escaped value vetoes the edit.
type impact struct {
	useTrace
	evidence string
	tests    bool
}

// At a call boundary only the edited result and unchanged literal arguments
// are available. Reading an old value of a sibling result would be unsound
// when the same edit changes more than one result or call.
type comparison struct {
	before, after bindings
	input         *sample
	files         *token.FileSet
}

func compareInput(v ssa.Value, d results, in *sample, files *token.FileSet) comparison {
	c := comparison{before: newBindings(nil), after: newBindings(nil), input: in, files: files}

	c.before.oneUse, c.after.oneUse = true, true
	if in != nil {
		maps.Copy(c.before.values, in.literals)
		maps.Copy(c.after.values, in.literals)
	}

	c.before.values[v] = d.original
	c.after.values[v] = d.modified

	return c
}

// Compute just the operands requested by this expression. Repeated reads
// of one input change together, including reads of a copied record.
func (c comparison) at(v ssa.Value) results {
	return results{c.before.get(v), c.after.get(v)}
}

func (p *impact) returned(in *sample, slot int, d results, field []int) bool {
	return in.eachResult(slot, func(v ssa.Value, c client) bool {
		return (p.tests || !c.site.TargetDependent) &&
			p.unseen(v, field, compareInput(v, d, c.caller, c.site.Files))
	})
}

// field is the path to the only changed part of a copied record. An
// empty path means that any part of the value can differ.
func (p *impact) unseen(v ssa.Value, field []int, c comparison) bool {
	if v.Referrers() == nil {
		return false
	}

	d := c.at(v)

	return p.eachUse(v, *v.Referrers(), c.input, func(ref ssa.Instruction) bool {
		if branch, ok := ref.(*ssa.If); ok {
			return p.condition(branch, c)
		}
		// Once the two values agree, even an opaque effect receives
		// the same argument.
		return d.identical() || p.follow(v, ref, field, c)
	})
}

func (p *impact) follow(v ssa.Value, ref ssa.Instruction, field []int, c comparison) bool {
	switch use := ref.(type) {
	case *ssa.Return:
		return p.outputs(v, use, field, c)
	case *ssa.Store:
		return p.localStore(v, use, field, c)
	case *ssa.MakeInterface:
		return p.tests && diagnosticArgument(use)
	case *ssa.Call:
		if totalOperation(use) == nil {
			return p.argument(v, use, field, c)
		}

		return p.unseen(use, field, c)
	case *ssa.Phi:
		// The other predecessors do not read this incoming value.
		return p.unseen(use, field, compareInput(use, c.at(v), c.input, c.files))
	case *ssa.Field:
		if len(field) > 0 {
			return field[0] != use.Field || p.unseen(use, field[1:], c)
		}
	}

	next := totalOperation(ref)

	return next != nil && p.unseen(next, field, c)
}

func (p *impact) outputs(v ssa.Value, ret *ssa.Return, field []int, c comparison) bool {
	for i, result := range ret.Results {
		if result == v && !p.returned(c.input, i, c.at(v), field) {
			return false
		}
	}

	return true
}

func (p *impact) condition(branch *ssa.If, c comparison) bool {
	d := c.at(branch.Cond)
	if !d.identical() {
		return false
	}

	if !p.tests || p.evidence != "" {
		return true
	}

	position, reject := failureEdge(branch)
	if !position.IsValid() {
		return true
	}

	value, _ := d.original.boolean()
	if value != reject {
		p.evidence = fmt.Sprintf(
			"The failure check at %s accepts both results. ",
			sourcePoint(c.files, position),
		)
	}

	return true
}

// Observe the parameter in the body indexed for this call. Only this
// invocation receives the changed argument. Leave other derived inputs open.
func (p *impact) argument(v ssa.Value, call *ssa.Call, field []int, c comparison) bool {
	target := p.suite[call.Call.StaticCallee()]
	if target == nil || call.Call.Value == v || len(target.Function.Params) != len(call.Call.Args) {
		return false
	}

	callee := &sample{
		clients:  []client{{site: &CallSite{Call: call, Files: c.files}, caller: c.input}},
		literals: make(map[ssa.Value]fact),
	}
	for i, arg := range call.Call.Args {
		param := target.Function.Params[i]
		if k, ok := arg.(*ssa.Const); ok {
			callee.literals[param] = constantFact(k)
		} else if c.input != nil {
			callee.literals[param] = c.input.literals[arg]
		}
	}

	for i, arg := range call.Call.Args {
		param := target.Function.Params[i]
		if arg == v && !p.unseen(param, field, compareInput(param, c.at(v), callee, target.Files)) {
			return false
		}
	}

	return true
}

// A stored value can leave this function in a larger result. Follow
// every load, including copies of the entire record. Never reason about
// an escaping allocation, ambiguous writes or captures via pointers.
func (p *impact) localStore(v ssa.Value, store *ssa.Store, field []int, c comparison) bool {
	addr := store.Addr
	if addr == v || store.Val != v {
		return false
	}

	if selected, ok := addr.(*ssa.FieldAddr); ok {
		addr = selected.X
		field = append([]int{selected.Field}, field...)
	}

	local, ok := addr.(*ssa.Alloc)
	if !ok || local.Heap {
		return false
	}

	record := c.before.storage(local)
	if record == nil || !record.owns(store) {
		return false
	}

	return p.loads(local, store, field, c)
}

func (p *impact) loads(addr ssa.Value, store *ssa.Store, field []int, c comparison) bool {
	refs := *addr.Referrers()
	if !p.spend(len(refs)) {
		return false
	}

	for _, ref := range refs {
		switch x := ref.(type) {
		case *ssa.UnOp:
			if !instructionBefore(store, x) || !p.unseen(x, field, c) {
				return false
			}
		case *ssa.FieldAddr:
			rest := field
			if len(rest) > 0 {
				if rest[0] != x.Field {
					continue
				}

				rest = rest[1:]
			}

			if !p.loads(x, store, rest, c) {
				return false
			}
		case *ssa.Store:
			// storage checked the writers.
		default:
			return false
		}
	}

	return true
}

func (r *localRecord) owns(store *ssa.Store) bool {
	if store == r.base {
		return true
	}

	addr, ok := store.Addr.(*ssa.FieldAddr)

	return ok && r.writes[addr.Field] == store
}
