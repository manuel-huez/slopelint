package deadcode

import (
	"go/ast"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

// The concrete testing methods format their arguments. Printing a slice
// in a failure message does not give the formatter a decoder's write access.
// Keep ordinary calls through testing.TB conservative: a custom method can
// change the arguments. We still visit calls inside the arguments.
func testingLogCall(info *types.Info, call *ast.CallExpr) bool {
	return observe.FormatsDiagnostic(calledFunc(info, call))
}

// fmtConcreteFlow tracks the concrete types that reach fmt calls, so String
// methods of those types stay live.
type fmtConcreteFlow struct {
	iface     ifaceUses
	decls     *funcDeclIndex
	params    fmtParamFlow
	summaries *fmtVarSummaries
}

// fmtVarSummaries holds the concrete types each package-level var may hold.
// built marks the summaries as computed; live limits which functions add to
// them, and is nil before the first liveness pass.
type fmtVarSummaries struct {
	vars  map[string]fmtStringerTypes
	built bool
	live  map[string]struct{}
}

// Each function reads the same initialized package state and records
// only its writes. The maps own their entries. Type slices are immutable.
type fmtStringerConcreteState struct {
	globals map[string]fmtStringerTypes
	initial map[fmtStringerVarRef]fmtStringerTypes
	writes  map[fmtStringerVarRef]fmtStringerTypes
}

func (flow fmtConcreteFlow) newConcreteState(
	initial map[fmtStringerVarRef]fmtStringerTypes,
) fmtStringerConcreteState {
	return fmtStringerConcreteState{
		globals: flow.summaries.vars,
		initial: initial,
		writes:  make(map[fmtStringerVarRef]fmtStringerTypes),
	}
}

func (s fmtStringerConcreteState) get(ref fmtStringerVarRef) fmtStringerTypes {
	if v, ok := s.writes[ref]; ok {
		return v
	}

	v := s.initial[ref]
	if obj := ref.packageLevelVar(); obj != nil {
		if global, ok := s.globals[deadCodeObjectKey(obj)]; ok {
			return v.merge(global)
		}
	}

	return v
}

func (s fmtStringerConcreteState) clone() fmtStringerConcreteState {
	s.writes = maps.Clone(s.writes)
	return s
}

type fmtStringerTypes struct {
	values, slices []types.Type
	unknown        bool
}

func (v fmtStringerTypes) empty() bool {
	return !v.unknown && len(v.values) == 0 && len(v.slices) == 0
}

// A variable may hold a scalar on one path and a slice on another.
// fmt also formats slice elements when the slice is passed as one value.
func (v fmtStringerTypes) formatted() []types.Type {
	if len(v.values) == 0 {
		return v.slices
	}

	if len(v.slices) == 0 {
		return v.values
	}

	return slices.Concat(v.values, v.slices)
}

func (a fmtStringerTypes) equal(b fmtStringerTypes) bool {
	return a.unknown == b.unknown && slices.EqualFunc(a.values, b.values, types.Identical) &&
		slices.EqualFunc(a.slices, b.slices, types.Identical)
}

func (a fmtStringerTypes) merge(b fmtStringerTypes) fmtStringerTypes {
	if a.unknown || b.unknown {
		return fmtStringerTypes{unknown: true}
	}

	if a.empty() {
		return b
	}

	if b.empty() || a.equal(b) {
		return a
	}

	return fmtStringerTypes{
		values: dedupeFmtStringerConcreteTypes(slices.Concat(a.values, b.values)),
		slices: dedupeFmtStringerConcreteTypes(slices.Concat(a.slices, b.slices)),
	}
}

func (flow fmtConcreteFlow) fmtStringerFlowUses(
	l *packageLinter,
	node ast.Node,
) map[string]struct{} {
	var stmts []ast.Stmt

	switch node := node.(type) {
	case *ast.FuncDecl:
		if node.Body == nil {
			return nil
		}

		stmts = node.Body.List
	case *ast.FuncLit:
		stmts = node.Body.List
	case *ast.ValueSpec:
		flow.ensureFmtStringerVarSummaries()

		out := make(map[string]struct{})

		state := flow.newConcreteState(nil)
		for _, value := range node.Values {
			flow.collectFmtStringerConcreteExprUses(l, out, state, value)
		}

		return out
	default:
		return nil
	}

	flow.ensureFmtStringerVarSummaries()

	out := make(map[string]struct{})
	flow.collectFmtStringerConcreteBlockUses(l, out, flow.newConcreteState(nil), stmts)

	return out
}

func (flow fmtConcreteFlow) resetFmtStringerVarSummaries(live map[string]struct{}) {
	flow.summaries.live = live
	clear(flow.summaries.vars)
	flow.summaries.built = false
}

func (flow fmtConcreteFlow) ensureFmtStringerVarSummaries() {
	if flow.summaries.built {
		return
	}

	flow.summaries.built = true
	for range flow.fmtStringerSummaryPasses() {
		changed := false

		flow.decls.forEachPackage(func(pkg *Package) {
			if flow.updateFmtStringerPackageVarSummaries(newPackageLinter(pkg)) {
				changed = true
			}
		})

		if !changed {
			return
		}
	}
}

func (flow fmtConcreteFlow) fmtStringerSummaryPasses() int {
	count := 1

	flow.decls.forEachPackage(func(pkg *Package) {
		for _, decl := range pkg.ProductionDecls {
			for _, spec := range valueSpecsForDecl(decl) {
				count += len(spec.Names)
			}
		}
	})

	return count
}

func (flow fmtConcreteFlow) updateFmtStringerPackageVarSummaries(l *packageLinter) bool {
	baseState := flow.newConcreteState(nil)

	for _, decl := range l.pkg.ProductionDecls {
		for _, spec := range valueSpecsForDecl(decl) {
			flow.updateFmtStringerConcreteAssigns(
				l.pkg.TypesInfo,
				baseState,
				identExprs(spec.Names),
				spec.Values,
			)
		}
	}

	for _, fn := range l.pkg.ProductionFuncs {
		if fn == nil || fn.Name == nil || fn.Body == nil {
			continue
		}

		if fn.Name.Name == initFuncName {
			baseState = flow.collectFmtStringerConcreteBlockUses(l, nil, baseState, fn.Body.List)
		}
	}

	changed := false

	for ref, types := range flow.fmtStringerPackageVarSummaryState(l, baseState) {
		obj := ref.packageLevelVar()
		if obj == nil {
			continue
		}

		key := deadCodeObjectKey(obj)
		old := flow.summaries.vars[key]

		next := old.merge(types)
		if !old.equal(next) {
			flow.summaries.vars[key] = next
			changed = true
		}
	}

	return changed
}

func (flow fmtConcreteFlow) fmtStringerPackageVarSummaryState(
	l *packageLinter,
	baseState fmtStringerConcreteState,
) map[fmtStringerVarRef]fmtStringerTypes {
	if flow.summaries.live == nil {
		return baseState.writes
	}

	state := maps.Clone(baseState.writes)

	for _, fn := range l.pkg.ProductionFuncs {
		if !fmtStringerLiveSummaryFunc(l.pkg, fn, flow.summaries.live) {
			continue
		}

		next := flow.collectFmtStringerConcreteBlockUses(
			l,
			nil,
			flow.newConcreteState(baseState.writes),
			fn.Body.List,
		)
		// Local variables can affect assignments inside this function,
		// but cannot contribute to another function's package state.
		for ref, values := range next.writes {
			if ref.packageLevelVar() != nil {
				state[ref] = state[ref].merge(values)
			}
		}
	}

	return state
}

func (ref fmtStringerVarRef) packageLevelVar() *types.Var {
	if ref.obj == nil || ref.obj.IsField() || ref.root != nil || ref.path != "" {
		return nil
	}

	if !isPackageLevelDeadCodeObject(ref.obj) {
		return nil
	}

	return ref.obj
}

func fmtStringerLiveSummaryFunc(
	pkg *Package,
	fn *ast.FuncDecl,
	live map[string]struct{},
) bool {
	if pkg == nil || fn == nil || fn.Name == nil || fn.Body == nil {
		return false
	}

	if fn.Name.Name == initFuncName {
		return false
	}

	obj, _ := pkg.TypesInfo.Defs[fn.Name].(*types.Func)
	if obj == nil {
		return false
	}

	_, ok := live[deadCodeObjectKey(obj)]

	return ok
}

func (flow fmtConcreteFlow) collectFmtStringerConcreteBlockUses(
	l *packageLinter,
	out map[string]struct{},
	state fmtStringerConcreteState,
	stmts []ast.Stmt,
) fmtStringerConcreteState {
	return walkFmtStringerFlowBlock(state, stmts, flow.fmtStringerConcreteFlowOps(l, out))
}

func (flow fmtConcreteFlow) fmtStringerConcreteFlowOps(
	l *packageLinter,
	out map[string]struct{},
) fmtStringerFlowOps[fmtStringerConcreteState] {
	return fmtStringerFlowOps[fmtStringerConcreteState]{
		expr: func(state fmtStringerConcreteState, node ast.Node) {
			flow.collectFmtStringerConcreteExprUses(l, out, state, node)
		},
		assign: func(state fmtStringerConcreteState, left []ast.Expr, right []ast.Expr) {
			flow.updateFmtStringerConcreteAssigns(l.pkg.TypesInfo, state, left, right)
		},
		rangeValue: func(state fmtStringerConcreteState, stmt *ast.RangeStmt) {
			rangeTypes := flow.fmtStringerConcreteSliceTypesForExpr(
				l.pkg.TypesInfo,
				state,
				stmt.X,
			)
			if len(rangeTypes) > 0 {
				setFmtStringerConcreteVarTypes(l.pkg.TypesInfo, state, stmt.Value, rangeTypes)
			}
		},
		empty: func() fmtStringerConcreteState { return fmtStringerConcreteState{} },
		clone: fmtStringerConcreteState.clone,
		merge: mergeFmtStringerConcreteStates,
	}
}

func setFmtStringerConcreteVarTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	expr ast.Expr,
	types []types.Type,
) {
	ref, ok := fmtStringerVarForExpr(info, expr)
	if !ok {
		return
	}

	if !state.get(ref).unknown {
		state.writes[ref] = fmtStringerTypes{values: types}
	}
}

