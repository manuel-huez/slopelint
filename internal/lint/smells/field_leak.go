package smells

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

const fieldLeakExampleLimit = 3

type fieldLeakCheck struct {
	ruleEnv

	tangleOf map[*types.TypeName]int
	holderOf map[*types.TypeName]*types.TypeName
}

type guardedStruct struct {
	owner   *types.TypeName
	fields  []*guardedField
	working bool
}

type guardedField struct {
	owner       *guardedStruct
	field       *types.Var
	seenOutside bool
	// changed reports a write outside construction, which makes reads that
	// reach into the field work on live state.
	changed bool
	leaks   []fieldLeakSite
}

type fieldLeakSite struct {
	pos     token.Pos
	caller  string
	through string
	read    bool
}

type fieldWork int

const (
	noWork fieldWork = iota
	// readWork indexes, ranges over, or reads unexported parts of the field.
	readWork
	// writeWork changes the field, takes its address, or calls a method that
	// may change it.
	writeWork
)

type fieldAccessor struct {
	owner  *types.TypeName
	field  *guardedField
	name   string
	setter bool
}

func (l fieldLeakCheck) check() {
	structs, fieldByVar := l.collectGuardedStructs()
	if len(structs) == 0 {
		return
	}

	l.holderOf = onlyHolders(l.pkg.TypesPkg, structs)

	accessors := l.collectFieldAccessors(fieldByVar)
	l.scanFieldUses(fieldByVar, accessors)
	l.reportFieldLeaks(structs)
}

func (l fieldLeakCheck) collectGuardedStructs() ([]*guardedStruct, map[*types.Var]*guardedField) {
	var structs []*guardedStruct

	fieldByVar := make(map[*types.Var]*guardedField)

	for _, file := range l.pkg.ProductionFiles {
		if ast.IsGenerated(file) {
			continue
		}

		for spec := range typeSpecs(file) {
			if entry := l.buildGuardedStruct(spec, fieldByVar); entry != nil {
				structs = append(structs, entry)
			}
		}
	}

	return structs, fieldByVar
}

func (l fieldLeakCheck) buildGuardedStruct(
	spec *ast.TypeSpec,
	fieldByVar map[*types.Var]*guardedField,
) *guardedStruct {
	obj, ok := l.pkg.TypesInfo.Defs[spec.Name].(*types.TypeName)
	if !ok || obj.IsAlias() {
		return nil
	}

	st, ok := obj.Type().Underlying().(*types.Struct)
	if !ok {
		return nil
	}

	entry := &guardedStruct{owner: obj}

	for field := range st.Fields() {
		if field.Name() == "_" {
			continue
		}

		tracked := &guardedField{owner: entry, field: field.Origin()}
		entry.fields = append(entry.fields, tracked)
		fieldByVar[tracked.field] = tracked
	}

	if len(entry.fields) == 0 {
		return nil
	}

	return entry
}

func (l fieldLeakCheck) collectFieldAccessors(
	fieldByVar map[*types.Var]*guardedField,
) map[*types.Func]fieldAccessor {
	accessors := make(map[*types.Func]fieldAccessor)

	l.forEachHandwrittenProductionFunc(func(fn *ast.FuncDecl) {
		if fn.Recv == nil || fn.Body == nil || len(fn.Body.List) != 1 {
			return
		}

		obj, ok := funcDeclObject(l.pkg.TypesInfo, fn)
		if !ok {
			return
		}

		owner := methodOwnerTypeName(l.pkg.TypesPkg, obj.Signature())
		receiver := funcReceiverObject(l.pkg.TypesInfo, fn.Recv)

		if owner == nil || receiver == nil {
			return
		}

		if acc, ok := l.matchGetterAccessor(fn, obj, owner, receiver, fieldByVar); ok {
			accessors[obj.Origin()] = acc
			return
		}

		if acc, ok := l.matchSetterAccessor(fn, obj, owner, receiver, fieldByVar); ok {
			accessors[obj.Origin()] = acc
		}
	})

	return accessors
}

