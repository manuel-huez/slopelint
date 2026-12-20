package deadcode

import (
	"go/ast"
	"go/types"
)

func (s ifaceScan) addInterfaceMethodsForValueTargets(
	out map[string]struct{},
	expr ast.Expr,
	targets []types.Type,
) {
	if tuple, ok := s.info.TypeOf(expr).(*types.Tuple); ok {
		for index, target := range targets {
			if index >= tuple.Len() {
				continue
			}

			s.addInterfaceMethodsForType(out, tuple.At(index).Type(), target)
		}

		return
	}

	for _, target := range targets {
		s.addInterfaceMethodsForValue(out, expr, target)
	}
}

func (s ifaceScan) addInterfaceMethodsForValue(
	out map[string]struct{},
	expr ast.Expr,
	target types.Type,
) {
	s.addInterfaceMethodsForType(out, s.info.TypeOf(expr), target)
}

func (iface ifaceUses) typeAssertInterfaceMethodUses(
	l *packageLinter,
	expr *ast.TypeAssertExpr,
) map[string]struct{} {
	if expr == nil || expr.Type == nil {
		return nil
	}

	source := l.pkg.TypesInfo.TypeOf(expr.X)
	target := l.pkg.TypesInfo.TypeOf(expr.Type)
	out := make(map[string]struct{})

	iface.addInterfaceMethodsForAssertedType(l, out, source, target)

	return out
}

func (iface ifaceUses) typeSwitchInterfaceMethodUses(
	l *packageLinter,
	stmt *ast.TypeSwitchStmt,
) map[string]struct{} {
	if stmt == nil || stmt.Body == nil {
		return nil
	}

	source := typeSwitchSourceType(l.pkg.TypesInfo, stmt.Assign)
	if source == nil {
		return nil
	}

	out := make(map[string]struct{})

	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}

		for _, expr := range clause.List {
			iface.addInterfaceMethodsForAssertedType(
				l,
				out,
				source,
				l.pkg.TypesInfo.TypeOf(expr),
			)
		}
	}

	return out
}

func typeSwitchSourceType(info *types.Info, stmt ast.Stmt) types.Type {
	var expr *ast.TypeAssertExpr

	switch stmt := stmt.(type) {
	case *ast.ExprStmt:
		expr, _ = stmt.X.(*ast.TypeAssertExpr)
	case *ast.AssignStmt:
		if len(stmt.Rhs) != 1 {
			return nil
		}

		expr, _ = stmt.Rhs[0].(*ast.TypeAssertExpr)
	}

	if expr == nil {
		return nil
	}

	return info.TypeOf(expr.X)
}

func (iface ifaceUses) addInterfaceMethodsForAssertedType(
	l *packageLinter,
	out map[string]struct{},
	source types.Type,
	target types.Type,
) {
	if source == nil || target == nil || !typeIsInterface(target) {
		return
	}

	if !typeIsInterface(source) {
		l.ifaceScan().addInterfaceMethodsForType(out, source, target)
		return
	}

	for _, receiver := range iface.receivers {
		if !l.ifaceScan().typeSatisfiesInterface(receiver, source) ||
			!l.ifaceScan().typeSatisfiesInterface(receiver, target) {
			continue
		}

		l.ifaceScan().addInterfaceMethodsForType(out, receiver, target)
	}
}

func (graph *deadCodeGraph) candidateReceiverTypes() []types.Type {
	var receivers []types.Type

	for _, decl := range graph.candidates {
		if receiver := deadCodeMethodReceiverType(decl.obj); receiver != nil {
			receivers = append(receivers, receiver)
		}
	}

	return dedupeTypes(receivers)
}

func deadCodeMethodReceiverType(obj types.Object) types.Type {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return nil
	}

	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig == nil || sig.Recv() == nil {
		return nil
	}

	return sig.Recv().Type()
}

