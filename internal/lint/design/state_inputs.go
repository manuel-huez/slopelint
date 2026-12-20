package design

import (
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// The callback argument determines the body and the caller's guard
// determines which of its results can supply the write.
func (s *stateOrigins) returned(d *declarations, input stateOrigin) {
	call, slot := observe.ResultCallSlot(input.value)
	if call == nil || call.Call.IsInvoke() {
		return
	}

	owner := d.byFunc[observe.Enclosing(call.Parent())]
	if owner == nil {
		return
	}

	trace := inputResults{cases: d.program.Scenarios, remaining: owner.routine.Limit}

	if fn := trace.cases.Callee(call); fn != nil {
		for path := range trace.cases.ProductionReturns(call) {
			trace.follow(path, input, call, fn, slot)
		}
	} else {
		trace.callbacks(d, input, call, slot)
	}

	s.concrete = append(s.concrete, trace.concrete...)
}

func (trace *inputResults) callbacks(d *declarations, input stateOrigin, call *ssa.Call, slot int) {
	value := call.Call.Value

	src, binding := observe.CapturedValue(value)
	if src != nil {
		value = src
	}

	param, ok := value.(*ssa.Parameter)
	if !ok {
		return
	}

	for _, bound := range d.appendInputs(nil, param) {
		fn := d.callback(bound.value)
		if fn == nil {
			continue
		}

		input.site = bound.site
		for parent := range trace.cases.ProductionReturns(bound.site.Call) {
			supplier, ok := parent.Enter(bound.site.Call, param.Parent())
			if !ok {
				continue
			}

			for path := range supplier.CallbackPaths(call, binding) {
				trace.follow(path, input, call, fn, slot)
			}
		}
	}
}

// A named callback may have been imported without its body. Resolve
// the checked declaration in the same index as direct calls.
func (d *declarations) callback(value ssa.Value) *ssa.Function {
	switch callback := value.(type) {
	case *ssa.MakeClosure:
		return callback.Fn.(*ssa.Function)
	case *ssa.Function:
		if fn, ok := callback.Object().(*types.Func); ok && len(callback.Blocks) == 0 {
			if owner := d.byKey[fn.FullName()]; owner != nil && !owner.routine.TargetDependent {
				return owner.routine.Function
			}

			return nil
		}

		return callback
	}

	return nil
}

type inputResults struct {
	cases     observe.Scenarios
	concrete  []stateSupply
	remaining int
}

func (trace *inputResults) follow(
	path observe.ReturnPath,
	input stateOrigin,
	call *ssa.Call,
	fn *ssa.Function,
	slot int,
) {
	if trace.remaining <= 0 {
		return
	}

	trace.remaining--

	for child, value := range path.Results(call, fn, slot, input.block, input.next) {
		input.returnUse = returnUse{value: value, block: child.ExitBlock()}
		if inner, index := observe.ResultCallSlot(value); inner != nil {
			if target := trace.cases.Callee(inner); target != nil {
				trace.follow(child, input, inner, target, index)
			}

			continue
		}

		if typ := child.DynamicType(value); typ != nil && !types.IsInterface(typ) {
			trace.concrete = append(
				trace.concrete,
				stateSupply{typ, input.site, child.ExitBlock()},
			)
		}
	}
}
