package deadcode

import (
	"go/ast"
	"go/types"
	"slices"
)

// These standard library operations can call methods by name without
// a call to the method in the checked module.
func looksUpMethod(fn *types.Func) bool {
	if fn.Pkg() == nil {
		return false
	}

	switch fn.Pkg().Path() {
	case "reflect":
		return fn.Name() == "Method" || fn.Name() == "MethodByName" || fn.Name() == "Methods"
	case "html/template", "text/template":
		return fn.Name() == "Execute" || fn.Name() == "ExecuteTemplate"
	case "net/rpc":
		return fn.Name() == "Register" || fn.Name() == "RegisterName"
	}

	return false
}

type reflectedDecodeTarget struct {
	typ    types.Type
	codec  reflectedCodecUse
	mapKey bool
}

type reflectedMarshalTarget struct {
	typ   types.Type
	codec reflectedCodecUse
}

type reflectedTypeParamUse struct {
	index       int
	codec       reflectedCodecUse
	pointerOnly bool
	mapKey      bool
}

type reflectedMarshalTypeParamUse struct {
	typ   types.Type
	codec reflectedCodecUse
}

type reflectedTypeParamUseContext uint8
type reflectedStructFieldUseMode uint8
type reflectedMarshalAddressability uint8

const (
	reflectedDecodeTargetContext reflectedTypeParamUseContext = iota
	reflectedSettableDecodeContext
	reflectedTextDecodeContext
)

const (
	reflectedDecodeStructFields reflectedStructFieldUseMode = iota
	reflectedMarshalStructFields
)

const (
	reflectedMarshalUnaddressable reflectedMarshalAddressability = iota
	reflectedMarshalAddressable
)

func (refl reflectionUses) reflectedUses(
	l *packageLinter,
	call *ast.CallExpr,
) map[string]struct{} {
	fn := calledFunc(l.pkg.TypesInfo, call)
	if fn == nil {
		return nil
	}

	out := make(map[string]struct{})
	walk := func(codec reflectedCodecUse) reflectedUseWalk {
		return reflectedUseWalk{
			decls: refl.decls,
			l:     l,
			out:   out,
			codec: codec,
			call:  call,
			seen:  make(map[string]struct{}),
		}
	}

	targets := refl.reflectedDecodeArguments(l.pkg.TypesInfo, fn, call)
	targets = slices.DeleteFunc(targets, func(target reflectedDecodeTarget) bool {
		return !target.mapKey && !reflectedDecodeTargetType(target.typ)
	})

	targets = append(targets, refl.reflectedGenericDecodeTypes(l, fn, call)...)
	for _, target := range targets {
		if target.mapKey {
			if !l.addReflectedDecodeHookUse(
				out,
				target.typ,
				target.codec,
				reflectedMapKeyHook,
			) &&
				reflectedMapKeyFallbackField(target.codec.hookTag) {
				walk(target.codec).decodeUses(target.typ)
			}

			continue
		}

		walk(target.codec).decodeUses(target.typ)
	}

	marshalTargets := refl.reflectedMarshalTargetTypes(l, fn, call)

	marshalTargets = append(marshalTargets, refl.reflectedGenericMarshalTypes(l, fn, call)...)
	for _, target := range marshalTargets {
		walk(target.codec).marshalUses(target.typ, reflectedMarshalUnaddressable)
	}

	return out
}

// reflectionUses finds struct fields and hook methods that codec calls such
// as json.Unmarshal reach through reflection.
type reflectionUses struct {
	decls      *funcDeclIndex
	wrappers   reflectedWrappers
	typeParams reflectedTypeParams
}

// reflectedUseWalk is the state of one reflected codec traversal: uses go to
// out, and seen guards recursive named types on the current path.
type reflectedUseWalk struct {
	decls *funcDeclIndex
	l     *packageLinter
	out   map[string]struct{}
	codec reflectedCodecUse
	call  *ast.CallExpr
	seen  map[string]struct{}
}