func (s ifaceScan) addInterfaceMethodsForType(
	out map[string]struct{},
	source types.Type,
	target types.Type,
) {
	if source == nil || target == nil || typeIsInterface(source) {
		return
	}

	iface, ok := types.Unalias(target).Underlying().(*types.Interface)
	if !ok {
		return
	}

	addBoxedMarshalHookUses(out, source)

	if iface.NumMethods() == 0 || !s.typeSatisfiesInterface(source, target) {
		return
	}

	for method := range iface.Methods() {
		if method == nil {
			continue
		}

		fn := s.lookupInterfaceMethodImplementation(source, method)
		if fn == nil {
			continue
		}

		out[deadCodeObjectKey(fn)] = struct{}{}
	}
}

func (s ifaceScan) typeSatisfiesInterface(source types.Type, target types.Type) bool {
	if types.AssignableTo(source, target) {
		return true
	}

	iface, ok := types.Unalias(target).Underlying().(*types.Interface)
	if !ok {
		return false
	}

	for method := range iface.Methods() {
		if s.lookupInterfaceMethodImplementation(source, method) == nil {
			return false
		}
	}

	return true
}

func (s ifaceScan) lookupInterfaceMethodImplementation(
	source types.Type,
	method *types.Func,
) *types.Func {
	if method == nil {
		return nil
	}

	obj, _, _ := types.LookupFieldOrMethod(
		source,
		true,
		interfaceMethodLookupPackage(s.pkg, method),
		method.Name(),
	)

	fn, ok := obj.(*types.Func)
	if !ok || fn == nil || !methodSignatureMatches(fn, method) {
		return nil
	}

	return fn
}

// Implements reports whether the method can serve the invoked interface,
// including the rest of the interface and imported declaration identities.
func Implements(method, invoked *types.Func, contract types.Type) bool {
	recv := method.Signature().Recv()
	if recv == nil || method.Id() != invoked.Id() || !methodSignatureMatches(method, invoked) {
		return false
	}

	return (ifaceScan{pkg: method.Pkg()}).typeSatisfiesInterface(recv.Type(), contract)
}

func methodSignatureMatches(have *types.Func, want *types.Func) bool {
	haveSig, ok := have.Type().(*types.Signature)
	if !ok || haveSig == nil {
		return false
	}

	wantSig, ok := want.Type().(*types.Signature)
	if !ok || wantSig == nil {
		return false
	}

	return haveSig.Variadic() == wantSig.Variadic() &&
		deadCodeTuplesEquivalent(haveSig.Params(), wantSig.Params()) &&
		deadCodeTuplesEquivalent(haveSig.Results(), wantSig.Results())
}

func deadCodeTuplesEquivalent(left, right *types.Tuple) bool {
	if tupleLen(left) != tupleLen(right) {
		return false
	}

	for index := range tupleLen(left) {
		if !deadCodeTypesEquivalent(left.At(index).Type(), right.At(index).Type()) {
			return false
		}
	}

	return true
}

func deadCodeTypesEquivalent(left types.Type, right types.Type) bool {
	if types.Identical(left, right) {
		return true
	}

	return deadCodeTypeString(left) == deadCodeTypeString(right)
}

func deadCodeTypeString(typ types.Type) string {
	return types.TypeString(types.Unalias(typ), func(pkg *types.Package) string {
		if pkg == nil {
			return ""
		}

		return pkg.Path()
	})
}

func interfaceMethodLookupPackage(current *types.Package, method *types.Func) *types.Package {
	if method.Exported() {
		return current
	}

	return method.Pkg()
}

func typeIsInterface(typ types.Type) bool {
	if typ == nil {
		return false
	}

	_, ok := types.Unalias(typ).Underlying().(*types.Interface)

	return ok
}

// addBoxedMarshalHookUses keeps the marshal hooks of a value stored in an
// interface. An encoder that later gets the interface value, such as
// json.Marshal of a map[string]any, calls them by reflection, and the static
// type at the encoder call no longer shows them.
func addBoxedMarshalHookUses(out map[string]struct{}, source types.Type) {
	for _, tag := range []string{reflectedJSONTag, reflectedXMLTag, reflectedYAMLTag} {
		hook := reflectedTypeMarshalHookMethod(
			source,
			reflectedHookNames(tag, reflectedMarshalStructFields, reflectedValueHook),
			tag,
			reflectedMarshalUnaddressable,
		)
		if hook != nil {
			addReflectedHookFuncUse(out, hook)
		}
	}
}
