package deadcode

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"iter"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// useCollector finds what a node uses: identifiers, selections, struct
// literal fields, interface methods a value may reach, fmt String methods and
// reflected codec fields. Its parts keep caches for the whole run.
type useCollector struct {
	ignored map[*Package]map[token.Pos]struct{}
	iface   ifaceUses
	fmt     fmtConcreteFlow
	reflect reflectionUses
}

func (uses *useCollector) staticUses(l *packageLinter, node ast.Node) map[string]struct{} {
	out := make(map[string]struct{})

	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return true
		}

		uses.addNonIdentUses(l, out, n)

		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}

		if _, ignored := uses.ignored[l.pkg][ident.Pos()]; ignored {
			return true
		}

		for key := range l.ifaceScan().genericInstanceInterfaceMethodUses(ident) {
			out[key] = struct{}{}
		}

		obj := canonicalDeadCodeObject(l.pkg.TypesInfo.Uses[ident])
		if obj == nil {
			return true
		}

		key := deadCodeObjectKey(obj)
		if key != "" {
			out[key] = struct{}{}
		}

		return true
	})

	return out
}

func (uses *useCollector) addNonIdentUses(
	l *packageLinter,
	out map[string]struct{},
	node ast.Node,
) {
	for key := range uses.iface.interfaceMethodUses(l, node) {
		out[key] = struct{}{}
	}

	switch node := node.(type) {
	case *ast.CallExpr:
		for key := range uses.reflect.reflectedUses(l, node) {
			out[key] = struct{}{}
		}
	case *ast.CompositeLit:
		for key := range l.compositeLitFieldUses(node) {
			out[key] = struct{}{}
		}
	case *ast.SelectorExpr:
		l.addSelectionUse(out, node)
	}
}

func (l *packageLinter) addSelectionUse(
	out map[string]struct{},
	selector *ast.SelectorExpr,
) {
	selection := l.pkg.TypesInfo.Selections[selector]
	if selection == nil {
		return
	}

	switch obj := selection.Obj().(type) {
	case *types.Func:
		out[deadCodeObjectKey(obj)] = struct{}{}
	case *types.Var:
		if !obj.IsField() {
			return
		}

		key := selectionStructFieldKey(selection)
		if key != "" {
			out[key] = struct{}{}
		}
	}
}

func (l *packageLinter) compositeLitFieldUses(
	lit *ast.CompositeLit,
) map[string]struct{} {
	typ := l.pkg.TypesInfo.TypeOf(lit)
	named := namedDeadCodeType(typ)

	structType := deadCodeStructType(typ)
	if named == nil || structType == nil {
		return nil
	}

	out := make(map[string]struct{})

	forEachCompositeLitStructField(
		lit,
		structType,
		func(_ ast.Expr, _ *types.Var, fieldName string) {
			if fieldName == "" {
				return
			}

			if key := compositeLitFieldKey(named, fieldName); key != "" {
				out[key] = struct{}{}
			}
		},
	)

	return out
}

// compositeLitFieldKey keys a field named in a literal of named. The name
// may be promoted from an embedded struct, which then owns the field.
func compositeLitFieldKey(named *types.Named, fieldName string) string {
	obj, index, _ := types.LookupFieldOrMethod(named, false, named.Obj().Pkg(), fieldName)
	if _, ok := obj.(*types.Var); !ok {
		return ""
	}

	return deadCodeStructFieldKeyFromNamed(structFieldOwner(named, index), fieldName)
}

func addStructFieldUse(
	out map[string]struct{},
	named *types.Named,
	fieldName string,
) {
	key := deadCodeStructFieldKeyFromNamed(named, fieldName)
	if key == "" {
		return
	}

	out[key] = struct{}{}
}

func selectionStructFieldKey(selection *types.Selection) string {
	obj, ok := selection.Obj().(*types.Var)
	if !ok || !obj.IsField() {
		return ""
	}

	return deadCodeStructFieldKeyFromNamed(selectionStructFieldOwner(selection), obj.Name())
}

func selectionStructFieldOwner(selection *types.Selection) *types.Named {
	return structFieldOwner(selection.Recv(), selection.Index())
}

