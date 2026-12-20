package observe

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"path/filepath"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
)

// Arguments joins direct inputs to a formal parameter. An untracked
// parameter, or any argument we cannot account for, prevents a proof.
type Arguments map[*types.Var]*argument

type argument struct {
	fixed   Input
	sources []*types.Var
}

// Input can be exact (a scalar, nil or a zero aggregate) or carry
// only nilness. The latter is insufficient to fix a signature.
type Input struct {
	literal string
	Value   constant.Value
	NonNil  bool
}

func (v Input) aggregate() bool {
	return v.Value == nil && v.literal != "" && !v.IsNil()
}

func (v Input) IsNil() bool {
	return v.literal == nilLiteral
}

func (v Input) Text() string {
	if len(v.literal) > 64 && v.Value != nil && v.Value.Kind() == constant.String {
		return "the same string"
	}

	return v.literal
}

// ZeroOption is the package-only check for a parameter always given its
// zero value. Boolean modes have their own package check.
func (v Input) ZeroOption() bool {
	return v.literal == nilLiteral || v.literal == "0" || v.literal == `""` ||
		v.aggregate()
}

// Track joins the fixed prefix. Skip parameters shared between different
// generic instantiations and the variadic tail.
func (a Arguments) Track(sig *types.Signature) *types.Tuple {
	if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
		return nil
	}

	params := sig.Params()
	if sig.Variadic() && params.Len() == 1 {
		return nil
	}

	for param := range params.Variables() {
		if sig.Variadic() && param == params.At(params.Len()-1) {
			break
		}

		if param.Name() != "" && param.Name() != "_" {
			a[param] = &argument{}
		}
	}

	return params
}

func (a Arguments) Forget(params *types.Tuple) {
	for param := range params.Variables() {
		delete(a, param)
	}
}

// CallInputs joins exactly the indexed calls, including tests. Baseline
// and edited programs must use the same treatment of SSA forwarding and
// unevaluated operands. Only the set of omitted calls can differ.
func (d Routine) CallInputs(removed map[*ssa.Call]bool, after *Constants) Arguments {
	if d.CompileOnlyUse || !d.direct() {
		return nil
	}

	joined := make(Arguments)

	params := joined.Track(d.Function.Signature)
	if len(joined) == 0 {
		return nil
	}

	production := false

	for _, site := range d.Calls {
		if removed[site.Call] {
			continue
		}

		if len(site.Direct) != params.Len() {
			return nil
		}

		production = production || !site.Test
		site.joinInputs(params, joined, after)
	}

	if !production {
		return nil
	}

	return joined
}

func (site CallSite) joinInputs(params *types.Tuple, joined Arguments, after *Constants) {
	for i, value := range site.Direct {
		param := params.At(i)

		state := joined[param]
		if state == nil {
			continue
		}

		if after != nil && value.literal == "" {
			args := site.Call.Call.Args
			value = after.changedArgument(args[len(args)-params.Len()+i])
		}

		if value.literal != "" {
			if !state.merge(value) {
				delete(joined, param)
			}
		} else if !state.forward(site.Call, i, params.Len()) {
			delete(joined, param)
		}
	}
}

// A changed return can feed the next call without appearing in a
// guard. Only reuse direct results, never a partial Phi or an arbitrary
// constant folded by the compiler for the current machine.
func (c *Constants) changedArgument(v ssa.Value) Input {
	switch x := v.(type) {
	case *ssa.ChangeType:
		return c.changedArgument(x.X)
	case *ssa.Call, *ssa.Extract:
		value := c.value(v)
		if value.literal != "" && c.before.value(v).literal == "" {
			return value
		}
	}

	return fieldInput(v, c.zeroField)
}