func (l fieldLeakCheck) matchGetterAccessor(
	fn *ast.FuncDecl,
	obj *types.Func,
	owner *types.TypeName,
	receiver *types.Var,
	fieldByVar map[*types.Var]*guardedField,
) (fieldAccessor, bool) {
	sig := obj.Signature()
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return fieldAccessor{}, false
	}

	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return fieldAccessor{}, false
	}

	expr := ast.Unparen(ret.Results[0])
	if unary, ok := expr.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		expr = ast.Unparen(unary.X)
	}

	tracked := l.directReceiverField(expr, receiver, owner, fieldByVar)
	if tracked == nil {
		return fieldAccessor{}, false
	}

	return fieldAccessor{owner: owner, field: tracked, name: fn.Name.Name}, true
}

func (l fieldLeakCheck) matchSetterAccessor(
	fn *ast.FuncDecl,
	obj *types.Func,
	owner *types.TypeName,
	receiver *types.Var,
	fieldByVar map[*types.Var]*guardedField,
) (fieldAccessor, bool) {
	sig := obj.Signature()
	if sig.Params().Len() != 1 || sig.Results().Len() != 0 {
		return fieldAccessor{}, false
	}

	assign, ok := fn.Body.List[0].(*ast.AssignStmt)
	if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return fieldAccessor{}, false
	}

	tracked := l.directReceiverField(assign.Lhs[0], receiver, owner, fieldByVar)
	if tracked == nil || !identRefersToObject(l.pkg.TypesInfo, assign.Rhs[0], sig.Params().At(0)) {
		return fieldAccessor{}, false
	}

	return fieldAccessor{owner: owner, field: tracked, name: fn.Name.Name, setter: true}, true
}

func (l fieldLeakCheck) directReceiverField(
	expr ast.Expr,
	receiver *types.Var,
	owner *types.TypeName,
	fieldByVar map[*types.Var]*guardedField,
) *guardedField {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok || !identRefersToObject(l.pkg.TypesInfo, sel.X, receiver) {
		return nil
	}

	tracked := l.selectedField(sel, fieldByVar)
	if tracked == nil || tracked.owner.owner != owner {
		return nil
	}

	return tracked
}

func (l fieldLeakCheck) selectedField(
	sel *ast.SelectorExpr,
	fieldByVar map[*types.Var]*guardedField,
) *guardedField {
	selection := l.pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.FieldVal {
		return nil
	}

	fieldVar, ok := selection.Obj().(*types.Var)
	if !ok {
		return nil
	}

	return fieldByVar[fieldVar.Origin()]
}

func (l fieldLeakCheck) scanFieldUses(
	fieldByVar map[*types.Var]*guardedField,
	accessors map[*types.Func]fieldAccessor,
) {
	for _, file := range l.pkg.ProductionFiles {
		if ast.IsGenerated(file) {
			continue
		}

		for _, decl := range file.Decls {
			l.scanDeclFieldUses(decl, fieldByVar, accessors)
		}
	}
}

type fieldCallerContext struct {
	owner *types.TypeName
	// takes are the types the function, and each func literal around the
	// use, take a pointer to first, which makes them methods of those types
	// in all but name.
	takes       []*types.TypeName
	built       []*types.TypeName
	freshLocals map[*types.Var]token.Pos
	name        string
	isAccessor  bool
}