// structFieldOwner returns the struct type that declares the field indexPath
// reaches from typ, through embedded fields.
func structFieldOwner(typ types.Type, indexPath []int) *types.Named {
	for indexPosition, fieldIndex := range indexPath {
		named := namedDeadCodeType(typ)

		structType := deadCodeStructType(typ)
		if structType == nil || fieldIndex < 0 || fieldIndex >= structType.NumFields() {
			return nil
		}

		if indexPosition == len(indexPath)-1 {
			return named
		}

		typ = structType.Field(fieldIndex).Type()
	}

	return nil
}

type fieldUse uint8

const (
	fieldRead fieldUse = 1 << iota
	// fieldAssign stores a value, maybe the zero value.
	fieldAssign
	// fieldSet may store a value other than the zero value.
	fieldSet
	// fieldInput is an explicit value, rather than a possible write
	// via an alias or a constant that is zero in this build.
	fieldInput
)

// fieldSite is one selector or composite literal key that names a field.
type fieldSite struct {
	pkg  *Package
	fn   *ast.FuncDecl
	sel  *ast.SelectorExpr
	use  fieldUse
	self bool
	// stmt and scope are set for a plain `x.f = v`: the statement and the
	// block, case or select clause that holds it.
	stmt      *ast.AssignStmt
	scope     ast.Node
	inClosure bool
	// Tests can set fields or observe values after a function returns.
	test bool
}

// fieldScan records what production and test code do with each struct field,
// and which struct types code can read or change as a whole, outside
// selectors: reflection on interface values, unsafe pointers, generic code,
// comparisons, map keys, and conversions between struct types. Only the
// whole changes of tests count.
type fieldScan struct {
	sites        map[string][]fieldSite
	testRefs     map[string]string
	readAll      map[string]struct{}
	writeAll     map[string]struct{}
	overwritten  map[string]struct{}
	constructed  map[string]struct{}
	reflectSeen  map[types.Type]reflectedMarshalAddressability
	comparedSeen map[types.Type]struct{}
}

func scanFields(pkgs []*Package, mode deadCodeMode) *fieldScan {
	scan := &fieldScan{
		sites:        make(map[string][]fieldSite),
		testRefs:     make(map[string]string),
		readAll:      make(map[string]struct{}),
		writeAll:     make(map[string]struct{}),
		overwritten:  make(map[string]struct{}),
		constructed:  make(map[string]struct{}),
		reflectSeen:  make(map[types.Type]reflectedMarshalAddressability),
		comparedSeen: make(map[types.Type]struct{}),
	}

	pkgs = slices.DeleteFunc(slices.Clone(pkgs), func(pkg *Package) bool { return pkg == nil })

	for _, pkg := range pkgs {
		for _, decl := range pkg.ProductionDecls {
			scan.visitDecl(fieldSite{pkg: pkg}, decl)
		}
	}

	readAll := scan.readAll
	scan.readAll = make(map[string]struct{})

	for _, pkg := range pkgs {
		for _, decl := range pkg.TestDecls {
			scan.visitDecl(fieldSite{pkg: pkg, test: true}, decl)
		}
	}

	scan.readAll = readAll

	if mode == deadCodePrivate {
		for _, pkg := range pkgs {
			scan.exposeAPI(pkg.TypesPkg)
		}
	}

	return scan
}

func (scan *fieldScan) visitDecl(site fieldSite, decl ast.Decl) {
	site.fn, _ = decl.(*ast.FuncDecl)

	ast.PreorderStack(decl, nil, func(n ast.Node, stack []ast.Node) bool {
		scan.visit(site, n, stack)
		return true
	})
}

func (scan *fieldScan) visit(site fieldSite, n ast.Node, stack []ast.Node) {
	info := site.pkg.TypesInfo

	switch n := n.(type) {
	case *ast.Ident:
		if site.test {
			scan.recordTestUse(deadCodeObjectKey(info.Uses[n]), site)
		}
	case *ast.SelectorExpr:
		selection := info.Selections[n]
		if selection != nil && selection.Kind() == types.FieldVal {
			scan.addSelector(site, n, stack, selectionStructFieldKey(selection))
		}
	case *ast.CompositeLit:
		scan.addCompositeLit(site, n)
	}

	scan.addWholeUses(site, n, stack)
}