// RefineInputs extends one simulation with genuinely new constants.
// A cycle cannot resolve itself via a partially joined caller.
func (d Routine) RefineInputs(
	inputs, original Arguments,
	removed map[*ssa.Call]bool,
	after *Constants,
) bool {
	resolve := func(src *types.Var) (Input, bool) {
		if v, ok := inputs.Fixed(src); ok {
			return v, true
		}

		return original.Fixed(src)
	}
	changed := false

	for param, state := range d.CallInputs(removed, after) {
		if _, fixed := original.Fixed(param); fixed || inputs[param] != nil {
			continue
		}

		if _, ok := state.resolve(resolve); ok {
			inputs[param] = state
			changed = true
		}
	}

	return changed
}

// Record uses syntax for constants, including in initializers and deferred
// calls. A forwarded variable must still be the original SSA parameter.
func (a Arguments) Record(
	params *types.Tuple,
	info *types.Info,
	call *ast.CallExpr,
	lookup func() *ssa.Call,
	target func(types.Object) bool,
	sample []Input,
) {
	sig, _ := info.TypeOf(call.Fun).Underlying().(*types.Signature)
	if sig == nil || sig.Params().Len() != params.Len() {
		a.Forget(params)
		return
	}

	count := params.Len()
	if sig.Variadic() {
		count--
	}

	if len(call.Args) < count {
		a.Forget(params)
		return
	}

	for index, expr := range call.Args[:count] {
		param := params.At(index)

		state := a[param]
		if state == nil && sample == nil {
			continue
		}

		arg := ast.Unparen(expr)

		value := literalInput(info, arg, param.Type(), target)
		if sample != nil {
			sample[index] = value
		}

		if state != nil && !state.include(value, arg, index, params.Len(), lookup) {
			delete(a, param)
		}
	}
}

func (state *argument) include(
	value Input,
	arg ast.Expr,
	index, count int,
	lookup func() *ssa.Call,
) bool {
	if value.literal != "" {
		return state.merge(value)
	}

	if _, id := arg.(*ast.Ident); !id || lookup == nil {
		return false
	}

	return state.forward(lookup(), index, count)
}

func (state *argument) forward(call *ssa.Call, index, count int) bool {
	src := forwardedParam(call, index, count)
	if src == nil {
		return false
	}

	state.sources = append(state.sources, src)

	return true
}

func literalInput(
	info *types.Info,
	arg ast.Expr,
	typ types.Type,
	target func(types.Object) bool,
) Input {
	tv := info.Types[arg]
	if tv.IsNil() {
		return Input{literal: nilLiteral}
	}

	if guaranteedNonNil(info, arg, typ) {
		return Input{NonNil: true}
	}

	if lit, ok := arg.(*ast.CompositeLit); ok && len(lit.Elts) == 0 {
		switch typ.Underlying().(type) {
		case *types.Array, *types.Struct:
			return Input{
				literal: types.TypeString(typ, func(*types.Package) string { return "" }) + "{}",
			}
		}
	}

	basic, ok := typ.Underlying().(*types.Basic)
	if !ok || basic.Info()&(types.IsBoolean|types.IsInteger|types.IsString) == 0 ||
		tv.Value == nil {
		return Input{}
	}

	if astutil.TargetDependent(info, arg, target) {
		return Input{}
	}

	return scalarInput(tv.Value)
}

func scalarInput(value constant.Value) Input {
	return Input{literal: scalarLiteral(value), Value: value}
}

func forwardedParam(call *ssa.Call, index, count int) *types.Var {
	if call == nil || call.Call.StaticCallee() == nil || len(call.Call.Args) < count {
		return nil
	}

	v, ok := call.Call.Args[len(call.Call.Args)-count+index].(*ssa.Parameter)
	if !ok {
		return nil
	}

	src, _ := v.Object().(*types.Var)

	return src
}

func (state *argument) merge(value Input) bool {
	if value.literal == "" || (state.fixed.literal != "" && state.fixed.literal != value.literal) {
		return false
	}

	state.fixed = value

	return true
}