func (l fieldLeakCheck) callerContext(
	decl ast.Decl,
	accessors map[*types.Func]fieldAccessor,
) fieldCallerContext {
	ctx := fieldCallerContext{name: "package init"}

	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return ctx
	}

	ctx.name = fn.Name.Name
	if fn.Body != nil {
		ctx.freshLocals = collectFreshLocalStructs(fn.Body, l.pkg.TypesInfo, l.pkg.TypesPkg)
	}

	obj, ok := funcDeclObject(l.pkg.TypesInfo, fn)
	if !ok {
		return ctx
	}

	ctx.owner = methodOwnerTypeName(l.pkg.TypesPkg, obj.Signature())
	if takes := pointerParamOwner(l.pkg.TypesPkg, obj.Signature()); takes != nil {
		ctx.takes = []*types.TypeName{takes}
	}

	ctx.built = l.builtTypes(fn, obj.Signature())
	_, ctx.isAccessor = accessors[obj.Origin()]

	if ctx.owner != nil {
		ctx.name = ctx.owner.Name() + "." + fn.Name.Name
	}

	return ctx
}

// builtTypes returns the package types a function builds: those it returns,
// in any result position, as a value copy or after allocating one, without
// taking a pointer to them. Constructors, factory methods, and transforms of
// a value copy build; a method that returns a stored pointer does not.
func (l fieldLeakCheck) builtTypes(fn *ast.FuncDecl, sig *types.Signature) []*types.TypeName {
	taken := make(map[*types.TypeName]bool)

	for param := range sig.Params().Variables() {
		if isPointer(param.Type()) {
			taken[namedPackageType(l.pkg.TypesPkg, param.Type())] = true
		}
	}

	if recv := sig.Recv(); recv != nil {
		taken[namedPackageType(l.pkg.TypesPkg, recv.Type())] = true
	}

	allocated := make(map[*types.TypeName]bool)

	if fn.Body != nil {
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			expr, ok := node.(ast.Expr)
			if ok && isFreshStructExpr(expr, l.pkg.TypesInfo, l.pkg.TypesPkg) {
				allocated[namedPackageType(l.pkg.TypesPkg, l.pkg.TypesInfo.TypeOf(expr))] = true
			}

			return true
		})
	}

	var built []*types.TypeName

	for result := range sig.Results().Variables() {
		typ := namedPackageType(l.pkg.TypesPkg, result.Type())
		if typ != nil && !taken[typ] && (!isPointer(result.Type()) || allocated[typ]) {
			taken[typ] = true
			built = append(built, typ)
		}
	}

	return built
}

// collectFreshLocalStructs maps each local variable initialized from a fresh
// package struct allocation (T{}, &T{}, new(T), or zero-value var v T) to the
// earliest source position where it is called, returned, stored, or captured.
// Field accesses before that position are struct initialization, not leaks.
func collectFreshLocalStructs(
	body *ast.BlockStmt,
	info *types.Info,
	pkg *types.Package,
) map[*types.Var]token.Pos {
	fresh := make(map[*types.Var]token.Pos)

	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.AssignStmt:
			recordFreshAssigns(node, info, pkg, fresh)
		case *ast.ValueSpec:
			recordFreshValueSpecs(node, info, pkg, fresh)
		}

		return true
	})

	if len(fresh) == 0 {
		return nil
	}

	recordFreshFirstEscapes(body, info, fresh)

	return fresh
}

func recordFreshAssigns(
	stmt *ast.AssignStmt,
	info *types.Info,
	pkg *types.Package,
	fresh map[*types.Var]token.Pos,
) {
	if stmt.Tok != token.DEFINE || len(stmt.Lhs) != len(stmt.Rhs) {
		return
	}

	for idx, lhs := range stmt.Lhs {
		ident, ok := lhs.(*ast.Ident)
		if !ok {
			continue
		}

		v, ok := info.Defs[ident].(*types.Var)
		if ok && isFreshStructExpr(stmt.Rhs[idx], info, pkg) {
			fresh[v] = token.NoPos
		}
	}
}

func recordFreshValueSpecs(
	spec *ast.ValueSpec,
	info *types.Info,
	pkg *types.Package,
	fresh map[*types.Var]token.Pos,
) {
	for idx, name := range spec.Names {
		v, ok := info.Defs[name].(*types.Var)
		if !ok {
			continue
		}

		if len(spec.Values) == 0 {
			if namedPackageType(pkg, v.Type()) != nil {
				fresh[v] = token.NoPos
			}

			continue
		}

		if idx < len(spec.Values) && isFreshStructExpr(spec.Values[idx], info, pkg) {
			fresh[v] = token.NoPos
		}
	}
}