func (scan *fieldScan) addSelector(
	site fieldSite,
	sel *ast.SelectorExpr,
	stack []ast.Node,
	key string,
) {
	if key == "" {
		return
	}

	info := site.pkg.TypesInfo
	site.sel = sel
	site.use, site.stmt = selectorUse(info, sel, stack)

	if site.stmt != nil {
		if parent := stack[slices.Index(stack, ast.Node(site.stmt))-1]; isStmtList(parent) {
			site.scope = parent
		}
	}

	site.addContext(info, stack, key)
	scan.recordField(key, site)
}

func (site *fieldSite) addContext(info *types.Info, stack []ast.Node, key string) {
	child := ast.Node(site.sel)
	pure := site.use == fieldRead

	for _, node := range slices.Backward(stack) {
		switch node := node.(type) {
		case *ast.FuncLit:
			site.inClosure = true
		case *ast.AssignStmt:
			site.self = site.self || pure && len(node.Lhs) == 1 && node.Rhs[0] == child &&
				assignsField(info, node, key)
		}

		pure = pure && pureOperand(info, node)
		child = node
	}
}

// pureOperand reports whether node computes a value from its operands with
// no other effect: an operator, index, slice or builtin call.
func pureOperand(info *types.Info, node ast.Node) bool {
	switch node := node.(type) {
	case *ast.ParenExpr, *ast.BinaryExpr, *ast.SliceExpr, *ast.IndexExpr, *ast.StarExpr:
		return true
	case *ast.UnaryExpr:
		return node.Op != token.ARROW
	case *ast.CallExpr:
		return info.Types[node.Fun].IsBuiltin()
	default:
		return false
	}
}

func isStmtList(node ast.Node) bool {
	switch node.(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
		return true
	default:
		return false
	}
}

// assignsField reports whether assign stores into field key. A read on its
// right side through only operators and builtins, as in
// x.f = append(x.f, v), then only builds the field's own next value.
func assignsField(info *types.Info, assign *ast.AssignStmt, key string) bool {
	return slices.ContainsFunc(assign.Lhs, func(lhs ast.Expr) bool {
		sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
		if !ok {
			return false
		}

		selection := info.Selections[sel]

		return selection != nil && selectionStructFieldKey(selection) == key
	})
}

// selectorUse reports what the code around expr, a field selector, does with
// the field. A partial write, such as to an element of an array field or a
// field of a struct field, changes the field.
func selectorUse(info *types.Info, expr ast.Expr, stack []ast.Node) (fieldUse, *ast.AssignStmt) {
	child, index := astutil.UnwrapParentParens(expr, stack)
	if index < 0 {
		return fieldRead, nil
	}

	switch parent := stack[index].(type) {
	case *ast.AssignStmt:
		return assignUse(info, parent, child)
	case *ast.IndexExpr:
		if parent.X == child && isArray(info.TypeOf(child)) {
			use, _ := selectorUse(info, parent, stack[:index])
			return use, nil
		}
	case *ast.SelectorExpr:
		if parent.X == child {
			return memberUse(info, parent, stack[:index]), nil
		}
	}

	return nodeUse(info, stack[:index+1], child), nil
}

func assignUse(
	info *types.Info,
	assign *ast.AssignStmt,
	child ast.Expr,
) (fieldUse, *ast.AssignStmt) {
	lhs := slices.Index(assign.Lhs, child)

	switch {
	case lhs < 0:
		return fieldRead, nil
	case assign.Tok != token.ASSIGN:
		return fieldAssign | fieldSet, nil
	case len(assign.Rhs) == len(assign.Lhs):
		return assignedValue(info, assign.Rhs[lhs], info.TypeOf(child)), assign
	default:
		return fieldAssign | fieldSet, assign
	}
}

// nodeUse reports what parent does with child, a field: an increment or
// range assignment overwrites it, and taking its address lets any code
// change it.
func nodeUse(info *types.Info, stack []ast.Node, child ast.Expr) fieldUse {
	last := len(stack) - 1
	switch parent := stack[last].(type) {
	case *ast.IncDecStmt:
		return fieldAssign | fieldSet
	case *ast.RangeStmt:
		if child == parent.Key || child == parent.Value {
			return fieldAssign | fieldSet
		}
	case *ast.UnaryExpr:
		if parent.Op == token.AND {
			return aliasUse(info, parent, stack[:last])
		}
	case *ast.SliceExpr:
		if parent.X == child && isArray(info.TypeOf(child)) {
			return aliasUse(info, parent, stack[:last])
		}
	}

	return fieldRead
}