func valueSpecsForDecl(decl ast.Decl) []*ast.ValueSpec {
	gen, _ := decl.(*ast.GenDecl)
	if gen == nil {
		return nil
	}

	out := make([]*ast.ValueSpec, 0, len(gen.Specs))
	for _, spec := range gen.Specs {
		valueSpec, _ := spec.(*ast.ValueSpec)
		if valueSpec != nil {
			out = append(out, valueSpec)
		}
	}

	return out
}

// assignmentRHS pairs a target with its expression and result slot.
// A single call can supply values to several assignment targets.
func assignmentRHS(values []ast.Expr, targetCount, index int) (ast.Expr, int) {
	if len(values) == 1 && targetCount > 1 {
		return values[0], index
	}

	if index >= len(values) {
		return nil, 0
	}

	return values[index], 0
}

func (flow fmtConcreteFlow) updateFmtStringerConcreteAssigns(
	info *types.Info,
	state fmtStringerConcreteState,
	left []ast.Expr,
	right []ast.Expr,
) {
	// Go evaluates all right sides before writing any left side.
	// Save just the pending writes, including repeats of the same target.
	type assignment struct {
		ref   fmtStringerVarRef
		value fmtStringerTypes
	}

	pending := make([]assignment, 0, len(left))
	for i, expr := range left {
		if ref, ok := fmtStringerVarForExpr(info, expr); ok {
			value := flow.assignedTypes(info, state, right, len(left), i)
			pending = append(pending, assignment{ref, value})
		}
	}

	for _, write := range pending {
		// Assigning []any to a named slice gives it the destination's
		// methods. An interface instead keeps the dynamic source type.
		typ := write.ref.obj.Type()
		if _, slice := typ.Underlying().(*types.Slice); slice {
			write.value.values = []types.Type{typ}
		}

		// An empty value still shadows any initialized package value.
		state.writes[write.ref] = write.value
	}
}