func inspectReflectedCalls(node ast.Node, visit func(*ast.CallExpr)) {
	if node == nil {
		return
	}

	ast.Inspect(node, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}

		call, ok := n.(*ast.CallExpr)
		if ok {
			visit(call)
		}

		return true
	})
}

// Keep the argument type before a wrapper converts it to any. Generic callers
// must defer the pointer check until they know the type arguments.
func (refl reflectionUses) reflectedDecodeArguments(
	info *types.Info,
	fn *types.Func,
	call *ast.CallExpr,
) []reflectedDecodeTarget {
	codec, ok := reflectedDecodeFuncCodec(fn)
	if !ok || len(call.Args) == 0 {
		return refl.wrappers.reflectedWrapperDecodeArguments(info, fn, call)
	}

	argIndex := reflectedDecodeTargetArgIndex(fn, call)
	if argIndex < 0 || argIndex >= len(call.Args) {
		return nil
	}

	typ := reflectedValueType(info, call.Args[argIndex])

	return []reflectedDecodeTarget{{typ: typ, codec: codec}}
}

func (refl reflectionUses) reflectedMarshalTargetTypes(
	l *packageLinter,
	fn *types.Func,
	call *ast.CallExpr,
) []reflectedMarshalTarget {
	codec, ok := reflectedMarshalFuncCodec(fn)
	if !ok || len(call.Args) == 0 {
		return refl.wrappers.reflectedWrapperMarshalTargetTypes(l, fn, call)
	}

	argIndex := reflectedMarshalTargetArgIndex(fn, call)
	if argIndex < 0 || argIndex >= len(call.Args) {
		return nil
	}

	return []reflectedMarshalTarget{{
		typ:   reflectedValueType(l.pkg.TypesInfo, call.Args[argIndex]),
		codec: codec,
	}}
}

func reflectedDecodeTargetType(typ types.Type) bool {
	if typ == nil {
		return false
	}

	_, ok := types.Unalias(typ).(*types.Pointer)

	return ok
}

func (walk reflectedUseWalk) decodeUses(typ types.Type) {
	if walk.l.addReflectedDecodeHookUse(walk.out, typ, walk.codec, reflectedValueHook) {
		return
	}

	if elem, ok := reflectedSequentialContainerElem(typ); ok {
		walk.decodeUses(elem)

		return
	}

	if key, elem, ok := reflectedMapTypes(typ); ok {
		if !walk.l.addReflectedDecodeHookUse(walk.out, key, walk.codec, reflectedMapKeyHook) &&
			reflectedMapKeyFallbackField(walk.codec.hookTag) {
			walk.decodeUses(key)
		}

		walk.decodeUses(elem)

		return
	}

	walk.namedStructUses(typ, reflectedDecodeStructFields, reflectedMarshalUnaddressable)
}

func (walk reflectedUseWalk) marshalUses(
	typ types.Type,
	addressable reflectedMarshalAddressability,
) {
	hook := reflectedTypeMarshalHookMethod(
		typ,
		reflectedHookNames(walk.codec.hookTag, reflectedMarshalStructFields, reflectedValueHook),
		walk.codec.hookTag,
		reflectedMarshalHookAddressability(walk.codec.tag, addressable),
	)
	if hook != nil {
		addReflectedHookFuncUse(walk.out, hook)
		walk.yamlMarshalReturnUses(hook, typ)

		return
	}

	if elem, elemAddressable, ok := reflectedMarshalSequentialContainerElem(
		typ,
		addressable,
	); ok {
		walk.marshalUses(elem, elemAddressable)

		return
	}

	if key, elem, ok := reflectedMapTypes(typ); ok {
		walk.marshalMapKeyUses(key)
		walk.marshalUses(elem, reflectedMarshalUnaddressable)

		return
	}

	walk.namedStructUses(typ, reflectedMarshalStructFields, addressable)
}