func aliasUse(info *types.Info, expr ast.Expr, stack []ast.Node) fieldUse {
	const alias = fieldRead | fieldAssign | fieldSet

	_, parent := astutil.UnwrapParentParens(expr, stack)
	if parent < 0 {
		return alias
	}

	call, ok := stack[parent].(*ast.CallExpr)
	if !ok || !testingLogCall(info, call) {
		return alias
	}

	// A user-defined formatter could change its own receiver.
	typ, ok := info.TypeOf(expr).(interface{ Elem() types.Type })
	if !ok {
		return alias
	}

	if _, basic := types.Unalias(typ.Elem()).(*types.Basic); basic {
		return fieldRead
	}

	return alias
}

// memberUse reports what selecting a method or field of a field value does
// with that field. A pointer method takes its address.
func memberUse(info *types.Info, sel *ast.SelectorExpr, stack []ast.Node) fieldUse {
	selection := info.Selections[sel]
	if selection == nil || isPointer(info.TypeOf(sel.X)) {
		return fieldRead
	}

	if selection.Kind() == types.FieldVal && !selection.Indirect() {
		use, _ := selectorUse(info, sel, stack)
		return use
	}

	method, _ := selection.Obj().(*types.Func)
	if method != nil && isPointer(method.Signature().Recv().Type()) {
		return fieldRead | fieldAssign | fieldSet
	}

	return fieldRead
}

func isPointer(typ types.Type) bool {
	_, ok := types.Unalias(typ).Underlying().(*types.Pointer)

	return ok
}

func isArray(typ types.Type) bool {
	_, ok := types.Unalias(typ).Underlying().(*types.Array)

	return ok
}

// A named constant can vary by build. If it is zero here, keep the field
// but do not count that expression as evidence of a nonzero test input.
func assignedValue(info *types.Info, expr ast.Expr, target types.Type) fieldUse {
	if zeroValue(info, expr, target) {
		return fieldAssign
	}

	value := info.Types[expr].Value
	if target == nil || (value != nil && !types.IsInterface(target) && zeroConstant(value)) {
		return fieldAssign | fieldSet
	}

	return fieldAssign | fieldSet | fieldInput
}

// zeroValue reports whether storing expr in a field of type target stores
// the zero value: nil, a literal 0, "" or false, or an empty struct or array
// literal. Any other value makes an interface field non-nil.
func zeroValue(info *types.Info, expr ast.Expr, target types.Type) bool {
	expr = ast.Unparen(expr)

	if info.Types[expr].IsNil() {
		return true
	}

	if target == nil || types.IsInterface(target) {
		return false
	}

	switch expr := expr.(type) {
	case *ast.BasicLit:
		value := info.Types[expr].Value
		return value != nil && zeroConstant(value)
	case *ast.Ident:
		return info.Uses[expr] == types.Universe.Lookup("false")
	case *ast.CompositeLit:
		_, isStruct := types.Unalias(info.TypeOf(expr)).Underlying().(*types.Struct)
		return len(expr.Elts) == 0 && (isStruct || isArray(info.TypeOf(expr)))
	default:
		return false
	}
}

func zeroConstant(value constant.Value) bool {
	switch value.Kind() {
	case constant.Bool:
		return !constant.BoolVal(value)
	case constant.String:
		return constant.StringVal(value) == ""
	case constant.Int, constant.Float, constant.Complex:
		return constant.Sign(value) == 0
	case constant.Unknown:
		return false
	}

	return false
}

func (scan *fieldScan) addCompositeLit(site fieldSite, lit *ast.CompositeLit) {
	typ := site.pkg.TypesInfo.TypeOf(lit)

	named := namedDeadCodeType(typ)
	structType := deadCodeStructType(typ)

	if named == nil || structType == nil {
		return
	}

	if !site.test && len(lit.Elts) > 0 {
		scan.constructed[deadCodeObjectKey(named.Obj())] = struct{}{}
	}

	forEachCompositeLitStructField(
		lit,
		structType,
		func(value ast.Expr, field *types.Var, name string) {
			key := compositeLitFieldKey(named, name)
			if key == "" {
				return
			}

			site.use = fieldAssign | fieldSet
			if field != nil {
				site.use = assignedValue(site.pkg.TypesInfo, value, field.Type())
			}

			scan.recordField(key, site)
		},
	)
}

