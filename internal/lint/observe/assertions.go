package observe

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"path/filepath"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// TestResult returns one rejected replacement at a reached comparison.
// An empty message with unknown=false means only diagnostic uses or
// discarded values remain.
func (uses Uses) TestResult(
	result *ssa.Call,
	slot int,
	fset *token.FileSet,
	resolve func(*types.Func) *ssa.Function,
) (message string, unknown bool) {
	v := resultValue(result, slot)
	if v == nil || result.Call.StaticCallee() == nil {
		return "", true
	}

	for check := range resultChecks(v, resolve) {
		if check.reject == "" && check.want == nil {
			continue
		}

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

			if check.want != nil {
				earlier := fset.PositionFor(check.want.Pos(), false)

				return fmt.Sprintf(
					"The check at %s:%d requires %s to match the %s from %s at line %d when reached",
					filepath.Base(
						location.Filename,
					),
					location.Line,
					target,
					check.match,
					staticFunc(check.want).FullName(),
					earlier.Line,
				), false
			}

			return fmt.Sprintf("The check at %s:%d rejects %s = %s when reached",
				filepath.Base(location.Filename), location.Line, target, check.reject), false
		}
	}

	use := uses.sinks(v, nil)

	return "", use.unknown || len(use.results) > 0
}

// A failure branch in SSA already accounts for Go's short-circuit order.
// Follow field reads and len, never assume that reaching one condition means
// the whole test ran or that another condition in the same if was evaluated.
type resultCheck struct {
	resolve func(*types.Func) *ssa.Function
	origin  ssa.Instruction
	want    *ssa.Call
	match   string
	indices []int
	number  requirement
	pos     token.Pos
	field   string
	length  bool
	reject  string
}

func (check resultCheck) descend(st *types.Struct, field int) resultCheck {
	check.field += "." + st.Field(field).Name()
	check.indices = append(slices.Clip(check.indices), field)

	return check
}

func resultChecks(value ssa.Value, resolve func(*types.Func) *ssa.Function) iter.Seq[resultCheck] {
	return func(yield func(resultCheck) bool) {
		origin, _ := value.(ssa.Instruction)
		walkChecks(value, resultCheck{origin: origin, resolve: resolve}, yield)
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
		if typ := FieldRecord(v.Type()); typ != nil {
			check = check.descend(typ, x.Field)
			return walkChecks(x, check, yield)
		}
	case *ssa.Call:
		if lengthOperand(x) == v {
			check.length = true
			return walkChecks(x, check, yield)
		}

		fn := staticFunc(x)
		if fn != nil && len(x.Call.Args) == 1 && preservesValue(check.resolve(fn)) {
			return walkChecks(x, check, yield)
		}

		return check.compare(x, v, yield)
	case *ssa.ChangeType:
		return walkChecks(x, check, yield)
	case *ssa.BinOp:
		return check.compare(x, v, yield)
	case *ssa.If:
		return check.boolCheck(x, yield)
	}

	return true
}

// A method like func (x Stamp) Time() time.Time { return time.Time(x) }
// changes only the type. Check the source too, since SSA can omit a
// branch that depends on the build target.
func preservesValue(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) != 1 || len(fn.Params) != 1 {
		return false
	}

	decl, ok := fn.Syntax().(*ast.FuncDecl)
	if !ok || decl.Body == nil || len(decl.Body.List) != 1 {
		return false
	}

	if _, ok := decl.Body.List[0].(*ast.ReturnStmt); !ok {
		return false
	}

	block := fn.Blocks[0].Instrs

	ret, ok := block[len(block)-1].(*ssa.Return)
	if !ok || len(ret.Results) != 1 {
		return false
	}

	value := ret.Results[0]
	if t, ok := value.(*ssa.ChangeType); ok {
		value = t.X
	}

	return value == fn.Params[0]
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
	if !ok || local.Heap || !model.ReadOnlyFields(local, store) {
		return true
	}

	return localChecks(local, store, check, yield)
}