func (walk reflectedUseWalk) namedStructUses(
	typ types.Type,
	mode reflectedStructFieldUseMode,
	addressable reflectedMarshalAddressability,
) {
	named, structType := reflectedNamedStructType(typ)
	if structType == nil {
		return
	}

	seenKey, ok := enterReflectedNamedType(walk.seen, named)
	if !ok {
		return
	}

	owners := walk.l.reflectedStructFieldOwners(named, walk.codec, walk.call, mode)
	walk.structFieldsWithOwners(owners, structType, mode, addressable)

	if seenKey != "" {
		delete(walk.seen, seenKey)
	}
}

func (l *packageLinter) addReflectedDecodeHookUse(
	out map[string]struct{},
	typ types.Type,
	codec reflectedCodecUse,
	context reflectedHookContext,
) bool {
	return addReflectedHookUse(
		out,
		typ,
		reflectedHookNames(codec.hookTag, reflectedDecodeStructFields, context),
		codec.hookTag,
	)
}

func (walk reflectedUseWalk) marshalMapKeyUses(typ types.Type) {
	if addReflectedMarshalHookUse(
		walk.out,
		typ,
		reflectedHookNames(walk.codec.hookTag, reflectedMarshalStructFields, reflectedMapKeyHook),
		walk.codec.hookTag,
		reflectedMarshalUnaddressable,
	) {
		return
	}

	if reflectedMapKeyFallbackField(walk.codec.hookTag) {
		walk.marshalUses(typ, reflectedMarshalUnaddressable)
	}
}

func reflectedMarshalHookAddressability(
	tag string,
	addressable reflectedMarshalAddressability,
) reflectedMarshalAddressability {
	if tag == reflectedYAMLTag {
		return reflectedMarshalUnaddressable
	}

	return addressable
}

func reflectedMarshalSequentialContainerElem(
	typ types.Type,
	addressable reflectedMarshalAddressability,
) (types.Type, reflectedMarshalAddressability, bool) {
	typ = types.Unalias(typ)

	switch typ := typ.(type) {
	case *types.Pointer:
		return typ.Elem(), reflectedMarshalAddressable, true
	case *types.Slice:
		return typ.Elem(), reflectedMarshalAddressable, true
	case *types.Array:
		return typ.Elem(), addressable, true
	default:
		return nil, reflectedMarshalUnaddressable, false
	}
}

func reflectedSequentialContainerElem(typ types.Type) (types.Type, bool) {
	typ = types.Unalias(typ)

	switch typ := typ.(type) {
	case *types.Pointer:
		return typ.Elem(), true
	case *types.Slice:
		return typ.Elem(), true
	case *types.Array:
		return typ.Elem(), true
	default:
		return nil, false
	}
}

func reflectedMapTypes(typ types.Type) (types.Type, types.Type, bool) {
	mapping, ok := types.Unalias(typ).Underlying().(*types.Map)
	if !ok {
		return nil, nil, false
	}

	return mapping.Key(), mapping.Elem(), true
}

func reflectedNamedStructType(typ types.Type) (*types.Named, *types.Struct) {
	typ = types.Unalias(typ)
	named := namedDeadCodeType(typ)

	return named, deadCodeStructType(typ)
}

func enterReflectedNamedType(
	seen map[string]struct{},
	named *types.Named,
) (string, bool) {
	if named == nil || named.Obj() == nil || named.Obj().Pkg() == nil {
		return "", true
	}

	key := named.Obj().Pkg().Path() + "." + named.Obj().Name()
	if _, ok := seen[key]; ok {
		return "", false
	}

	seen[key] = struct{}{}

	return key, true
}

func (walk reflectedUseWalk) structFieldsWithOwners(
	owners []*types.Named,
	structType *types.Struct,
	mode reflectedStructFieldUseMode,
	addressable reflectedMarshalAddressability,
) {
	for index := range structType.NumFields() {
		field := structType.Field(index)
		if field == nil {
			continue
		}

		fieldTag := reflectedStructFieldTag(structType.Tag(index), walk.codec.tag)
		if fieldTag.ignored {
			continue
		}

		if field.Exported() {
			for _, owner := range owners {
				addStructFieldUse(walk.out, owner, field.Name())
			}
		}

		if field.Exported() || field.Anonymous() {
			if fieldTag.attr {
				walk.l.addReflectedStructFieldAttrHookUse(
					walk.out,
					field.Type(),
					walk.codec,
					mode,
					addressable,
				)

				continue
			}

			switch mode {
			case reflectedDecodeStructFields:
				walk.decodeUses(field.Type())
			case reflectedMarshalStructFields:
				walk.marshalUses(field.Type(), addressable)
			}
		}
	}
}

