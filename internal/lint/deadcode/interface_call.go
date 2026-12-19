package deadcode

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
)

func (s ifaceScan) callInterfaceMethodUses(
	call *ast.CallExpr,
) map[string]struct{} {
	if call == nil {
		return nil
	}

	out := make(map[string]struct{})
	if target := conversionTargetType(s.info, call); target != nil {
		s.addInterfaceMethodsForValue(out, call.Args[0], target)
	}

	sig := callSignature(s.info, call)
	if sig == nil || sig.Params().Len() == 0 {
		return out
	}

	fn := calledFunc(s.info, call)
	for index, arg := range call.Args {
		target, ok := callParamTargetType(sig, index)
		if !ok {
			continue
		}

		s.addInterfaceMethodsForValue(out, arg, target)

		if optional := optionalIOInterface(fn, target); optional != nil {
			s.addInterfaceMethodsForValue(out, arg, optional)
		}
	}

	return out
}

// These APIs can call a second interface on the same concrete argument.
// Resolve that interface from the argument's own io package instance.
func optionalIOInterface(fn *types.Func, target types.Type) types.Type {
	if fn == nil || fn.Pkg() == nil {
		return nil
	}

	switch fn.Pkg().Path() {
	case "github.com/ulikunitz/xz/lzma":
		if fn.Name() == "NewReader" && namedTypeMatches(target, "io", "Reader") {
			return siblingInterface(target, "ByteReader")
		}
	case "io":
		if fn.Name() != "Copy" && fn.Name() != "CopyBuffer" {
			return nil
		}

		switch {
		case namedTypeMatches(target, "io", "Reader"):
			return siblingInterface(target, "WriterTo")
		case namedTypeMatches(target, "io", "Writer"):
			return siblingInterface(target, "ReaderFrom")
		}
	}

	return nil
}

func siblingInterface(target types.Type, name string) types.Type {
	named, _ := namedType(target)

	obj, _ := named.Obj().Pkg().Scope().Lookup(name).(*types.TypeName)
	if obj == nil || !types.IsInterface(obj.Type()) {
		return nil
	}

	return obj.Type()
}

func namedTypeMatches(typ types.Type, pkgPath string, name string) bool {
	named, ok := namedType(typ)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}

	return named.Obj().Pkg().Path() == pkgPath && named.Obj().Name() == name
}

func namedType(typ types.Type) (*types.Named, bool) {
	if typ == nil {
		return nil, false
	}

	named, ok := types.Unalias(typ).(*types.Named)

	return named, ok
}

func callParamTargetType(sig *types.Signature, argIndex int) (types.Type, bool) {
	params := sig.Params()
	paramIndex := argIndex

	if sig.Variadic() && argIndex >= params.Len()-1 {
		paramIndex = params.Len() - 1
	}

	if paramIndex >= params.Len() {
		return nil, false
	}

	target := params.At(paramIndex).Type()
	if sig.Variadic() && argIndex >= params.Len()-1 {
		if slice, ok := types.Unalias(target).Underlying().(*types.Slice); ok {
			target = slice.Elem()
		}
	}

	return target, true
}

func conversionTargetType(info *types.Info, call *ast.CallExpr) types.Type {
	if call == nil || len(call.Args) != 1 {
		return nil
	}

	if _, ok := call.Fun.(*ast.FuncType); ok {
		return info.TypeOf(call.Fun)
	}

	target := info.TypeOf(call.Fun)
	if target == nil {
		return nil
	}

	if _, ok := types.Unalias(target).Underlying().(*types.Interface); !ok {
		return nil
	}

	return target
}

func callSignature(info *types.Info, call *ast.CallExpr) *types.Signature {
	typ := info.TypeOf(call.Fun)
	if typ == nil {
		return nil
	}

	if sig, ok := types.Unalias(typ).Underlying().(*types.Signature); ok {
		return sig
	}

	return nil
}

func calledFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	if call == nil {
		return nil
	}

	return calledFuncExpr(info, call.Fun)
}

func calledFuncExpr(info *types.Info, expr ast.Expr) *types.Func {
	switch fun := expr.(type) {
	case *ast.Ident:
		obj, _ := info.Uses[fun].(*types.Func)

		return obj
	case *ast.SelectorExpr:
		if selection := info.Selections[fun]; selection != nil {
			obj, _ := selection.Obj().(*types.Func)

			return obj
		}

		obj, _ := info.Uses[fun.Sel].(*types.Func)

		return obj
	case *ast.IndexExpr:
		return calledFuncExpr(info, fun.X)
	case *ast.IndexListExpr:
		return calledFuncExpr(info, fun.X)
	default:
		return nil
	}
}