// Fixed returns the sole input across production and test calls. Remove
// a parameter during evaluation so a cycle cannot serve as its own proof.
func (a Arguments) Fixed(param *types.Var) (Input, bool) {
	state := a[param]
	if state == nil {
		return Input{}, false
	}

	if len(state.sources) == 0 {
		return state.fixed, state.fixed.literal != ""
	}

	delete(a, param)

	v, ok := state.resolve(a.Fixed)
	if ok {
		a[param] = state
	}

	return v, ok
}

func (state *argument) resolve(lookup func(*types.Var) (Input, bool)) (Input, bool) {
	for _, src := range slices.Compact(state.sources) {
		v, ok := lookup(src)
		if !ok || !state.merge(v) {
			return Input{}, false
		}
	}

	state.sources = nil

	return state.fixed, state.fixed.literal != ""
}

// Shared describes immutable properties of an argument passed by value.
type Shared struct {
	Input
	NonEmpty bool
	Fields   []Field
}

type Field struct {
	Name  string
	Value Input
}

// CompareInputs keeps production separate until a test either supplies a
// different value or agrees with every caller. Only the latter can strengthen
// the signature and return proofs. An unknown argument does neither.
func (s Scenarios) CompareInputs(c *Constants) []Gap {
	s.requireAllSites(s.ordered)

	var out []Gap

	for _, r := range s.ordered {
		if !r.completeInputs() || r.TestOnly || r.CompileOnlyUse {
			continue
		}

		out = r.refineParameters(c.inputs, out)
		r.shareResults(s.returns, c)
	}

	return out
}

// A check can be redundant for every call even though callers disagree
// on an argument. Keep only scalar results shared by all normal exits
// of all production and test inputs. A missing result vetoes the join.
func (r *routine) shareResults(results *returnFacts, c *Constants) {
	fn := r.Function
	if fn.Recover != nil {
		return
	}

	all := slices.Concat(r.production.inputs, r.tests.inputs)

	for slot := range fn.Signature.Results().Len() {
		key := returnSlot{fn: fn, slot: slot}

		var common Input

		for _, in := range all {
			v := results.read(key, in.args).value
			if v.literal == "" || v.aggregate() ||
				common.literal != "" && v.literal != common.literal {
				common = Input{}
				break
			}

			common = v.Input
		}

		if common.literal != "" {
			c.proven[resultSlot{fn, slot}] = common
		}
	}
}

// Iterate the declared parameters. SSA also includes the receiver.
func (r *routine) refineParameters(fixed Arguments, out []Gap) []Gap {
	sig := r.Function.Signature
	params := sig.Params()

	offset := len(r.Function.Params) - params.Len()
	for i := range params.Len() {
		obj := params.At(i)
		if obj.Name() == "" || obj.Name() == "_" || sig.Variadic() && i == params.Len()-1 {
			continue
		}

		if _, ok := fixed.Fixed(obj); ok {
			continue
		}

		slot := i + offset

		value, different := r.compareParameter(slot)
		if different == nil {
			if value.literal != "" {
				fixed[obj] = &argument{fixed: value}
			}

			continue
		}

		if site := different.testCaller(); site != nil {
			out = append(out, r.parameterGap(obj, value, different.args[slot].Input, site))
		}
	}

	return out
}

func (r *routine) completeInputs() bool {
	return r.Callers != nil && !r.partial && !r.production.open && !r.tests.open &&
		len(r.production.inputs) != 0
}

func (r *routine) compareParameter(slot int) (Input, *sample) {
	first := r.production.inputs[0].args[slot].Input
	if first.Value == nil && !first.IsNil() {
		return Input{}, nil
	}

	for _, in := range r.production.inputs[1:] {
		if in.args[slot].literal != first.literal {
			return Input{}, nil
		}
	}

	common := first

	for _, in := range r.tests.inputs {
		x := in.args[slot].Input
		if x.literal == first.literal {
			continue
		}

		if x.Value != nil && first.Value != nil || x.NonNil && first.IsNil() {
			return first, in
		}

		common = Input{}
	}

	return common, nil
}