func isFreshStructExpr(expr ast.Expr, info *types.Info, pkg *types.Package) bool {
	expr = ast.Unparen(expr)
	if unary, ok := expr.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		expr = ast.Unparen(unary.X)
	}

	switch expr := expr.(type) {
	case *ast.CompositeLit:
		return namedPackageType(pkg, info.TypeOf(expr)) != nil
	case *ast.CallExpr:
		return isBuiltinCall(info, expr, "new") && namedPackageType(pkg, info.TypeOf(expr)) != nil
	default:
		return false
	}
}

func recordFreshFirstEscapes(
	body *ast.BlockStmt,
	info *types.Info,
	fresh map[*types.Var]token.Pos,
) {
	ast.PreorderStack(body, nil, func(node ast.Node, stack []ast.Node) bool {
		ident, v := astutil.UsedVar(info, node)
		if v == nil {
			return true
		}

		prev, tracked := fresh[v]
		if !tracked || isDirectFieldSelectionBase(ident, stack, info) {
			return true
		}

		if prev == token.NoPos || ident.Pos() < prev {
			fresh[v] = ident.Pos()
		}

		return true
	})
}

func isDirectFieldSelectionBase(ident *ast.Ident, stack []ast.Node, info *types.Info) bool {
	if len(stack) == 0 {
		return false
	}

	sel, ok := stack[len(stack)-1].(*ast.SelectorExpr)
	if !ok || sel.X != ident {
		return false
	}

	selection := info.Selections[sel]

	return selection != nil && selection.Kind() == types.FieldVal
}

// isLocalStructInit reports a field use on a local value copy of a struct, or
// on a fresh local struct before it first escapes.
func (l fieldLeakCheck) isLocalStructInit(sel *ast.SelectorExpr, ctx fieldCallerContext) bool {
	_, v := astutil.UsedVar(l.pkg.TypesInfo, sel.X)
	if v == nil {
		return false
	}

	if _, isValue := types.Unalias(v.Type()).(*types.Named); isValue &&
		v.Parent() != nil && v.Parent() != l.pkg.TypesPkg.Scope() {
		return true
	}

	firstEscape, tracked := ctx.freshLocals[v]
	if !tracked {
		return false
	}

	return firstEscape == token.NoPos || sel.Pos() < firstEscape
}

func (l fieldLeakCheck) scanDeclFieldUses(
	decl ast.Decl,
	fieldByVar map[*types.Var]*guardedField,
	accessors map[*types.Func]fieldAccessor,
) {
	ctx := l.callerContext(decl, accessors)

	ast.PreorderStack(decl, nil, func(node ast.Node, stack []ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			l.recordSelectorFieldUse(node, stack, l.literalContext(ctx, stack), fieldByVar)
		case *ast.CallExpr:
			l.recordAccessorFieldUse(node, stack, l.literalContext(ctx, stack), accessors)
		}

		return true
	})
}

func (l fieldLeakCheck) literalContext(
	ctx fieldCallerContext,
	stack []ast.Node,
) fieldCallerContext {
	for _, node := range stack {
		lit, ok := node.(*ast.FuncLit)
		if !ok {
			continue
		}

		sig, ok := l.pkg.TypesInfo.TypeOf(lit).(*types.Signature)
		if !ok {
			continue
		}

		if takes := pointerParamOwner(l.pkg.TypesPkg, sig); takes != nil {
			ctx.takes = append(slices.Clip(ctx.takes), takes)
		}
	}

	return ctx
}