func fmtArguments(info *types.Info, call *ast.CallExpr, name string) []fmtStringerParamUse {
	first, ok := fmtUnformattedFirstArg(name)

	var verbs []byte

	if !ok {
		index, formatted := fmtFormatArgIndex(name)
		if !formatted || index >= len(call.Args) {
			return nil
		}

		first = index + 1
		if format, known := constantStringValue(info, call.Args[index]); known {
			verbs = fmtStringVerbs(format)
		}
	}

	var uses []fmtStringerParamUse

	for index := first; index < len(call.Args); index++ {
		use := fmtStringerParamUse{
			index: index,
			slice: call.Ellipsis.IsValid() && index == len(call.Args)-1,
		}
		if offset := index - first; offset < len(verbs) {
			switch {
			case use.slice:
				use.format.slots = string(verbs[offset:])
			case verbs[offset] == 0:
				continue
			default:
				use.format.scalar = verbs[offset]
			}
		}

		uses = append(uses, use)
	}

	return uses
}

func fmtUnformattedFirstArg(name string) (int, bool) {
	switch name {
	case "Append", "Appendln", "Fprint", "Fprintln":
		return 1, true
	case "Print", "Println", "Sprint", "Sprintln":
		return 0, true
	default:
		return 0, false
	}
}

func fmtFormatArgIndex(name string) (int, bool) {
	switch name {
	case "Appendf", "Fprintf":
		return 1, true
	case "Errorf", "Printf", "Sprintf":
		return 0, true
	default:
		return 0, false
	}
}

func constantStringValue(info *types.Info, expr ast.Expr) (string, bool) {
	value := info.Types[expr].Value
	if value == nil || value.Kind() != constant.String {
		return "", false
	}

	return constant.StringVal(value), true
}

// A zero byte reserves an operand such as a formatting width without
// treating it as a use of String. An escaped percent consumes no argument.
func fmtStringVerbs(format string) []byte {
	var verbs []byte

	for {
		_, s, ok := strings.Cut(format, "%")
		if !ok || s == "" {
			return verbs
		}

		if s[0] == '%' {
			format = s[1:]
			continue
		}

		rest := strings.TrimLeft(s, "#+-0 ")
		sharp := strings.Contains(s[:len(s)-len(rest)], "#")

		i, arg := skipFmtWidthOrPrecision(rest, 0, len(verbs))
		if i < len(rest) && rest[i] == '.' {
			i, arg = skipFmtWidthOrPrecision(rest, i+1, arg)
		}

		if i >= len(rest) || strings.IndexByte("[%", rest[i]) >= 0 {
			// Leave argument positions open for malformed directives,
			// explicit indexes and a percent with flags or width.
			return nil
		}

		for len(verbs) <= arg {
			verbs = append(verbs, 0)
		}

		if fmtVerbUsesStringer(rest[i], sharp) {
			verbs[arg] = rest[i]
		}

		format = rest[i+1:]
	}
}

func skipFmtWidthOrPrecision(format string, index int, argIndex int) (int, int) {
	if index >= len(format) {
		return index, argIndex
	}

	if format[index] == '*' {
		return index + 1, argIndex + 1
	}

	for index < len(format) && format[index] >= '0' && format[index] <= '9' {
		index++
	}

	return index, argIndex
}

func fmtVerbUsesStringer(verb byte, sharp bool) bool {
	switch verb {
	case 's', 'q', 'x', 'X':
		return true
	case 'v':
		return !sharp
	default:
		return false
	}
}

// Only a top-level pointer to a compound value is dereferenced. Preserve
// this distinction for an interface slice printed whole versus expanded.
type formatOperand struct {
	origin   *fmtStringerTypes
	typ      types.Type
	top      bool
	embedded bool
}

func (iface ifaceUses) addFormattedUses(
	out map[string]struct{},
	value fmtStringerTypes,
	verb byte,
) {
	seen := make(map[formatOperand]bool)

	pending := make([]formatOperand, 0, len(value.values))

	var root *fmtStringerTypes
	if len(value.slices) > 0 {
		root = &value
	}

	for _, typ := range value.values {
		pending = append(pending, formatOperand{typ: typ, top: true, origin: root})
	}

	for len(pending) > 0 {
		i := len(pending) - 1
		item := pending[i]
		pending = pending[:i]

		item.typ = types.Unalias(item.typ)
		if seen[item] {
			continue
		}

		seen[item] = true

		fn := item.method()
		if fn == nil {
			pending = item.members(pending, out, verb)
			continue
		}

		if !typeIsInterface(item.typ) {
			out[deadCodeObjectKey(fn)] = struct{}{}
			continue
		}

		for _, receiver := range iface.receivers {
			if types.AssignableTo(receiver, item.typ) {
				pending = append(
					pending,
					formatOperand{typ: receiver, top: item.top, origin: item.origin},
				)
			}
		}
	}
}