func (flow fmtConcreteFlow) assignedTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	right []ast.Expr,
	count, index int,
) fmtStringerTypes {
	rhs, slot := assignmentRHS(right, count, index)
	if rhs == nil {
		return fmtStringerTypes{}
	}

	if tuple, ok := info.TypeOf(rhs).(*types.Tuple); ok {
		if slot >= tuple.Len() {
			return fmtStringerTypes{unknown: true}
		}

		typ := tuple.At(slot).Type()
		if typeIsInterface(typ) || fmtStringerAnySliceType(typ) {
			return fmtStringerTypes{unknown: true}
		}

		return fmtStringerTypes{values: []types.Type{typ}}
	}

	if ref, ok := fmtStringerVarForExpr(info, rhs); ok {
		v := state.get(ref)
		if !v.empty() {
			return v
		}
	} else if typ := reflectedValueType(info, rhs); typ != nil && typeIsInterface(typ) {
		return fmtStringerTypes{unknown: true}
	}

	if elements := flow.fmtStringerConcreteSliceTypesForExpr(info, state, rhs); len(elements) > 0 {
		v := fmtStringerTypes{slices: elements}
		// A named slice can implement String itself. Passing it as a
		// variadic expansion still uses only the element types.
		if typ, ok := types.Unalias(info.TypeOf(rhs)).(*types.Named); ok {
			v.values = []types.Type{typ}
		}

		return v
	}

	return fmtStringerTypes{values: flow.fmtStringerConcreteTypesForExpr(info, state, rhs)}
}

