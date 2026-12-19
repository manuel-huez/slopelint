package deadcode

import (
	"go/ast"
	"go/types"
)

// ifaceUses finds interface methods a value may reach. When the dynamic type
// is unknown, it checks the receiver types of candidate methods.
type ifaceUses struct {
	receivers []types.Type
}

func (iface ifaceUses) interfaceMethodUses(
	l *packageLinter,
	node ast.Node, stack []ast.Node,
) map[string]struct{} {
	scan := l.ifaceScan()

	switch node := node.(type) {
	case *ast.CallExpr:
		return scan.callInterfaceMethodUses(node)
	case *ast.TypeSwitchStmt:
		return iface.typeSwitchInterfaceMethodUses(l, node)
	case *ast.TypeAssertExpr:
		return iface.typeAssertInterfaceMethodUses(l, node)
	case *ast.AssignStmt:
		return scan.assignInterfaceMethodUses(node)
	case *ast.ValueSpec,
		*ast.CompositeLit,
		*ast.SendStmt,
		*ast.ReturnStmt,
		*ast.IndexExpr,
		*ast.BinaryExpr,
		*ast.CaseClause:
		var out map[string]struct{}

		implicitConversions(scan.info, node, stack, func(target, source types.Type) {
			if target == nil || !types.IsInterface(target) {
				return
			}

			if out == nil {
				out = make(map[string]struct{})
			}

			scan.addInterfaceMethodsForType(out, source, target)
		})

		return out
	default:
		return nil
	}
}

// ifaceScan finds the methods that interface conversions, calls and
// assertions in one package keep alive. It needs only the package's types.
type ifaceScan struct {
	info *types.Info
	pkg  *types.Package
}

func (l *packageLinter) ifaceScan() ifaceScan {
	return ifaceScan{info: l.pkg.TypesInfo, pkg: l.pkg.TypesPkg}
}

// An empty private method can be the only thing sealing an interface.
// Check the production interfaces with the same method lookup used for calls.
func (l *packageLinter) isMarkerMethod(fn *ast.FuncDecl, obj *types.Func) bool {
	if fn.Recv == nil || fn.Body == nil || len(fn.Body.List) != 0 || obj.Exported() {
		return false
	}

	sig := obj.Signature()
	if sig.Recv() == nil || sig.Params().Len() != 0 || sig.Results().Len() != 0 {
		return false
	}

	scan := l.ifaceScan()
	for _, decl := range l.pkg.ProductionDecls {
		group, ok := decl.(*ast.GenDecl)
		if ok && scan.requiresMarker(group, obj, sig.Recv().Type()) {
			return true
		}
	}

	return false
}

func (s ifaceScan) requiresMarker(group *ast.GenDecl, obj *types.Func, receiver types.Type) bool {
	for _, entry := range group.Specs {
		spec, ok := entry.(*ast.TypeSpec)
		if !ok {
			continue
		}

		name, ok := s.info.Defs[spec.Name].(*types.TypeName)
		if !ok {
			continue
		}

		iface, ok := types.Unalias(name.Type()).Underlying().(*types.Interface)
		if !ok || !s.typeSatisfiesInterface(receiver, iface) {
			continue
		}

		for method := range iface.Methods() {
			if method.Name() == obj.Name() &&
				s.lookupInterfaceMethodImplementation(receiver, method) == obj {
				return true
			}
		}
	}

	return false
}

func flowElementValue(expr ast.Expr) ast.Expr {
	if keyed, ok := unparenReflectedExpr(expr).(*ast.KeyValueExpr); ok {
		return keyed.Value
	}

	return expr
}

func (s ifaceScan) genericInstanceInterfaceMethodUses(
	ident *ast.Ident,
) map[string]struct{} {
	if ident == nil {
		return nil
	}

	instance, ok := s.info.Instances[ident]
	if !ok || instance.TypeArgs == nil || instance.TypeArgs.Len() == 0 {
		return nil
	}

	typeParams := genericObjectTypeParams(s.info.Uses[ident])
	if typeParams == nil || typeParams.Len() == 0 {
		return nil
	}

	out := make(map[string]struct{})
	for index := range min(typeParams.Len(), instance.TypeArgs.Len()) {
		s.addInterfaceMethodsForType(
			out,
			instance.TypeArgs.At(index),
			instantiatedConstraint(
				typeParams.At(index).Constraint(),
				typeParams,
				instance.TypeArgs,
			),
		)
	}

	return out
}

// instantiatedConstraint puts the instance's type arguments into a named
// generic constraint such as deduper[D, K], so its methods carry the concrete
// types that the type argument's methods implement. Without validation,
// types.Instantiate fails only on a wrong argument count, which subst cannot
// have; the constraint is then returned unchanged, as before this step.
func instantiatedConstraint(
	constraint types.Type,
	params *types.TypeParamList,
	args *types.TypeList,
) types.Type {
	named, ok := types.Unalias(constraint).(*types.Named)
	if !ok || named.TypeArgs().Len() == 0 {
		return constraint
	}

	subst := make([]types.Type, named.TypeArgs().Len())
	for index := range subst {
		subst[index] = named.TypeArgs().At(index)

		param, ok := subst[index].(*types.TypeParam)
		if ok && param.Index() < min(params.Len(), args.Len()) &&
			params.At(param.Index()) == param {
			subst[index] = args.At(param.Index())
		}
	}

	instance, err := types.Instantiate(nil, named.Origin(), subst, false)
	if err != nil {
		return constraint
	}

	return instance
}

func genericObjectTypeParams(obj types.Object) *types.TypeParamList {
	switch obj := obj.(type) {
	case *types.Func:
		sig, ok := obj.Type().(*types.Signature)
		if !ok || sig == nil {
			return nil
		}

		return sig.TypeParams()
	case *types.TypeName:
		named, ok := obj.Type().(*types.Named)
		if !ok || named == nil {
			return nil
		}

		return named.TypeParams()
	default:
		return nil
	}
}

func (s ifaceScan) assignInterfaceMethodUses(
	assign *ast.AssignStmt,
) map[string]struct{} {
	if assign == nil {
		return nil
	}

	out := make(map[string]struct{})

	if len(assign.Rhs) == 1 {
		targets := make([]types.Type, 0, len(assign.Lhs))
		for _, lhs := range assign.Lhs {
			targets = append(targets, s.info.TypeOf(lhs))
		}

		s.addInterfaceMethodsForValueTargets(out, assign.Rhs[0], targets)

		return out
	}

	for index, rhs := range assign.Rhs {
		if index >= len(assign.Lhs) {
			continue
		}

		s.addInterfaceMethodsForValue(out, rhs, s.info.TypeOf(assign.Lhs[index]))
	}

	return out
}

func tupleTypes(tuple *types.Tuple) []types.Type {
	out := make([]types.Type, 0, tuple.Len())
	for variable := range tuple.Variables() {
		out = append(out, variable.Type())
	}

	return out
}
