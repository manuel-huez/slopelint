package observe

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// TestResult returns one rejected replacement at a reached comparison.
// An empty message with unknown=false means only diagnostic uses or
// discarded values remain.
func (uses Uses) TestResult(
	result *ssa.Call,
	slot int,
	fset *token.FileSet,
) (message string, unknown bool) {
	v := resultValue(result, slot)
	if v == nil || result.Call.StaticCallee() == nil {
		return "", true
	}

	for check := range resultChecks(v) {
		location := fset.PositionFor(check.pos, false)
		if location.IsValid() {
			target := fmt.Sprintf(
				"result %d of %s%s",
				slot+1,
				result.Call.StaticCallee().Name(),
				check.field,
			)
			if check.length {
				target = "len(" + target + ")"
			}

			return fmt.Sprintf("The check at %s:%d rejects %s = %s when reached",
				filepath.Base(location.Filename), location.Line, target, check.reject), false
		}
	}

	use := uses.sinks(v)

	return "", use.unknown || len(use.results) > 0
}

// A failure branch in SSA already accounts for Go's short-circuit order.
// Follow field reads and len, never assume that reaching one condition means
// the whole test ran or that another condition in the same if was evaluated.
type resultCheck struct {
	indices  []int
	required constant.Value
	pos      token.Pos
	field    string
	length   bool
	reject   string
}

func (check resultCheck) descend(st *types.Struct, field int) resultCheck {
	check.field += "." + st.Field(field).Name()
	check.indices = append(slices.Clip(check.indices), field)

	return check
}

func resultChecks(value ssa.Value) iter.Seq[resultCheck] {
	return func(yield func(resultCheck) bool) {
		walkChecks(value, resultCheck{}, yield)
	}
}

func walkChecks(v ssa.Value, check resultCheck, yield func(resultCheck) bool) bool {
	for _, ref := range *v.Referrers() {
		if !check.follow(v, ref, yield) {
			return false
		}
	}

	return true
}

func (check resultCheck) follow(
	v ssa.Value,
	ref ssa.Instruction,
	yield func(resultCheck) bool,
) bool {
	switch x := ref.(type) {
	case *ssa.Store:
		return storedChecks(x, check, yield)
	case *ssa.Field:
		if typ := fieldType(v.Type()); typ != nil {
			check = check.descend(typ, x.Field)
			return walkChecks(x, check, yield)
		}
	case *ssa.Call:
		if lengthOperand(x) == v {
			check.length = true
			return walkChecks(x, check, yield)
		}
	case *ssa.BinOp:
		return comparedChecks(v, x, check, yield)
	case *ssa.If:
		return check.boolCheck(x, yield)
	}

	return true
}

func (check resultCheck) boolCheck(branch *ssa.If, yield func(resultCheck) bool) bool {
	pos, fails := failureEdge(branch)
	if !pos.IsValid() {
		return true
	}

	check.pos = pos
	check.reject = constant.MakeBool(fails).String()

	return yield(check)
}

// Go may spill an entire struct before reading a field. Only pair the
// store with loads of that same local when its address never escapes.
func storedChecks(store *ssa.Store, check resultCheck, yield func(resultCheck) bool) bool {
	local, ok := store.Addr.(*ssa.Alloc)
	if !ok || local.Heap || !readOnlyFields(local, store) {
		return true
	}

	return localChecks(local, store, check, yield)
}

func readOnlyFields(addr ssa.Value, store *ssa.Store) bool {
	for _, ref := range *addr.Referrers() {
		if ref == store {
			continue
		}

		switch x := ref.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
		case *ssa.FieldAddr:
			if !readOnlyFields(x, store) {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func fieldType(t types.Type) *types.Struct {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}

	st, _ := t.Underlying().(*types.Struct)

	return st
}

func localChecks(
	addr ssa.Value,
	store *ssa.Store,
	check resultCheck,
	yield func(resultCheck) bool,
) bool {
	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.FieldAddr:
			typ := fieldType(addr.Type())
			if typ == nil {
				continue
			}

			next := check.descend(typ, x.Field)

			if !localChecks(x, store, next, yield) {
				return false
			}
		case *ssa.UnOp:
			if instructionBefore(store, x) && !walkChecks(x, check, yield) {
				return false
			}
		}
	}

	return true
}

func instructionBefore(first, second ssa.Instruction) bool {
	if first.Block() != second.Block() {
		return first.Block().Dominates(second.Block())
	}

	for _, ins := range first.Block().Instrs {
		if ins == first || ins == second {
			return ins == first
		}
	}

	return false
}

