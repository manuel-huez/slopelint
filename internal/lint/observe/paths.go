package observe

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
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

func (f *frame) call(call *ssa.Call) shape {
	if builtin, ok := call.Call.Value.(*ssa.Builtin); ok {
		return f.builtin(call, builtin.Name())
	}

	fn, args := f.callee(call)

	q := f.query
	if q.edit != unchanged && fn == q.target {
		value := q.editedScore(call, args)
		f.escape(call.Call.Args)

		return value
	}

	var value shape

	// The target may short-circuit on an entirely empty argument. Evaluate
	// the same call for the baseline before attributing a failure to an edit.
	if fn != nil && (fn == q.target || projects(fn, args)) {
		pick := q.selector(fn, args)

		value = q.run(fn, args)
		if pick != nil && q.touched && q.selection == nil {
			q.selection = pick
		}
	}

	if value.kind == unknown {
		f.forgetCall(call)
	}

	return value
}

// Zero needs no facts about the original value. The cap needs its bounds.
// In a paired replay the second run uses the first run's scores.
func (q *query) editedScore(call *ssa.Call, args []shape) shape {
	q.touched = true
	if q.trial != nil {
		return q.score(call, args)
	}

	if q.edit == capAtOne {
		return q.run(q.target, args).capAtOne()
	}

	return integer(0)
}

func (f *frame) callee(call *ssa.Call) (*ssa.Function, []shape) {
	fn := call.Call.StaticCallee()

	method := f.get(call.Call.Value).method
	if method != nil {
		fn = method
	}

	if fn == nil {
		return nil, nil
	}

	if len(fn.Blocks) == 0 || method != nil {
		obj, ok := fn.Object().(*types.Func)
		if !ok {
			return nil, nil
		}

		fn = f.query.resolve(obj)
	}

	if fn == nil || len(fn.FreeVars) != 0 || f.query.active[fn] {
		return nil, nil
	}

	var args []shape
	if method != nil {
		args = append(args, shape{})
	}

	for _, v := range call.Call.Args {
		args = append(args, f.get(v))
	}

	return fn, args
}

// A helper with no tracked input or no useful output cannot refine a
// collection bound. Its returned data and any shared elements are unknown.
func projects(fn *ssa.Function, args []shape) bool {
	results := fn.Signature.Results()
	if results.Len() == 0 {
		return false
	}

	out := results.At(0).Type().Underlying()
	if out == types.Typ[types.Bool] {
		return len(fn.Blocks) == 1 && len(args) == 1 && args[0].numeric()
	}

	switch out.(type) {
	case *types.Struct, *types.Slice:
	default:
		if out != types.Typ[types.Int] {
			return false
		}
	}

	for _, arg := range args {
		if len(arg.fields) > 0 || arg.kind == list {
			return true
		}
	}

	return false
}

func (f *frame) bind(c *ssa.MakeClosure) {
	fn := c.Fn.(*ssa.Function)
	if len(c.Bindings) == 1 && fn.Object() != nil && fn.Synthetic != "" {
		f.values[c] = shape{kind: boundMethod, method: fn}
	}

	for i, b := range c.Bindings {
		a, local := b.(*ssa.Alloc)
		if !local {
			f.invalidate(f.get(b))
			continue
		}

		f.invalidate(f.load(a))

		f.query.views[a] = true
		if !model.ReadOnlyFields(fn.FreeVars[i], nil) {
			f.query.cells[a] = false
			delete(f.values, a)
		}
	}
}

func (f *frame) forgetCall(call *ssa.Call) {
	if t := f.query.trial; t != nil && !t.stopped() {
		t.invalid = true
	}

	f.escape(call.Call.Args)
}

// A recovered panic adds a normal return that is not on the ordinary
// control-flow graph. Only a direct recover in the deferred body can do it.
func mayRecover(d *ssa.Defer) bool {
	fn := d.Call.StaticCallee()
	if fn == nil || len(fn.Blocks) == 0 {
		return true
	}

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}

			if name, ok := call.Call.Value.(*ssa.Builtin); ok && name.Name() == "recover" {
				return true
			}
		}
	}

	return false
}