// Each incoming sample identifies a real call site. Follow a forwarded
// argument back to test code, including a literal table in a fixture.
func (in *sample) testCaller() *CallSite {
	limit := instructionBudget
	seen := make(map[*sample]bool)

	work := []*sample{in}
	for len(work) != 0 && limit > 0 {
		next := work[0]
		work = work[1:]

		if seen[next] {
			continue
		}

		seen[next] = true
		limit--

		for _, c := range next.clients {
			if c.site.Test {
				return c.site
			}

			if c.caller != nil {
				work = append(work, c.caller)
			}
		}
	}

	return nil
}

func (r *routine) parameterGap(param *types.Var, prod, test Input, site *CallSite) Gap {
	fn := Enclosing(site.Call.Parent())

	v := test.Text()
	if test.NonNil {
		v = "a non-nil value"
	} else if v == prod.Text() {
		v = "a different string"
	}

	pos := site.Files.PositionFor(site.Call.Pos(), false)

	return Gap{
		Files: r.Files, Pos: param.Pos(), Kind: "test_only_parameter",
		Message: fmt.Sprintf(
			"parameter %q of %q always receives %s in production. A test call in %s at %s:%d leads to %s. Check whether the option belongs in the production API",
			param.Name(),
			r.Function.Name(),
			prod.Text(),
			fn.Name(),
			filepath.Base(pos.Filename),
			pos.Line,
			v,
		),
	}
}

// Supplement syntax-based guard checks with facts that survive every
// reachable call in both graphs. Retain the original examples separately.
func (r *routine) shareInputs(fixed Arguments) {
	if !r.completeInputs() {
		return
	}

	common := r.sharedArguments(fixed)
	if common != nil {
		obj := r.Function.Object().(*types.Func)
		calls := r.Callers[obj]
		calls.Shared = common
		r.Callers[obj] = calls
	}
}

func (r *routine) sharedArguments(fixed Arguments) []Shared {
	inputs := slices.Concat(r.production.inputs, r.tests.inputs)
	params := r.Function.Params

	var common []Shared

	for i, param := range params {
		// SSA puts the receiver first. The guard walker appends it last.
		slot := i
		if r.Function.Signature.Recv() != nil {
			slot = (i + len(params) - 1) % len(params)
		}

		obj, _ := param.Object().(*types.Var)
		if _, ok := fixed.Fixed(obj); ok {
			continue
		}

		v := inputs[0].sharedInput(param.Type(), i, inputs[1:])
		if !v.scalar() && !v.NonEmpty && len(v.Fields) == 0 {
			continue
		}

		if common == nil {
			common = make([]Shared, len(params))
		}

		common[slot] = v
	}

	return common
}

func (in *sample) sharedInput(t types.Type, slot int, others []*sample) Shared {
	v := in.args[slot]
	out := Shared{Input: v.Input, NonEmpty: v.length > 1}

	for _, in := range others {
		arg := in.args[slot]
		out.restrict(arg.Input)
		out.NonEmpty = out.NonEmpty && arg.length > 1
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok || !v.known() {
		return out
	}

	for i := range st.NumFields() {
		field := st.Field(i)
		if field.Name() == "_" {
			continue
		}

		candidate := v.field(i, field.Type()).Input
		for _, in := range others {
			if !candidate.scalar() {
				break
			}

			candidate.restrict(in.args[slot].field(i, field.Type()).Input)
		}

		if candidate.scalar() {
			out.Fields = append(out.Fields, Field{field.Name(), candidate})
		}
	}

	return out
}

func (x Input) scalar() bool { return x.NonNil || x.IsNil() || x.Value != nil }

func (x *Input) restrict(v Input) {
	if x.literal != v.literal {
		x.literal = ""
		x.Value = nil
	}

	x.NonNil = x.NonNil && v.NonNil
}
