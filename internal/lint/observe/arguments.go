package observe

import (
	"go/ast"
	"go/constant"
	"go/types"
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

	src := forwardedParam(lookup(), index, count)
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

	for _, src := range slices.Compact(state.sources) {
		v, ok := a.Fixed(src)
		if !ok || !state.merge(v) {
			return Input{}, false
		}
	}

	state.sources = nil
	a[param] = state

	return state.fixed, state.fixed.literal != ""
}