func comparedChecks(
	v ssa.Value,
	cmp *ssa.BinOp,
	check resultCheck,
	yield func(resultCheck) bool,
) bool {
	if cmp.Op != token.EQL && cmp.Op != token.NEQ {
		return true
	}

	other := cmp.Y
	if other == v {
		other = cmp.X
	}

	c, ok := other.(*ssa.Const)
	if !ok {
		return true
	}

	for _, use := range *cmp.Referrers() {
		branch, ok := use.(*ssa.If)
		if !ok {
			continue
		}

		pos, fails := failureEdge(branch)
		if !pos.IsValid() {
			continue
		}

		check.pos = pos

		rejectEqual := (cmp.Op == token.EQL) == fails

		check.reject = rejectedValue(c, rejectEqual)

		check.required = nil
		if !rejectEqual {
			check.required = c.Value
		}

		if check.reject != "" && !yield(check) {
			return false
		}
	}

	return true
}

func rejectedValue(c *ssa.Const, rejectEqual bool) string {
	if c.IsNil() {
		if rejectEqual {
			return nilLiteral
		}

		return ""
	}

	if rejectEqual {
		switch c.Value.Kind() {
		case constant.Bool, constant.Int, constant.String:
			return c.Value.ExactString()
		case constant.Unknown, constant.Float, constant.Complex:
			return ""
		}
	}

	switch c.Value.Kind() {
	case constant.Unknown, constant.Float, constant.Complex:
		return ""
	case constant.Bool:
		return constant.MakeBool(!constant.BoolVal(c.Value)).String()
	case constant.Int:
		if constant.Sign(c.Value) != 0 {
			return "0"
		}

		return "1"
	case constant.String:
		if constant.StringVal(c.Value) != "" {
			return `""`
		}
	}

	return ""
}

func failureEdge(branch *ssa.If) (token.Pos, bool) {
	succ := branch.Block().Succs

	yes, no := failureCall(succ[0]), failureCall(succ[1])
	if yes.IsValid() == no.IsValid() {
		return token.NoPos, false
	}

	if yes.IsValid() {
		return yes, true
	}

	return no, false
}

func failureCall(block *ssa.BasicBlock) token.Pos {
	for _, ins := range block.Instrs {
		call, ok := ins.(*ssa.Call)
		if !ok {
			continue
		}

		fn := staticFunc(call)
		if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "testing" ||
			fn.Signature().Recv() == nil {
			return token.NoPos
		}

		switch fn.Name() {
		case "Fail", "FailNow", "Fatal", "Fatalf", "Error", "Errorf":
			return call.Pos()
		default:
			return token.NoPos
		}
	}

	return token.NoPos
}

func staticFunc(call *ssa.Call) *types.Func {
	fn := call.Call.StaticCallee()
	if fn == nil {
		return nil
	}

	target, _ := fn.Object().(*types.Func)

	return target
}

// Only built-in scalars can cross the variadic formatting boundary here.
// User methods on named types can change state or fail the test.
func diagnosticArgument(box *ssa.MakeInterface) bool {
	if _, plain := types.Unalias(box.X.Type()).(*types.Basic); !plain {
		return false
	}

	for _, ref := range *box.Referrers() {
		store, ok := ref.(*ssa.Store)
		if !ok {
			return false
		}

		element, ok := store.Addr.(*ssa.IndexAddr)
		if !ok {
			return false
		}

		array, ok := element.X.(*ssa.Alloc)
		if !ok || !diagnosticArgs(array) {
			return false
		}
	}

	return true
}

// Width and precision in a format string are visible to other arguments
// through fmt.State. A formatter there can inspect them and fail the test.
func plainArgument(value ssa.Value) bool {
	if box, ok := value.(*ssa.MakeInterface); ok {
		_, plain := types.Unalias(box.X.Type()).(*types.Basic)
		return plain
	}

	c, ok := value.(*ssa.Const)

	return ok && c.IsNil()
}

func diagnosticArgs(array *ssa.Alloc) bool {
	for _, ref := range *array.Referrers() {
		switch x := ref.(type) {
		case *ssa.IndexAddr:
			for _, use := range *x.Referrers() {
				store, ok := use.(*ssa.Store)
				if !ok || store.Addr != x || !plainArgument(store.Val) {
					return false
				}
			}
		case *ssa.Slice:
			for _, use := range *x.Referrers() {
				call, ok := use.(*ssa.Call)
				if !ok {
					return false
				}

				if !FormatsDiagnostic(staticFunc(call)) {
					return false
				}
			}
		default:
			return false
		}
	}

	return true
}

// FormatsDiagnostic reports calls to concrete testing methods that format
// their arguments. Calls through a user implementation of testing.TB do not qualify.
func FormatsDiagnostic(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "testing" {
		return false
	}

	switch fn.Name() {
	case "Log", "Logf", "Error", "Errorf", "Fatal", "Fatalf", "Skip", "Skipf":
		recv := fn.Signature().Recv()

		if recv == nil {
			return false
		}

		_, ok := recv.Type().Underlying().(*types.Pointer)

		return ok
	default:
		return false
	}
}
