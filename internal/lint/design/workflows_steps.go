package design

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

const (
	workflowPaths  = 16
	workflowBlocks = 128
	workflowSteps  = 64
)

// A path follows CFG edges, never lexical order across alternative arms.
// Keep direct calls in their caller. Only distinct implementations of a
// stage can supply more evidence by descending into their bodies.
type workflowBody struct {
	owner   *function
	writes  map[token.Pos]string
	parents map[*workflowBody]bool
	anchors map[string]bool
	calls   map[*ssa.Call]*workflowBody
	paths   []workflowPath
}

type workflowPath struct {
	allowed map[*ssa.Call]pathSet
	steps   []*workflowStep
	exit    *ssa.Return
	choices map[*ssa.If]bool
}

type workflowStep struct {
	taken bool
	ins   ssa.Instruction
	call  *ssa.Function
	// An empty action is evidence of a difference only. Error handling
	// can match, but does not count toward the minimum distinct anchors.
	action, detail string
	anchor         bool
}

func (b *workflowBody) trace() {
	if b.anchors != nil {
		return
	}

	b.anchors = make(map[string]bool)
	fn := b.owner.routine.Function
	stages := make([][]*workflowStep, len(fn.Blocks))

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			step := b.effect(ins)
			if step == nil {
				continue
			}

			step.ins = ins
			stages[block.Index] = append(stages[block.Index], step)
		}
	}

	walk := workflowWalk{body: b, stages: stages, budget: workflowBlocks * workflowPaths}
	walk.visit(fn.Blocks[0], nil)
}

type workflowWalk struct {
	body   *workflowBody
	stages [][]*workflowStep
	active [workflowBlocks]bool
	budget int
}

func (w *workflowWalk) visit(block *ssa.BasicBlock, path []*workflowStep) {
	if w.budget == 0 || len(w.body.paths) == workflowPaths {
		return
	}

	w.budget--
	if w.active[block.Index] {
		w.exitLoop(block, path)
		return
	}

	path = append(path, w.stages[block.Index]...)
	if len(path) > workflowSteps {
		return
	}

	last := block.Instrs[len(block.Instrs)-1]
	if exit, ok := last.(*ssa.Return); ok {
		selected := workflowPath{
			allowed: make(map[*ssa.Call]pathSet),
			steps:   slices.Clone(path),
			exit:    exit,
			choices: make(map[*ssa.If]bool),
		}
		for _, step := range path {
			if condition, ok := step.ins.(*ssa.If); ok {
				selected.choices[condition] = step.taken
			}

			if step.anchor {
				w.body.anchors[step.action] = true
			}
		}

		w.body.paths = append(w.body.paths, selected)

		return
	}

	w.active[block.Index] = true
	for i, succ := range block.Succs {
		branch := path

		if test, ok := last.(*ssa.If); ok {
			step := w.body.test(test, i)
			step.taken = i == 0
			branch = append(branch, step)
		}

		w.visit(succ, branch)
	}

	w.active[block.Index] = false
}

// Keep one iteration before the exit. For nested loops the next
// block may itself be the outer loop's active header.
func (w *workflowWalk) exitLoop(block *ssa.BasicBlock, path []*workflowStep) {
	for _, succ := range block.Succs {
		if !w.active[succ.Index] || succ != block && succ.Dominates(block) {
			w.visit(succ, path)
		}
	}
}

func (b *workflowBody) effect(ins ssa.Instruction) *workflowStep {
	switch op := ins.(type) {
	case *ssa.UnOp:
		if op.Op == token.ARROW {
			return &workflowStep{detail: "receive from " + workflowValue(op.X)}
		}
	case *ssa.Select:
		return &workflowStep{detail: "select on channels"}
	case *ssa.Call:
		return workflowInvocation(op.Common(), b.calls[op] != nil)
	case *ssa.Panic:
		return &workflowStep{detail: "panic " + workflowValue(op.X)}
	case *ssa.Defer:
		return &workflowStep{detail: "defer " + workflowCallName(op.Common())}
	case *ssa.Go:
		return &workflowStep{detail: "start goroutine " + workflowCallName(op.Common())}
	case *ssa.Send:
		return &workflowStep{
			action: "send on channel",
			detail: workflowValue(op.Chan) + " <- " + workflowValue(op.X),
		}
	case *ssa.MapUpdate:
		return &workflowStep{
			action: "update map",
			detail: workflowValue(op.Map) + "[" + workflowValue(op.Key) + "] = " +
				workflowValue(op.Value),
		}
	case *ssa.Store:
		return b.store(op)
	case *ssa.Return:
		return resultStep(op)
	}

	return nil
}