func (l fieldLeakCheck) recordSelectorFieldUse(
	sel *ast.SelectorExpr,
	stack []ast.Node,
	ctx fieldCallerContext,
	fieldByVar map[*types.Var]*guardedField,
) {
	tracked := l.selectedField(sel, fieldByVar)
	if tracked == nil {
		return
	}

	owner := tracked.owner.owner
	work := l.fieldWork(sel, stack)
	construction := l.builds(ctx, owner) || l.isLocalStructInit(sel, ctx)

	if work == writeWork && !construction {
		tracked.changed = true
	}

	if construction || l.isFieldInsider(ctx, owner) {
		if ctx.owner == owner && !ctx.isAccessor {
			tracked.owner.working = true
		}

		return
	}

	tracked.useOutside(fieldLeakSite{pos: sel.Sel.Pos(), caller: ctx.name}, work)
}

func (field *guardedField) useOutside(site fieldLeakSite, work fieldWork) {
	field.seenOutside = true

	if !field.field.Exported() && work != noWork {
		site.read = work == readWork
		field.leaks = append(field.leaks, site)
	}
}

func (l fieldLeakCheck) recordAccessorFieldUse(
	call *ast.CallExpr,
	stack []ast.Node,
	ctx fieldCallerContext,
	accessors map[*types.Func]fieldAccessor,
) {
	callee, _, ok := calledFunc(l.pkg.TypesInfo, call)
	if !ok {
		return
	}

	acc, ok := accessors[callee.Origin()]
	if !ok || l.builds(ctx, acc.owner) || l.isFieldInsider(ctx, acc.owner) {
		return
	}

	work := l.fieldWork(call, stack)
	if acc.setter {
		work = writeWork
	}

	acc.field.useOutside(fieldLeakSite{pos: call.Pos(), caller: ctx.name, through: acc.name}, work)
}

func (l fieldLeakCheck) builds(ctx fieldCallerContext, owner *types.TypeName) bool {
	holder := l.holderOf[owner]

	return slices.ContainsFunc(ctx.built, func(built *types.TypeName) bool {
		return built == owner || built == holder
	})
}

// isFieldInsider reports whether the function is a method, in name or by its
// first pointer parameter, of owner, of the one type that holds owner, of a
// type that embeds *owner, or of a type in owner's tangle.
func (l fieldLeakCheck) isFieldInsider(ctx fieldCallerContext, owner *types.TypeName) bool {
	tangle := l.tangleOf[owner]

	for _, member := range append([]*types.TypeName{ctx.owner}, ctx.takes...) {
		if member != nil && (member == owner || member == l.holderOf[owner] ||
			embedsPointerTo(member, owner) || tangle != 0 && l.tangleOf[member] == tangle) {
			return true
		}
	}

	return false
}

// onlyHolders maps each struct to the one package type that holds it, by
// value or as the elements of a slice, array or map field. A pointer field
// shares the struct with others, so it does not hold it.
func onlyHolders(pkg *types.Package, structs []*guardedStruct) map[*types.TypeName]*types.TypeName {
	holders := make(map[*types.TypeName][]*types.TypeName)

	for _, entry := range structs {
		for _, field := range entry.fields {
			typ := types.Unalias(field.field.Type())

			switch container := typ.(type) {
			case *types.Pointer:
				continue
			case *types.Slice:
				typ = container.Elem()
			case *types.Array:
				typ = container.Elem()
			case *types.Map:
				typ = container.Elem()
			}

			held := namedPackageType(pkg, typ)
			if held != nil && held != entry.owner && !slices.Contains(holders[held], entry.owner) {
				holders[held] = append(holders[held], entry.owner)
			}
		}
	}

	only := make(map[*types.TypeName]*types.TypeName)

	for held, list := range holders {
		if len(list) == 1 {
			only[held] = list[0]
		}
	}

	return only
}

func embedsPointerTo(embedder, owner *types.TypeName) bool {
	st, ok := embedder.Type().Underlying().(*types.Struct)
	if !ok {
		return false
	}

	for field := range st.Fields() {
		if ptr, isPtr := types.Unalias(field.Type()).(*types.Pointer); isPtr && field.Anonymous() &&
			namedPackageType(owner.Pkg(), ptr) == owner {
			return true
		}
	}

	return false
}

