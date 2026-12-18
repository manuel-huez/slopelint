package observe

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Evaluate a bounded projection of an SSA function, keeping all normal
// returns. Missing bodies and exhausted budgets yield an unknown value.
// No inspected function is called.
type query struct {
	target       *ssa.Function
	resolve      func(*types.Func) *ssa.Function
	limit        int
	steps        int
	cells        map[*ssa.Alloc]bool
	views        map[*ssa.Alloc]bool
	changed      map[*ssa.Alloc]bool
	active       map[*ssa.Function]bool
	touched      bool
	edit         scoreEdit
	largeReturns map[*ssa.Return]bool
	toReturn     map[*ssa.BasicBlock]bool
	selection    *selection
	trial        *trial
}

type frame struct {
	query  *query
	values map[ssa.Value]shape
	block  *ssa.BasicBlock
}

func (q *query) run(fn *ssa.Function, args []shape) shape {
	if len(fn.Blocks) == 0 || len(fn.Params) != len(args) || len(q.active) >= q.limit {
		return shape{}
	}

	q.active[fn] = true
	defer delete(q.active, fn)

	start := frame{query: q, values: make(map[ssa.Value]shape), block: fn.Blocks[0]}
	for i, arg := range args {
		start.values[fn.Params[i]] = arg
	}

	return start.paths()
}

func (f frame) paths() shape {
	pending := []frame{f}

	var result shape

	returns := 0

	for len(pending) > 0 {
		if len(pending)+returns > f.query.limit {
			return shape{}
		}

		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		block := next.block

		if next.query.excluded(block) {
			continue
		}

		if !next.execute() {
			return shape{}
		}

		switch last := block.Instrs[len(block.Instrs)-1].(type) {
		case *ssa.Return:
			value := next.returned(last.Results)
			next.query.noteScore(last, value)

			if returns == 0 {
				result = value
			} else {
				result = next.join(result, value)
			}

			returns++
		case *ssa.Jump:
			pending = append(pending, next.enter(block.Succs[0]))
		case *ssa.If:
			pending = next.branch(pending, next.get(last.Cond))
		default:
			return shape{}
		}
	}

	return result
}

func (f *frame) execute() bool {
	block := f.block

	f.query.steps -= len(block.Instrs)
	if f.query.steps < 0 {
		return false
	}

	for _, ins := range block.Instrs[:len(block.Instrs)-1] {
		if d, ok := ins.(*ssa.Defer); ok && mayRecover(d) {
			return false
		}

		t := f.query.trial
		if t != nil && !f.pureStep(ins) {
			t.invalid = true
			return false
		}

		f.update(ins)

		if t != nil && t.stopped() {
			return false
		}
	}

	return true
}

func (f frame) branch(pending []frame, cond shape) []frame {
	yes, no := f.block.Succs[0], f.block.Succs[1]
	if !cond.numeric() {
		if f.query.trial != nil {
			f.query.trial.invalid = true
			return nil
		}

		other := f
		other.values = maps.Clone(f.values)
		pending = append(pending, other.enter(no))
	} else if cond.n == 0 {
		return append(pending, f.enter(no))
	}

	return append(pending, f.enter(yes))
}

// Phi inputs are read simultaneously, before assigning the next iteration.
func (f frame) enter(block *ssa.BasicBlock) frame {
	edge := slices.Index(block.Preds, f.block)

	var values []shape

	for _, ins := range block.Instrs {
		phi, ok := ins.(*ssa.Phi)
		if !ok {
			break
		}

		values = append(values, f.get(phi.Edges[edge]))
	}

	for i, v := range values {
		f.values[block.Instrs[i].(*ssa.Phi)] = v
	}

	f.block = block

	return f
}

func (f *frame) returned(results []ssa.Value) shape {
	if len(results) == 1 {
		return f.get(results[0])
	}

	value := shape{kind: partial, fields: make(map[int]shape, len(results))}
	for i, v := range results {
		value.fields[i] = f.get(v)
	}

	return value
}

func (f *frame) get(v ssa.Value) shape {
	if c, ok := v.(*ssa.Const); ok {
		return constantShape(c)
	}

	if _, addr := v.(*ssa.Alloc); addr {
		return shape{}
	}

	return f.values[v]
}

// Keep cell writes and address escapes separate from definitions of SSA
// values. Reassign each definition on every iteration, even if it is now
// unknown. Phi inputs have already been assigned on entry to the block.
func (f *frame) update(ins ssa.Instruction) {
	switch x := ins.(type) {
	case *ssa.Alloc:
		f.allocate(x)
	case *ssa.Store:
		f.store(x.Addr, f.get(x.Val))
	case *ssa.Phi, *ssa.FieldAddr:
	case *ssa.IndexAddr:
		if !onlyLoads(x) {
			f.invalidate(f.get(x.X))
		}
	case *ssa.MakeClosure:
		f.bind(x)
	case *ssa.Call:
		f.values[x] = f.call(x)
	case ssa.Value:
		f.values[x] = f.value(ins)
	default:
		f.forgetOperands(ins)
	}
}

func (f *frame) value(ins ssa.Instruction) shape {
	switch x := ins.(type) {
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return f.load(x.X)
		}

		if x.Op == token.NOT {
			return compare(token.EQL, f.get(x.X), integer(0))
		}
	case *ssa.BinOp:
		return binary(x, f.get(x.X), f.get(x.Y))
	case *ssa.Extract:
		return f.get(x.Tuple).field(x.Index)
	case *ssa.Field:
		return f.get(x.X).field(x.Field)
	case *ssa.Slice:
		return f.slice(x)
	case *ssa.MakeSlice:
		if n := f.get(x.Len); n.numeric() && n.n >= 0 {
			return shape{kind: list, n: n.n}
		}
	default:
		f.forgetOperands(ins)
	}

	return shape{}
}