func resultStep(exit *ssa.Return) *workflowStep {
	if len(exit.Results) == 0 {
		return nil
	}

	action := "return value"

	for _, result := range exit.Results {
		if types.Identical(result.Type(), types.Universe.Lookup("error").Type()) {
			action = "return error result"
			break
		}
	}

	return &workflowStep{action: action, detail: workflowValues(exit.Results)}
}

// Shared external calls remain visible but cannot identify a workflow
// owned by this program on their own.
func workflowInvocation(c *ssa.CallCommon, local bool) *workflowStep {
	if fn, ok := c.Value.(*ssa.Builtin); ok {
		switch fn.Name() {
		case "print", "println":
			return &workflowStep{detail: fn.Name() + " " + workflowValues(c.Args)}
		case "append", "clear", "copy", "delete", "close":
			return &workflowStep{action: fn.Name(), detail: workflowValues(c.Args)}
		}

		return nil
	}

	if c.IsInvoke() {
		return &workflowStep{detail: "interface dispatch " + workflowCallName(c)}
	}

	fn := c.StaticCallee()
	if fn == nil || fn.Object() == nil || fn.Parent() != nil {
		return &workflowStep{detail: "callback " + workflowCallName(c)}
	}

	return &workflowStep{
		action: "call " + workflowCallName(c),
		detail: workflowValues(c.Args),
		call:   fn,
		anchor: local && slices.ContainsFunc(c.Args, workflowInput),
	}
}

func workflowValues(values []ssa.Value) string {
	args := make([]string, len(values))
	for i, arg := range values {
		args[i] = workflowValue(arg)
	}

	return strings.Join(args, ", ")
}

// A data-bearing call consumes a selected field or a concrete named
// value. Comparisons of errors, formatting and primitive-only calls
// still appear in the evidence but cannot establish a workflow.
func workflowInput(v ssa.Value) bool {
	if workflowRead(v) != "" {
		return true
	}

	raw := types.Unalias(v.Type())
	if ptr, ok := raw.(*types.Pointer); ok {
		raw = types.Unalias(ptr.Elem())
	}

	named, _ := raw.(*types.Named)

	return named != nil && named.Obj().Pkg() != nil && !types.IsInterface(named)
}

func workflowCallName(c *ssa.CallCommon) string {
	if c.IsInvoke() {
		return c.Method.FullName()
	}

	if fn := c.StaticCallee(); fn != nil {
		return fn.String()
	}

	return workflowValue(c.Value)
}

func (b *workflowBody) store(store *ssa.Store) *workflowStep {
	addr, ok := store.Addr.(*ssa.FieldAddr)
	if !ok {
		switch a := store.Addr.(type) {
		case *ssa.Alloc:
			return nil
		case *ssa.IndexAddr:
			if _, local := a.X.(*ssa.Alloc); local {
				return nil
			}
		}

		return &workflowStep{
			detail: "write through " + workflowValue(store.Addr) + " = " + workflowValue(store.Val),
		}
	}

	// A FieldAddr in a literal points at its colon, not a selector.
	// Initializing a fresh configuration is not a state transition.
	field := b.writes[addr.Pos()]
	if field == "" {
		return nil
	}

	op := "set "
	if v, ok := store.Val.(*ssa.Const); ok && (v.Value == nil || deadcode.ZeroConstant(v.Value)) {
		op = "clear "
	}

	return &workflowStep{
		action: op + field, detail: "to " + workflowValue(store.Val), anchor: true,
	}
}

func workflowField(x ssa.Value, index int) string {
	record := observe.FieldRecord(x.Type())
	if record == nil || index >= record.NumFields() {
		return ""
	}

	return "." + record.Field(index).Name()
}