func (l fieldLeakCheck) fieldWork(expr ast.Expr, stack []ast.Node) fieldWork {
	if exprIsMutated(expr, stack, l.pkg.TypesInfo) {
		return writeWork
	}

	child, parentIdx := astutil.UnwrapParentParens(expr, stack)
	if parentIdx < 0 {
		return noWork
	}

	switch parent := stack[parentIdx].(type) {
	case *ast.SelectorExpr:
		if parent.X == child {
			return l.selectorWork(parent, stack[:parentIdx])
		}
	case *ast.StarExpr:
		if parent.X == child {
			return l.fieldWork(parent, stack[:parentIdx])
		}
	default:
		if parentIndexesChild(parent, child) {
			return readWork
		}
	}

	return noWork
}

// selectorWork reports what a method call or sub-field access does with a
// field. Value-receiver methods (such as time.Time.Before) read a copy, and
// exported methods of another package's type behind a pointer work on that
// type's state. Exported sub-fields (such as shared context pointers like
// l.pkg.TypesInfo or q.info.Uses[id]) count only when they are changed.
func (l fieldLeakCheck) selectorWork(sel *ast.SelectorExpr, stack []ast.Node) fieldWork {
	selection := l.pkg.TypesInfo.Selections[sel]
	if selection == nil {
		return noWork
	}

	// Through a pointer, a method or a write to a sub-field changes the
	// struct pointed to, not this field.
	if selection.Kind() == types.MethodVal {
		switch {
		case valueMethodReadsCopy(selection) || l.foreignPointerMethod(selection):
			return noWork
		case isPointer(selection.Recv()):
			return readWork
		default:
			return writeWork
		}
	}

	work := l.fieldWork(sel, stack)
	if isPointer(selection.Recv()) {
		work = min(work, readWork)
	}

	subField, ok := selection.Obj().(*types.Var)
	if !ok || !subField.Exported() {
		return max(work, readWork)
	}

	if work == writeWork {
		return writeWork
	}

	return noWork
}

func (l fieldLeakCheck) foreignPointerMethod(selection *types.Selection) bool {
	method := selection.Obj()

	return isPointer(selection.Recv()) && method.Exported() && method.Pkg() != l.pkg.TypesPkg
}

// valueMethodReadsCopy reports whether a method gets a copy of a plain value,
// so calling it cannot change the field. Maps, slices, channels, pointers and
// interfaces share state with the copy, so their methods still count.
func valueMethodReadsCopy(selection *types.Selection) bool {
	method, ok := selection.Obj().(*types.Func)
	if !ok {
		return false
	}

	recv := method.Signature().Recv()
	if recv == nil {
		return false
	}

	switch recv.Type().Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Slice, *types.Chan, *types.Interface:
		return false
	default:
		return true
	}
}

func exprIsMutated(expr ast.Expr, stack []ast.Node, info *types.Info) bool {
	child, parentIdx := astutil.UnwrapParentParens(expr, stack)
	if parentIdx < 0 {
		return false
	}

	parent := stack[parentIdx]
	if parentMutatesChild(parent, child, info) {
		return true
	}

	switch parent := parent.(type) {
	case *ast.IndexExpr:
		return parent.X == child && exprIsMutated(parent, stack[:parentIdx], info)
	case *ast.StarExpr:
		return parent.X == child && exprIsMutated(parent, stack[:parentIdx], info)
	case *ast.SelectorExpr:
		return parent.X == child && !isPointer(info.TypeOf(child)) &&
			exprIsMutated(parent, stack[:parentIdx], info)
	default:
		return false
	}
}

func isPointer(typ types.Type) bool {
	_, ok := types.Unalias(typ).(*types.Pointer)

	return ok
}