// addWholeUses marks the struct types whose fields n lets code read or
// change without naming them.
func (scan *fieldScan) addWholeUses(site fieldSite, n ast.Node, stack []ast.Node) {
	info := site.pkg.TypesInfo

	switch n := n.(type) {
	case *ast.CallExpr:
		if site.test && testingLogCall(info, n) {
			return
		}

		scan.addCallConversions(info, n)
	case *ast.AssignStmt:
		scan.addAssign(site, n)
	case *ast.TypeSpec:
		scan.addDefinedType(info, n)
	case *ast.Ident:
		if instance, ok := info.Instances[n]; ok {
			scan.addTypeArgs(site.pkg, info.Uses[n], instance.TypeArgs)
		}
	default:
		scan.addComparisons(info, n)
		scan.addImplicitConversions(info, n, stack)
	}
}

func (scan *fieldScan) addComparisons(info *types.Info, n ast.Node) {
	switch n := n.(type) {
	case *ast.BinaryExpr:
		if n.Op == token.EQL || n.Op == token.NEQ {
			scan.compared(info.TypeOf(n.X))
			scan.compared(info.TypeOf(n.Y))
		}
	case *ast.SwitchStmt:
		if n.Tag != nil {
			scan.compared(info.TypeOf(n.Tag))
		}
	case *ast.MapType:
		scan.compared(info.TypeOf(n.Key))
	}
}

func (scan *fieldScan) addAssign(site fieldSite, assign *ast.AssignStmt) {
	info := site.pkg.TypesInfo
	targets := make([]types.Type, len(assign.Lhs))

	for index, lhs := range assign.Lhs {
		targets[index] = info.TypeOf(lhs)

		named, ok := types.Unalias(targets[index]).(*types.Named)
		if ok && assign.Tok == token.ASSIGN && !site.test && deadCodeStructType(named) != nil {
			scan.overwritten[deadCodeObjectKey(named.Obj())] = struct{}{}
		}
	}

	if assign.Tok == token.ASSIGN || assign.Tok == token.DEFINE {
		scan.convertAll(targets, exprTypes(info, assign.Rhs))
	}
}

func (scan *fieldScan) addImplicitConversions(info *types.Info, n ast.Node, stack []ast.Node) {
	switch n := n.(type) {
	case *ast.ValueSpec:
		if n.Type != nil {
			targets := slices.Repeat([]types.Type{info.TypeOf(n.Type)}, len(n.Names))
			scan.convertAll(targets, exprTypes(info, n.Values))
		}
	case *ast.ReturnStmt:
		scan.convertAll(enclosingResults(info, stack), exprTypes(info, n.Results))
	case *ast.SendStmt:
		if ch, ok := types.Unalias(info.TypeOf(n.Chan)).Underlying().(*types.Chan); ok {
			scan.convert(ch.Elem(), info.TypeOf(n.Value))
		}
	case *ast.CompositeLit:
		scan.addElementConversions(info, n)
	}
}

func (scan *fieldScan) addElementConversions(info *types.Info, lit *ast.CompositeLit) {
	typ := dereferenceDeadCodeType(info.TypeOf(lit))
	if typ == nil {
		return
	}

	switch typ := typ.Underlying().(type) {
	case *types.Struct:
		forEachCompositeLitStructField(lit, typ, func(value ast.Expr, field *types.Var, _ string) {
			if field != nil {
				scan.convert(field.Type(), info.TypeOf(value))
			}
		})
	case *types.Map:
		for _, elt := range lit.Elts {
			if pair, ok := elt.(*ast.KeyValueExpr); ok {
				scan.convert(typ.Key(), info.TypeOf(pair.Key))
				scan.convert(typ.Elem(), info.TypeOf(pair.Value))
			}
		}
	case interface{ Elem() types.Type }: // slice or array
		for _, elt := range lit.Elts {
			if pair, ok := elt.(*ast.KeyValueExpr); ok {
				elt = pair.Value
			}

			scan.convert(typ.Elem(), info.TypeOf(elt))
		}
	}
}