func (body *workflowBody) test(test *ssa.If, branch int) *workflowStep {
	b := test.Block()
	if slices.ContainsFunc(b.Preds, b.Dominates) {
		return &workflowStep{ins: test, detail: "loop condition"}
	}

	cmp, ok := test.Cond.(*ssa.BinOp)
	if !ok {
		return workflowDispatch(test, branch)
	}

	step := &workflowStep{ins: test, detail: "conditional branch"}

	op := cmp.Op
	if branch != 0 {
		op = workflowOpposite[op]
	}

	if op == token.ILLEGAL {
		return step
	}

	if types.Identical(cmp.X.Type(), types.Universe.Lookup("error").Type()) {
		step.action = "check error " + op.String() + " " + workflowValue(cmp.Y)

		step.detail = workflowValue(cmp.X)
		if op == token.EQL {
			step.detail += body.failure(test.Block().Succs[1-branch])
		}
	} else if field := workflowRead(cmp.X); field != "" {
		step.action = "branch on " + field + " " + op.String()
		step.detail = workflowValue(cmp.Y)
		step.anchor = true
	} else {
		operands := []string{"check", workflowValue(cmp.X), op.String(), workflowValue(cmp.Y)}
		step.detail = strings.Join(operands, " ")
	}

	return step
}

// A type switch lowers to comma-ok assertions. Compare the field
// being dispatched, and retain each implementation's concrete case.
func workflowDispatch(test *ssa.If, branch int) *workflowStep {
	step := &workflowStep{ins: test, detail: "conditional branch"}

	x := test.Cond
	if ok, found := x.(*ssa.Extract); found {
		if assertion, found := ok.Tuple.(*ssa.TypeAssert); found && assertion.CommaOk {
			x = assertion.X
			step.detail = assertion.AssertedType.String()
		}
	}

	if field := workflowRead(x); field != "" {
		step.action = "branch on " + field
		if branch != 0 {
			step.action += " otherwise"
		}

		step.anchor = true
	}

	return step
}

// Retain the other arm of a checked error when it exits immediately.
// Its effects are alternatives, not extra stages on the success path.
func (body *workflowBody) failure(b *ssa.BasicBlock) string {
	var actions []string

	for _, ins := range b.Instrs {
		if exit, ok := ins.(*ssa.Return); ok {
			actions = append(actions, strings.TrimSpace("return "+workflowValues(exit.Results)))
			return ", on error " + strings.Join(actions, ", ")
		}

		if effect := body.effect(ins); effect != nil {
			actions = append(actions, strings.TrimSpace(effect.action+" "+effect.detail))
		}
	}

	if len(actions) > 0 {
		return ", on error " + strings.Join(actions, ", ") + ", rest unmodeled"
	}

	return ", on error continue in another block"
}

var workflowOpposite = map[token.Token]token.Token{
	token.EQL: token.NEQ, token.NEQ: token.EQL, token.LSS: token.GEQ,
	token.GTR: token.LEQ, token.LEQ: token.GTR, token.GEQ: token.LSS,
}

func workflowRead(v ssa.Value) string {
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		v = load.X
	}

	switch field := v.(type) {
	case *ssa.Field:
		return workflowField(field.X, field.Field)
	case *ssa.FieldAddr:
		return workflowField(field.X, field.Field)
	}

	return ""
}

func workflowValue(v ssa.Value) string {
	if field := workflowRead(v); field != "" {
		return field
	}

	switch v := v.(type) {
	case *ssa.Const:
		return constantLabel(v)
	case *ssa.BinOp, *ssa.UnOp:
		return v.String()
	case *ssa.Extract:
		return workflowValue(v.Tuple)
	case *ssa.Call:
		return "from " + workflowCallName(v.Common())
	case *ssa.Function:
		return "callback " + v.String()
	case *ssa.MakeClosure:
		return "callback " + v.Fn.String()
	case *ssa.MakeInterface:
		return workflowValue(v.X)
	case *ssa.Parameter:
		return v.Name() + " (" + v.Type().String() + ")"
	default:
		return types.TypeString(v.Type(), types.RelativeTo(nil))
	}
}

func constantLabel(v *ssa.Const) string {
	if v.Value != nil {
		return v.Value.String()
	}

	if v.IsNil() {
		return "nil"
	}

	return v.RelString(nil)
}