func (l *packageLinter) addReflectedStructFieldAttrHookUse(
	out map[string]struct{},
	typ types.Type,
	codec reflectedCodecUse,
	mode reflectedStructFieldUseMode,
	addressable reflectedMarshalAddressability,
) {
	switch mode {
	case reflectedDecodeStructFields:
		addReflectedHookUse(
			out,
			typ,
			reflectedHookNames(codec.hookTag, reflectedDecodeStructFields, reflectedAttrHook),
			codec.hookTag,
		)
	case reflectedMarshalStructFields:
		addReflectedMarshalHookUse(
			out,
			typ,
			reflectedHookNames(codec.hookTag, reflectedMarshalStructFields, reflectedAttrHook),
			codec.hookTag,
			addressable,
		)
	}
}

func addReflectedHookUse(
	out map[string]struct{},
	typ types.Type,
	names []string,
	hookTag string,
) bool {
	fn := reflectedTypeHookMethod(typ, names, hookTag)
	if fn == nil {
		return false
	}

	key := deadCodeObjectKey(fn)
	if key != "" {
		out[key] = struct{}{}
	}

	return true
}

func addReflectedMarshalHookUse(
	out map[string]struct{},
	typ types.Type,
	names []string,
	hookTag string,
	addressable reflectedMarshalAddressability,
) bool {
	fn := reflectedTypeMarshalHookMethod(typ, names, hookTag, addressable)
	if fn == nil {
		return false
	}

	addReflectedHookFuncUse(out, fn)

	return true
}

func addReflectedHookFuncUse(out map[string]struct{}, fn *types.Func) {
	key := deadCodeObjectKey(fn)
	if key != "" {
		out[key] = struct{}{}
	}
}

func reflectedTypeHookMethod(typ types.Type, names []string, hookTag string) *types.Func {
	named := namedDeadCodeType(typ)
	if named == nil {
		return nil
	}

	for _, name := range names {
		if fn := reflectedTypeMethod(named, name); reflectedHookMethodSignature(fn, hookTag, name) {
			return fn
		}

		if fn := reflectedTypeMethod(
			types.NewPointer(named),
			name,
		); reflectedHookMethodSignature(fn, hookTag, name) {
			return fn
		}
	}

	return nil
}

func reflectedTypeMarshalHookMethod(
	typ types.Type,
	names []string,
	hookTag string,
	addressable reflectedMarshalAddressability,
) *types.Func {
	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		return reflectedTypeMethodSetMethod(ptr, names, hookTag, reflectedMarshalUnaddressable)
	}

	named, _ := typ.(*types.Named)
	if named == nil {
		return nil
	}

	if fn := reflectedTypeMethodSetMethod(
		named,
		names,
		hookTag,
		reflectedMarshalUnaddressable,
	); fn != nil {
		return fn
	}

	if addressable == reflectedMarshalAddressable {
		return reflectedTypeMethodSetMethod(named, names, hookTag, reflectedMarshalAddressable)
	}

	return nil
}

func reflectedTypeMethodSetMethod(
	typ types.Type,
	names []string,
	hookTag string,
	addressable reflectedMarshalAddressability,
) *types.Func {
	for _, name := range names {
		obj, _, _ := types.LookupFieldOrMethod(
			typ,
			addressable == reflectedMarshalAddressable,
			nil,
			name,
		)
		if fn, _ := obj.(*types.Func); reflectedHookMethodSignature(fn, hookTag, name) {
			return fn
		}
	}

	return nil
}

func reflectedTypeMethod(typ types.Type, name string) *types.Func {
	obj, _, _ := types.LookupFieldOrMethod(typ, true, nil, name)
	fn, _ := obj.(*types.Func)

	return fn
}