// FieldRecord resolves the structure behind an SSA field or field address.
func FieldRecord(t types.Type) *types.Struct {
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
			typ := FieldRecord(addr.Type())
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

// Keep the comparison in the direction "observed value op constant".
type requirement struct {
	op    token.Token
	value int64
}

func (r requirement) accepts(n int) bool {
	return constant.Compare(constant.MakeInt64(int64(n)), r.op, constant.MakeInt64(r.value))
}

// A range can satisfy an equality even when neither endpoint does.
// For the other comparisons at least one endpoint must satisfy it.
func (r requirement) rejects(lo, hi int) (int, bool) {
	if r.op == token.EQL && int64(lo) <= r.value && r.value <= int64(hi) {
		return 0, false
	}

	if r.accepts(lo) || r.accepts(hi) {
		return 0, false
	}

	if int64(hi) <= r.value {
		return hi, true
	}

	return lo, true
}

// The passing condition is the complement of the test's failure edge.
// Only integer observations use the ordered comparisons.
var complement = map[token.Token]token.Token{
	token.EQL: token.NEQ, token.NEQ: token.EQL,
	token.GTR: token.LEQ, token.LEQ: token.GTR,
	token.LSS: token.GEQ, token.GEQ: token.LSS,
}

// An earlier call gives an independent expected value for this invocation.
// A helper computed from the result itself cannot establish a requirement.
func (check *resultCheck) operands(cmp, v ssa.Value) (*ssa.Const, token.Token) {
	var left, right ssa.Value

	op := token.EQL

	switch x := cmp.(type) {
	case *ssa.Call:
		fn := staticFunc(x)
		if fn == nil || fn.FullName() != "(time.Time).Equal" || len(x.Call.Args) != 2 {
			return nil, token.ILLEGAL
		}

		check.match = "instant"
		left, right = x.Call.Args[0], x.Call.Args[1]
	case *ssa.BinOp:
		if _, ok := complement[x.Op]; !ok {
			return nil, token.ILLEGAL
		}

		check.match = observedValue
		left, right, op = x.X, x.Y, x.Op
	}

	if left == v {
		return check.expected(right), op
	}

	if right == v {
		return check.expected(left), astutil.ReverseOrderedOp(op)
	}

	return nil, token.ILLEGAL
}

func (check *resultCheck) expected(other ssa.Value) *ssa.Const {
	if want, ok := other.(*ssa.Call); ok && check.origin != nil && want != check.origin &&
		staticFunc(want) != nil && instructionBefore(want, check.origin) {
		check.want = want
	}

	c, _ := other.(*ssa.Const)

	return c
}

func (check resultCheck) compare(cmp, v ssa.Value, yield func(resultCheck) bool) bool {
	c, op := check.operands(cmp, v)
	if c == nil && check.want == nil {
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

		pass := op
		if fails {
			pass = complement[op]
		}

		if c == nil {
			if pass == token.EQL && !yield(check) {
				return false
			}

			continue
		}

		if check.require(c, pass) && !yield(check) {
			return false
		}
	}

	return true
}

// A numeric requirement can reject a whole range of results. For a
// discarded result, report only a specific value the predicate rejects.
func (check *resultCheck) require(c *ssa.Const, pass token.Token) bool {
	check.reject = ""
	check.number = requirement{}

	if c.Value != nil && c.Value.Kind() == constant.Int {
		if n, ok := constant.Int64Val(c.Value); ok {
			check.number = requirement{pass, n}
		}
	}

	switch {
	case pass == token.EQL || pass == token.NEQ:
		check.reject = rejectedValue(c, pass == token.NEQ)
	case check.number.op == token.ILLEGAL:
		return false
	case !check.number.accepts(0):
		check.reject = "0"
	case pass == token.LSS || pass == token.GTR:
		check.reject = scalarLiteral(c.Value)
	}

	return check.reject != "" || check.number.op != token.ILLEGAL
}

func rejectedValue(c *ssa.Const, rejectEqual bool) string {
	// Zero structs and arrays also have no scalar value in SSA.
	if c.Value == nil {
		if c.IsNil() && rejectEqual {
			return nilLiteral
		}

		return ""
	}

	if rejectEqual {
		return scalarLiteral(c.Value)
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

// A check can be useless even when the value it reads is completely
// unknown. Do not use the success of the current production code as proof.
func (q *assertionQuery) checkQuality(c *predicate, d Routine) {
	b := c.branch.Block()
	if q.stops.before(c.branch) {
		return
	}

	fail := b.Succs[0]
	if !c.rejects {
		fail = b.Succs[1]
	}

	if len(fail.Preds) != 1 {
		return
	}

	gap := Gap{Files: d.Files, Pos: c.failure}
	if reason := q.ineffective(c); reason != "" {
		gap.Kind = "ineffective_assertion"
		gap.Message = fmt.Sprintf(
			"the failure check in %s cannot fail because %s. Check an independent result or remove the check",
			d.Function.Name(),
			reason,
		)
	} else if !d.TargetDependent {
		gap.Kind = "masked_test_case"
		gap.Message = q.maskedCase(c, d)
	}

	if gap.Message != "" {
		q.findings = append(q.findings, gap)
	}
}

func (q *assertionQuery) ineffective(c *predicate) string {
	test := c.branch.Cond
	if result, known := invariantComparison(test); known && result != c.rejects {
		return "the comparison has a fixed result for every input"
	}

	// Follow dominators, never siblings. Both the entry into a sole-predecessor
	// arm and the opposite arm stopping the test can establish a prior decision.
	block := c.branch.Block()
	failure := literalDemand(c.branch, c.rejects)

	remaining := q.limit
	for b := block.Idom(); b != nil && remaining > 0; b = b.Idom() {
		remaining--

		before, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok || b.Succs[0] == b.Succs[1] {
			continue
		}

		equal, known := sameDecision(before.Cond, test)
		if known && q.stops.requiresEdge(b, block, equal != c.rejects) {
			return "an earlier guard already establishes the same result"
		}

		if failure.subject != nil && q.stops.excludes(before, block, failure) {
			return "an earlier guard rules out the failure on this value"
		}
	}

	return ""
}

// Restrict this proof to constants in the assertion. A result predicted
// from the production body today does not make the check redundant.
func literalDemand(branch *ssa.If, take bool) demand {
	cmp, ok := branch.Cond.(*ssa.BinOp)
	if !ok {
		return demand{}
	}

	for _, v := range []ssa.Value{cmp.X, cmp.Y} {
		if c, ok := v.(*ssa.Const); ok {
			return comparisonDemand(cmp, map[ssa.Value]fact{v: constantFact(c)}, take)
		}
	}

	return demand{}
}

func (stops testStops) excludes(before *ssa.If, at *ssa.BasicBlock, failure demand) bool {
	for _, take := range []bool{true, false} {
		if stops.requiresEdge(before.Block(), at, take) &&
			failure.conflicts(literalDemand(before, take)) {
			return true
		}
	}

	return false
}

func (stops testStops) requiresEdge(from, to *ssa.BasicBlock, take bool) bool {
	next, other := from.Succs[0], from.Succs[1]
	if !take {
		next, other = other, next
	}

	return stops[other] != nil || len(next.Preds) == 1 && next.Dominates(to)
}

// Equal SSA operands refer to the same evaluation. New calls, field
// loads or reads of a mutable collection do not have this guarantee.
func sameDecision(a, b ssa.Value) (bool, bool) {
	if a == b {
		return true, true
	}

	x, ok := a.(*ssa.BinOp)

	y, other := b.(*ssa.BinOp)
	if !ok || !other || !comparisonOp(x.Op) || !sameValue(x.X, y.X) || !sameValue(x.Y, y.Y) {
		return false, false
	}

	switch {
	case x.Op == y.Op:
		return true, true
	case (x.Op == token.EQL || x.Op == token.NEQ || integerType(x.X.Type())) && complement[x.Op] == y.Op:
		return false, true
	}

	return false, false
}

func invariantComparison(v ssa.Value) (bool, bool) {
	cmp, ok := v.(*ssa.BinOp)
	if !ok || !comparisonOp(cmp.Op) {
		return false, false
	}

	if equalOperands(cmp.X, cmp.Y) {
		return cmp.Op == token.EQL || cmp.Op == token.LEQ || cmp.Op == token.GEQ, true
	}

	call, ok := cmp.X.(*ssa.Call)
	if !ok || !builtinNamed(call, lengthBuiltin) || (cmp.Op != token.LSS && cmp.Op != token.GEQ) {
		return false, false
	}

	n, ok := cmp.Y.(*ssa.Const)

	return cmp.Op == token.GEQ, ok && n.Value != nil && constant.Sign(n.Value) == 0
}

func equalOperands(x, y ssa.Value) bool {
	if x != y {
		a, ok := x.(*ssa.Call)
		b, other := y.(*ssa.Call)

		return ok && other && lengthOperand(a) != nil && lengthOperand(a) == lengthOperand(b)
	}

	switch v := x.Type().Underlying().(type) {
	case *types.Basic:
		return v.Info()&(types.IsBoolean|types.IsInteger|types.IsString) != 0
	case *types.Pointer, *types.Chan:
		return true
	}

	return false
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

		if failureMethod(staticFunc(call)) {
			return call.Pos()
		}

		return token.NoPos
	}

	return token.NoPos
}

// SSA gives a call to t.Fatal or t.Skip a normal successor even though
// the current goroutine stops. Index the first such call in each block.
type testStops map[*ssa.BasicBlock]*ssa.Call

func (stops testStops) before(at ssa.Instruction) bool {
	stop := stops[at.Block()]
	return stop != nil && !instructionBefore(at, stop)
}

// A helper stops its caller only when every path to a return is cut.
// Propagate newly proven stops to callers. Starting with direct exits
// keeps recursive helpers independent of declaration and visit order.
func testExits(decls []Routine) testStops {
	callers := make(map[*ssa.Function][]*ssa.Call)

	for _, d := range decls {
		if d.TestOnly && d.Function != nil {
			indexHelpers(d.Function, callers)
		}
	}

	stops := make(testStops)
	pending := make(map[*ssa.Function]bool)

	for fn := range callers {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				call, ok := ins.(*ssa.Call)
				if !ok {
					continue
				}

				if EndsTest(staticFunc(call)) {
					stops[b] = call
					pending[fn] = true

					break
				}

				callee := call.Call.StaticCallee()
				if _, ok := callers[callee]; ok {
					callers[callee] = append(callers[callee], call)
				}
			}
		}
	}

	stops.propagate(pending, callers)

	return stops
}