func enclosingResults(info *types.Info, stack []ast.Node) []types.Type {
	var sig *types.Signature

	for _, node := range slices.Backward(stack) {
		switch node := node.(type) {
		case *ast.FuncLit:
			sig, _ = info.TypeOf(node).(*types.Signature)
		case *ast.FuncDecl:
			if fn, ok := info.Defs[node.Name].(*types.Func); ok {
				sig = fn.Signature()
			}
		default:
			continue
		}

		break
	}

	if sig == nil {
		return nil
	}

	return slices.Collect(func(yield func(types.Type) bool) {
		for result := range sig.Results().Variables() {
			if !yield(result.Type()) {
				return
			}
		}
	})
}

// exprTypes returns the types of the values exprs give, with the results
// of a single call that returns several.
func exprTypes(info *types.Info, exprs []ast.Expr) []types.Type {
	if len(exprs) == 1 {
		if tuple, ok := info.TypeOf(exprs[0]).(*types.Tuple); ok {
			return slices.Collect(func(yield func(types.Type) bool) {
				for value := range tuple.Variables() {
					if !yield(value.Type()) {
						return
					}
				}
			})
		}
	}

	values := make([]types.Type, len(exprs))
	for index, expr := range exprs {
		values[index] = info.TypeOf(expr)
	}

	return values
}

func (scan *fieldScan) convertAll(targets []types.Type, sources []types.Type) {
	if len(targets) != len(sources) {
		return
	}

	for index, source := range sources {
		scan.convert(targets[index], source)
	}
}

// addDefinedType marks the source type of a defined type such as type W P:
// a conversion from P to W copies every field.
func (scan *fieldScan) addDefinedType(info *types.Info, spec *ast.TypeSpec) {
	source := namedDeadCodeType(info.TypeOf(spec.Type))
	if source != nil && !spec.Assign.IsValid() {
		scan.reflected(source, reflectedMarshalAddressable)
	}
}

func (scan *fieldScan) addCallConversions(info *types.Info, call *ast.CallExpr) {
	if value := info.Types[call.Fun]; value.IsType() {
		if len(call.Args) == 1 {
			scan.convert(value.Type, info.TypeOf(call.Args[0]))
		}

		return
	}

	sig := callSignature(info, call)
	if sig == nil {
		return
	}

	sources := exprTypes(info, call.Args)
	if call.Ellipsis.IsValid() {
		sources = sources[:len(sources)-1]
	}

	for index, source := range sources {
		if target, ok := callParamTargetType(sig, index); ok {
			scan.convert(target, source)
		}
	}
}

// convert marks the struct types a conversion from source to target lets
// code read or change as a whole: reflection can reach the value of an
// interface or unsafe pointer, and a conversion between struct types copies
// every field.
func (scan *fieldScan) convert(target types.Type, source types.Type) {
	switch {
	case target == nil || source == nil || types.Identical(target, source):
	case isUnsafePointer(target) || types.IsInterface(target) && !types.IsInterface(source):
		scan.reflected(source, reflectedMarshalUnaddressable)
	case deadCodeStructType(target) != nil && deadCodeStructType(source) != nil:
		scan.reflected(target, reflectedMarshalAddressable)
		scan.reflected(source, reflectedMarshalAddressable)
	}
}

func isUnsafePointer(typ types.Type) bool {
	basic, ok := types.Unalias(typ).(*types.Basic)

	return ok && basic.Kind() == types.UnsafePointer
}

// addTypeArgs marks the type arguments of generic code outside the standard
// library, which can reflect on its values. Standard library generics only
// compare values whose type parameter is comparable.
func (scan *fieldScan) addTypeArgs(pkg *Package, generic types.Object, args *types.TypeList) {
	params := genericObjectTypeParams(generic)
	if params == nil || args == nil || generic.Pkg() == nil {
		return
	}

	std := standardLibraryPath(generic.Pkg().Path(), pkg.ImportPath)

	for index := range args.Len() {
		arg := args.At(index)

		switch {
		case !std:
			scan.reflected(arg, reflectedMarshalAddressable)
		case index < params.Len() && comparableParam(params.At(index)):
			scan.compared(arg)
		}
	}
}