func (flow fmtConcreteFlow) collectFmtStringerConcreteExprUses(
	l *packageLinter,
	out map[string]struct{},
	state fmtStringerConcreteState,
	node ast.Node,
) {
	if out == nil {
		return
	}

	inspectReflectedCalls(node, func(call *ast.CallExpr) {
		flow.addFmtStringerConcreteCallUses(l, out, state, call)
	})
}

func (flow fmtConcreteFlow) addFmtStringerConcreteCallUses(
	l *packageLinter,
	out map[string]struct{},
	state fmtStringerConcreteState,
	call *ast.CallExpr,
) {
	fn := calledFunc(l.pkg.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil {
		return
	}

	if fn.Pkg().Path() != fmtPackagePath {
		flow.addFmtStringerConcreteForwardedCallUses(l, out, state, call, fn)

		return
	}

	forEachFmtStringerArg(l.pkg.TypesInfo, call, fn.Name(), func(arg ast.Expr, ellipsis bool) {
		typesForExpr := flow.fmtStringerConcreteTypesForExpr
		if ellipsis {
			typesForExpr = flow.fmtStringerConcreteSliceTypesForExpr
		}

		for _, typ := range typesForExpr(l.pkg.TypesInfo, state, arg) {
			flow.iface.addStringMethodsForType(l, out, typ)
		}
	})
}

func (flow fmtConcreteFlow) addFmtStringerConcreteForwardedCallUses(
	l *packageLinter,
	out map[string]struct{},
	state fmtStringerConcreteState,
	call *ast.CallExpr,
	fn *types.Func,
) {
	calleePkg := flow.decls.packageForFunc(fn)
	if calleePkg == nil {
		return
	}

	decl := flow.decls.funcDeclForObject(calleePkg, fn)
	if decl == nil {
		return
	}

	uses := flow.params.fmtStringerForwardedParamUses(calleePkg, decl, make(map[string]struct{}))
	for _, use := range uses {
		if use.index >= len(call.Args) {
			continue
		}

		for _, typ := range flow.fmtStringerConcreteForwardedArgTypes(
			l.pkg.TypesInfo,
			state,
			call,
			use,
		) {
			flow.iface.addStringMethodsForType(l, out, typ)
		}
	}
}

func (flow fmtConcreteFlow) fmtStringerConcreteForwardedArgTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	call *ast.CallExpr,
	use fmtStringerParamUse,
) []types.Type {
	if !use.variadic {
		if !use.slice {
			return flow.fmtStringerConcreteTypesForExpr(info, state, call.Args[use.index])
		}

		return flow.fmtStringerConcreteSliceTypesForExpr(info, state, call.Args[use.index])
	}

	if call.Ellipsis.IsValid() && use.index == len(call.Args)-1 {
		return flow.fmtStringerConcreteVariadicSliceTypes(info, state, call.Args[use.index])
	}

	return flow.fmtStringerConcreteVariadicArgTypes(info, state, call, use.index)
}

func (flow fmtConcreteFlow) fmtStringerConcreteVariadicSliceTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	expr ast.Expr,
) []types.Type {
	types := flow.fmtStringerConcreteSliceTypesForExpr(info, state, expr)
	if len(types) > 0 {
		return types
	}

	return flow.fmtStringerConcreteTypesForExpr(info, state, expr)
}

func (flow fmtConcreteFlow) fmtStringerConcreteVariadicArgTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	call *ast.CallExpr,
	startIndex int,
) []types.Type {
	out := make([]types.Type, 0, len(call.Args)-startIndex)
	for index := startIndex; index < len(call.Args); index++ {
		out = append(out, flow.fmtStringerConcreteTypesForExpr(info, state, call.Args[index])...)
	}

	return dedupeFmtStringerConcreteTypes(out)
}

func (flow fmtConcreteFlow) fmtStringerConcreteTypesForExpr(
	info *types.Info,
	state fmtStringerConcreteState,
	expr ast.Expr,
) []types.Type {
	if ref, ok := fmtStringerVarForExpr(info, expr); ok {
		v := state.get(ref)
		if v.unknown {
			v.values = flow.fmtStringerUnknownTypesForType(reflectedValueType(info, expr))
		}

		if values := v.formatted(); len(values) > 0 {
			return values
		}
	}

	typ := reflectedValueType(info, expr)
	if tuple, ok := typ.(*types.Tuple); ok {
		out := make([]types.Type, 0, tuple.Len())
		for variable := range tuple.Variables() {
			item := variable.Type()
			if !typeIsInterface(item) {
				out = append(out, item)
			}
		}

		return out
	}

	if typ == nil || typeIsInterface(typ) {
		return nil
	}

	return []types.Type{typ}
}