func indexHelpers(fn *ssa.Function, callers map[*ssa.Function][]*ssa.Call) {
	callers[fn] = nil
	for _, child := range fn.AnonFuncs {
		indexHelpers(child, callers)
	}
}

func (stops testStops) propagate(
	pending map[*ssa.Function]bool,
	callers map[*ssa.Function][]*ssa.Call,
) {
	for len(pending) > 0 {
		for fn := range pending {
			delete(pending, fn)

			if len(callers[fn]) == 0 || fn.Recover != nil || stops.canReturn(fn) {
				continue
			}

			for _, call := range callers[fn] {
				if !stops.before(call) {
					stops[call.Block()] = call
					pending[call.Parent()] = true
				}
			}

			delete(callers, fn)
		}
	}
}

func (stops testStops) canReturn(fn *ssa.Function) bool {
	returns := false

	walkBlocks(fn, nil, func(last ssa.Instruction) outcome {
		if stops[last.Block()] != nil {
			return 0
		}

		if _, ok := last.(*ssa.Return); ok {
			returns = true
		}

		return either
	})

	return returns
}

// EndsTest reports a Go test exit. For interface calls the caller must
// first rule out custom implementations that can return.
func EndsTest(fn *types.Func) bool {
	if testingMethod(fn) {
		switch fn.Name() {
		case "Skip", "Skipf", "SkipNow", "Fatal", "Fatalf", "FailNow":
			return true
		}

		return false
	}

	return fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "runtime" && fn.Name() == "Goexit"
}