func parentMutatesChild(parent ast.Node, child ast.Expr, info *types.Info) bool {
	switch parent := parent.(type) {
	case *ast.AssignStmt:
		return slices.Contains(parent.Lhs, child)
	case *ast.IncDecStmt:
		return parent.X == child
	case *ast.UnaryExpr:
		return parent.X == child && (parent.Op == token.AND || parent.Op == token.ARROW)
	case *ast.SendStmt:
		return parent.Chan == child
	case *ast.CallExpr:
		return mutatingBuiltinArg(info, parent, child)
	default:
		return false
	}
}

func parentIndexesChild(parent ast.Node, child ast.Expr) bool {
	switch parent := parent.(type) {
	case *ast.IndexExpr:
		return parent.X == child
	case *ast.IndexListExpr:
		return parent.X == child
	case *ast.SliceExpr:
		return parent.X == child
	case *ast.RangeStmt:
		return parent.X == child
	default:
		return false
	}
}

func mutatingBuiltinArg(info *types.Info, call *ast.CallExpr, arg ast.Expr) bool {
	ident, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}

	if _, ok := info.ObjectOf(ident).(*types.Builtin); !ok || len(call.Args) == 0 {
		return false
	}

	switch ident.Name {
	case "append", "delete", "clear", "close", "copy":
		return call.Args[0] == arg
	default:
		return false
	}
}

func (l fieldLeakCheck) reportFieldLeaks(structs []*guardedStruct) {
	for _, entry := range structs {
		if entry.working && structKeepsPrivateField(entry) {
			l.reportStructLeaks(entry)
		}
	}
}

// reportStructLeaks reports all outside work on entry's fields as one finding,
// because one leaky struct is one design problem however many fields and
// functions it touches. A field worked on by one outside function only is
// skipped: a method would move that code, not remove a repeat.
// Reads that reach into a field count only when the field changes after
// construction.
func (l fieldLeakCheck) reportStructLeaks(entry *guardedStruct) {
	var (
		first     token.Pos
		fields    []string
		functions []string
		places    = make(map[string]struct{})
	)

	for _, field := range entry.fields {
		leaks := slices.DeleteFunc(slices.Clone(field.leaks), func(site fieldLeakSite) bool {
			return site.read && !field.changed
		})
		if !leaksFromSeveralFunctions(leaks) {
			continue
		}

		for _, site := range leaks {
			if first == token.NoPos || site.pos < first {
				first = site.pos
			}

			places[l.positionText(site.pos)] = struct{}{}

			label := field.field.Name()
			if site.through != "" {
				label += " via " + site.through
			}

			if !slices.Contains(fields, label) {
				fields = append(fields, label)
			}

			if !slices.Contains(functions, site.caller) {
				functions = append(functions, site.caller)
			}
		}
	}

	if len(places) == 0 {
		return
	}

	placeWord := "places"
	if len(places) == 1 {
		placeWord = "place"
	}

	l.report(
		first,
		"field_leak",
		fmt.Sprintf(
			"fields of %s are worked on outside it in %d %s (fields: %s; functions: %s)",
			entry.owner.Name(),
			len(places),
			placeWord,
			formatListedNames(fields, fieldLeakExampleLimit),
			formatListedNames(functions, fieldLeakExampleLimit),
		),
	)
}

func leaksFromSeveralFunctions(leaks []fieldLeakSite) bool {
	return slices.ContainsFunc(leaks, func(site fieldLeakSite) bool {
		return site.caller != leaks[0].caller
	})
}

// structKeepsPrivateField reports whether entry keeps at least one unexported
// non-embedded field completely internal. Exported fields are public data, and
// anonymous embedded structs promote their fields rather than hiding state.
func structKeepsPrivateField(entry *guardedStruct) bool {
	return slices.ContainsFunc(entry.fields, func(field *guardedField) bool {
		return !field.field.Exported() && !field.field.Anonymous() && !field.seenOutside
	})
}