func (v formatOperand) members(
	pending []formatOperand,
	out map[string]struct{},
	verb byte,
) []formatOperand {
	switch t := v.typ.Underlying().(type) {
	case *types.Pointer:
		if v.top {
			switch t.Elem().Underlying().(type) {
			case *types.Struct, *types.Map, *types.Slice, *types.Array:
				return append(pending, formatOperand{typ: t.Elem()})
			}
		}
	case *types.Map:
		return append(pending, formatOperand{typ: t.Key()}, formatOperand{typ: t.Elem()})
	case *types.Slice:
		return v.elements(pending, t.Elem(), verb)
	case *types.Array:
		if t.Len() != 0 {
			return v.elements(pending, t.Elem(), verb)
		}
	case *types.Struct:
		return v.fields(pending, out, t)
	}

	return pending
}

func (v formatOperand) fields(
	pending []formatOperand,
	out map[string]struct{},
	st *types.Struct,
) []formatOperand {
	owner, _ := v.typ.(*types.Named)

	for field := range st.Fields() {
		if field.Exported() {
			addStructFieldUse(out, owner, field.Name())
			pending = append(pending, formatOperand{typ: field.Type()})

			continue
		}
		// An embedded struct can expose its exported fields even when
		// reflection cannot call methods on the embedded value itself.
		if _, ok := field.Type().Underlying().(*types.Struct); ok && field.Embedded() {
			pending = append(pending, formatOperand{typ: field.Type(), embedded: true})
		}
	}

	return pending
}

func (v formatOperand) elements(
	pending []formatOperand,
	elem types.Type,
	verb byte,
) []formatOperand {
	if v.origin != nil && typeIsInterface(elem) {
		known := len(v.origin.slices) > 0
		for _, element := range v.origin.slices {
			known = known && len(element.value.values) > 0
			for _, child := range element.value.values {
				pending = append(pending, formatOperand{typ: child, origin: element.value})
			}
		}

		if known {
			return pending
		}
	}

	// The other supported verbs (s, q, x and X) format bytes together.
	if basic, ok := elem.Underlying().(*types.Basic); ok && basic.Kind() == types.Uint8 &&
		verb != 'v' {
		return pending
	}

	return append(pending, formatOperand{typ: elem})
}

// For the string verbs, fmt tries Formatter, error, then Stringer.
// Exact parameter and result types matter for implementing an interface.
func (v formatOperand) method() *types.Func {
	typ := v.typ
	if _, basic := typ.(*types.Basic); basic || v.embedded {
		return nil
	}

	for _, name := range []string{"Format", "Error", "String"} {
		obj, _, _ := types.LookupFieldOrMethod(typ, false, nil, name)

		fn, ok := obj.(*types.Func)
		if !ok {
			continue
		}

		sig := fn.Signature()
		if name == "Format" {
			if formatterSignature(sig) {
				return fn
			}
		} else if sig.Params().Len() == 0 && sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), types.Typ[types.String]) {
			return fn
		}
	}

	return nil
}

func formatterSignature(sig *types.Signature) bool {
	if sig.Params().Len() != 2 || sig.Results().Len() != 0 ||
		!types.Identical(sig.Params().At(1).Type(), types.Typ[types.Rune]) {
		return false
	}

	state, ok := types.Unalias(sig.Params().At(0).Type()).(*types.Named)

	return ok && state.Obj().Pkg() != nil && state.Obj().Pkg().Path() == fmtPackagePath &&
		state.Obj().Name() == "State"
}

type fmtStringerParamUse struct {
	position int // One-based position in a literal, zero when unknown.
	index    int
	format   formatVerbs
	variadic bool
	slice    bool
}

// A scalar verb applies to every visit, including each iteration of a
// range loop. Only a variadic expansion consumes verbs by position.
type formatVerbs struct {
	scalar byte
	slots  string
}

func (v formatVerbs) at(slot int) byte {
	if v.scalar != 0 {
		return v.scalar
	}

	if slot >= 0 && slot < len(v.slots) {
		return v.slots[slot]
	}
	// fmt also prints extra operands with %v. An unknown position must
	// allow the same methods as unformatted output.
	return 'v'
}

type fmtStringerVarRef struct {
	obj  *types.Var
	root types.Object
	path string
}

type fmtStringerParamState struct {
	aliases map[fmtStringerVarRef][]fmtStringerParamUse
	slices  map[fmtStringerVarRef][]fmtStringerParamUse
}

type fmtStringerResultState struct {
	values map[int][]fmtStringerParamUse
	slices map[int][]fmtStringerParamUse
}

const (
	fmtPackagePath          = "fmt"
	fmtStringerDedupeMinLen = 2
)

func dedupeComparable[T comparable](values []T, minLen int) []T {
	if len(values) < minLen {
		return values
	}

	seen := make(map[T]struct{}, len(values))
	out := make([]T, 0, len(values))

	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}

		seen[value] = struct{}{}
		out = append(out, value)
	}

	return out
}