func failureMethod(fn *types.Func) bool {
	if !testingMethod(fn) {
		return false
	}

	return fn.Name() == "Fail" || fn.Name() == "FailNow" || failureDiagnostic(fn.Name())
}

func failureDiagnostic(name string) bool {
	switch name {
	case "Fatal", "Fatalf", "Error", "Errorf":
		return true
	}

	return false
}

func staticFunc(call *ssa.Call) *types.Func {
	fn := call.Call.StaticCallee()
	if fn == nil {
		return nil
	}

	target, _ := fn.Object().(*types.Func)
	if target != nil {
		// A promoted method expression can carry the declared method's
		// object but extract a field from a completely different receiver.
		recv := target.Signature().Recv()
		if recv != nil &&
			(len(call.Call.Args) == 0 || !types.Identical(recv.Type(), call.Call.Args[0].Type())) {
			return nil
		}
	}

	return target
}

// Only built-in scalars can cross the variadic formatting boundary here.
// User methods on named types can change state or fail the test.
func diagnosticArgument(box *ssa.MakeInterface) bool {
	return plainArgument(box) && OnlyInTestDiagnostics(box)
}

// OnlyInTestDiagnostics checks the use of the variadic argument array and
// its other arguments. Callers must also check effects of formatting box.
func OnlyInTestDiagnostics(box *ssa.MakeInterface) bool {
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
		if !ok || !diagnosticArgs(array, box) {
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

func diagnosticArgs(array *ssa.Alloc, box *ssa.MakeInterface) bool {
	for _, ref := range *array.Referrers() {
		switch x := ref.(type) {
		case *ssa.IndexAddr:
			for _, use := range *x.Referrers() {
				if !diagnosticStore(use, x, box) {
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

func diagnosticStore(op ssa.Instruction, addr *ssa.IndexAddr, box *ssa.MakeInterface) bool {
	store, ok := op.(*ssa.Store)
	return ok && store.Addr == addr && (store.Val == box || plainArgument(store.Val))
}

func testingMethod(fn *types.Func) bool {
	return fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "testing" &&
		fn.Signature().Recv() != nil
}

// FormatsDiagnostic reports calls to concrete testing methods that format
// their arguments. Calls through a user implementation of testing.TB do not qualify.
func FormatsDiagnostic(fn *types.Func) bool {
	if !testingMethod(fn) {
		return false
	}

	if _, ok := fn.Signature().Recv().Type().Underlying().(*types.Pointer); !ok {
		return false
	}

	switch fn.Name() {
	case "Log", "Logf", "Skip", "Skipf":
		return true
	}

	return failureDiagnostic(fn.Name())
}