// standardLibraryPath reports whether path is outside the module of current
// and has no domain, as standard library paths do.
func standardLibraryPath(path string, current string) bool {
	first, _, _ := strings.Cut(path, "/")
	currentFirst, _, _ := strings.Cut(current, "/")

	return first != currentFirst && !strings.Contains(first, ".")
}

func comparableParam(param *types.TypeParam) bool {
	iface, ok := param.Constraint().Underlying().(*types.Interface)

	return ok && iface.IsComparable()
}

// reflected marks the struct types reflection can reach from a value of typ.
// Reflection can change only what it reaches through a pointer, slice, map or
// channel.
func (scan *fieldScan) reflected(typ types.Type, addressable reflectedMarshalAddressability) {
	if typ == nil {
		return
	}

	if done, ok := scan.reflectSeen[typ]; ok && done >= addressable {
		return
	}

	scan.reflectSeen[typ] = addressable

	switch typ := types.Unalias(typ).(type) {
	case *types.Named:
		key := deadCodeObjectKey(typ.Obj())
		scan.readAll[key] = struct{}{}

		if addressable == reflectedMarshalAddressable {
			scan.writeAll[key] = struct{}{}
		}

		scan.reflected(typ.Underlying(), addressable)
	case *types.Array:
		scan.reflected(typ.Elem(), addressable)
	case *types.Map:
		scan.reflected(typ.Key(), reflectedMarshalAddressable)
		scan.reflected(typ.Elem(), reflectedMarshalAddressable)
	case interface{ Elem() types.Type }: // pointer, slice or channel
		scan.reflected(typ.Elem(), reflectedMarshalAddressable)
	case *types.Struct:
		for field := range typ.Fields() {
			scan.reflected(field.Type(), addressable)
		}
	}
}

// compared marks the struct types whose fields comparing a value of typ reads.
func (scan *fieldScan) compared(typ types.Type) {
	if typ == nil {
		return
	}

	if _, ok := scan.comparedSeen[typ]; ok {
		return
	}

	scan.comparedSeen[typ] = struct{}{}

	switch typ := types.Unalias(typ).(type) {
	case *types.Named:
		scan.readAll[deadCodeObjectKey(typ.Obj())] = struct{}{}
		scan.compared(typ.Underlying())
	case *types.Array:
		scan.compared(typ.Elem())
	case *types.Struct:
		for field := range typ.Fields() {
			scan.compared(field.Type())
		}
	}
}

// exposeAPI marks the struct types other packages can reach through the
// exported names of pkg: they can print or compare their values.
func (scan *fieldScan) exposeAPI(pkg *types.Package) {
	seen := make(map[types.Type]struct{})

	for _, name := range pkg.Scope().Names() {
		if obj := pkg.Scope().Lookup(name); obj.Exported() {
			scan.exposed(obj.Type(), seen)
		}
	}
}

func (scan *fieldScan) exposed(typ types.Type, seen map[types.Type]struct{}) {
	if _, ok := seen[typ]; typ == nil || ok {
		return
	}

	seen[typ] = struct{}{}

	switch typ := types.Unalias(typ).(type) {
	case *types.Named:
		scan.readAll[deadCodeObjectKey(typ.Obj())] = struct{}{}
		scan.exposedMethods(typ.Methods(), seen)
		scan.exposed(typ.Underlying(), seen)
	case *types.Interface:
		scan.exposedMethods(typ.Methods(), seen)
	case *types.Signature:
		for result := range typ.Results().Variables() {
			scan.exposed(result.Type(), seen)
		}
	case *types.Struct:
		for field := range typ.Fields() {
			scan.exposed(field.Type(), seen)
		}
	case *types.Map:
		scan.exposed(typ.Key(), seen)
		scan.exposed(typ.Elem(), seen)
	case interface{ Elem() types.Type }: // pointer, slice, array or channel
		scan.exposed(typ.Elem(), seen)
	}
}

func (scan *fieldScan) exposedMethods(methods iter.Seq[*types.Func], seen map[types.Type]struct{}) {
	for method := range methods {
		if method.Exported() {
			scan.exposed(method.Type(), seen)
		}
	}
}