func (flow fmtConcreteFlow) fmtStringerUnknownTypesForType(typ types.Type) []types.Type {
	if typ == nil || !typeIsInterface(typ) {
		return nil
	}

	out := make([]types.Type, 0)

	for _, receiver := range flow.iface.receivers {
		if types.AssignableTo(receiver, typ) {
			out = append(out, receiver)
		}
	}

	return out
}

func (flow fmtConcreteFlow) fmtStringerUnknownSliceTypesForType(typ types.Type) []types.Type {
	slice, ok := types.Unalias(typ).Underlying().(*types.Slice)
	if !ok {
		return nil
	}

	return flow.fmtStringerUnknownTypesForType(slice.Elem())
}

func (flow fmtConcreteFlow) fmtStringerConcreteSliceTypesForExpr(
	info *types.Info,
	state fmtStringerConcreteState,
	expr ast.Expr,
) []types.Type {
	ref, ok := fmtStringerVarForExpr(info, expr)
	if !ok {
		return flow.fmtStringerConcreteSliceTypesForNonVarExpr(info, state, expr)
	}

	v := state.get(ref)
	if v.unknown {
		return flow.fmtStringerUnknownSliceTypesForType(reflectedValueType(info, expr))
	}

	return v.slices
}

func (flow fmtConcreteFlow) fmtStringerConcreteSliceTypesForNonVarExpr(
	info *types.Info,
	state fmtStringerConcreteState,
	expr ast.Expr,
) []types.Type {
	switch expr := unparenReflectedExpr(expr).(type) {
	case *ast.CompositeLit:
		return flow.fmtStringerConcreteCompositeTypes(info, state, expr)
	case *ast.CallExpr:
		return flow.fmtStringerConcreteAppendTypes(info, state, expr)
	default:
		return nil
	}
}

func (flow fmtConcreteFlow) fmtStringerConcreteCompositeTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	lit *ast.CompositeLit,
) []types.Type {
	if !fmtStringerAnySliceType(info.TypeOf(lit)) {
		return nil
	}

	out := make([]types.Type, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		out = append(
			out,
			flow.fmtStringerConcreteTypesForExpr(info, state, flowElementValue(elt))...,
		)
	}

	return dedupeFmtStringerConcreteTypes(out)
}

func (flow fmtConcreteFlow) fmtStringerConcreteAppendTypes(
	info *types.Info,
	state fmtStringerConcreteState,
	call *ast.CallExpr,
) []types.Type {
	if !fmtStringerAppendCall(info, call) {
		return nil
	}

	return fmtStringerAppendArgValues(
		call,
		func(expr ast.Expr) ([]types.Type, bool) {
			return flow.fmtStringerConcreteSliceTypesForExpr(info, state, expr), true
		},
		func(expr ast.Expr) ([]types.Type, bool) {
			return flow.fmtStringerConcreteTypesForExpr(info, state, expr), true
		},
		dedupeFmtStringerConcreteTypes,
	)
}

// Merge only the names written in either branch. If a branch did not
// write a name, its original package value still reaches the join.
func mergeFmtStringerConcreteStates(
	first, second fmtStringerConcreteState,
) fmtStringerConcreteState {
	if first.writes == nil {
		return second
	}

	for ref, v := range first.writes {
		first.writes[ref] = v.merge(second.get(ref))
	}

	for ref, v := range second.writes {
		if _, ok := first.writes[ref]; !ok {
			first.writes[ref] = first.get(ref).merge(v)
		}
	}

	return first
}

func dedupeFmtStringerConcreteTypes(values []types.Type) []types.Type {
	if len(values) < fmtStringerDedupeMinLen {
		return values
	}

	return dedupeTypes(values)
}

// dedupeTypes drops nil types and types that print the same as an earlier
// one.
func dedupeTypes(values []types.Type) []types.Type {
	seen := make(map[string]struct{}, len(values))

	out := make([]types.Type, 0, len(values))
	for _, value := range values {
		if value == nil {
			continue
		}

		key := deadCodeTypeString(value)
		if _, ok := seen[key]; ok {
			continue
		}

		seen[key] = struct{}{}

		out = append(out, value)
	}

	return out
}
