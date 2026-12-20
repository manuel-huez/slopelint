package smells

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

type behaviorSummary struct {
	digest  string
	effects behaviorEffects
}

// Tarjan emits callees before their callers. Both the memory and the
// operation summaries use the same graph and recursive components.
func (a *behaviorSSAAnalysis) summarizeFunctions(
	functions []*ssa.Function,
	edges map[*ssa.Function][]*ssa.Function,
) {
	memory := behaviorMemoryBuilder{
		aliases:   a.aliases,
		summaries: make(map[*ssa.Function]behaviorMemory, len(functions)),
	}

	a.summaries = make(map[*ssa.Function]behaviorSummary, len(functions))
	for _, component := range behaviorStrongComponents(functions, edges) {
		fn := component[0]
		recursive := len(component) > 1 || slices.Contains(edges[fn], fn)
		memory.summarize(component, recursive)

		if recursive {
			behaviorSummarizeRecursiveComponent(component, a.summaries, a.aliases)
			continue
		}

		encoded := newBehaviorSSAEncoder(fn, a.summaries, a.aliases).encode()
		if encoded.ok {
			a.summaries[fn] = behaviorSummary{
				digest:  behaviorKeyDigest(encoded.text),
				effects: encoded.effects,
			}
		}
	}

	for key, target := range a.objectTargets {
		if summary, ok := a.summaries[target]; ok {
			a.objectSummary[key] = summary
		}

		a.objectMemory[key] = memory.summaries[target]
	}
}

func behaviorStrongComponents(
	functions []*ssa.Function,
	edges map[*ssa.Function][]*ssa.Function,
) [][]*ssa.Function {
	state := behaviorTarjanState{
		edges:   edges,
		indexes: make(map[*ssa.Function]int, len(functions)),
		low:     make(map[*ssa.Function]int, len(functions)),
		onStack: make(map[*ssa.Function]bool, len(functions)),
	}
	for _, fn := range functions {
		if _, visited := state.indexes[fn]; !visited {
			state.visit(fn)
		}
	}

	return state.components
}

type behaviorTarjanState struct {
	edges      map[*ssa.Function][]*ssa.Function
	nextIndex  int
	indexes    map[*ssa.Function]int
	low        map[*ssa.Function]int
	stack      []*ssa.Function
	onStack    map[*ssa.Function]bool
	components [][]*ssa.Function
}

func (s *behaviorTarjanState) visit(fn *ssa.Function) {
	s.nextIndex++
	s.indexes[fn] = s.nextIndex
	s.low[fn] = s.nextIndex
	s.stack = append(s.stack, fn)
	s.onStack[fn] = true

	for _, callee := range s.edges[fn] {
		if _, visited := s.indexes[callee]; !visited {
			s.visit(callee)
			s.low[fn] = min(s.low[fn], s.low[callee])
		} else if s.onStack[callee] {
			s.low[fn] = min(s.low[fn], s.indexes[callee])
		}
	}

	if s.low[fn] != s.indexes[fn] {
		return
	}

	component := make([]*ssa.Function, 0, 1)

	for {
		last := len(s.stack) - 1
		member := s.stack[last]
		s.stack = s.stack[:last]
		s.onStack[member] = false

		component = append(component, member)
		if member == fn {
			break
		}
	}

	s.components = append(s.components, component)
}

func behaviorSummarizeRecursiveComponent(
	component []*ssa.Function,
	summaries map[*ssa.Function]behaviorSummary,
	aliases map[*ssa.Function]*ssa.Function,
) {
	keys := make(map[*ssa.Function]string, len(component))
	for _, fn := range component {
		keys[fn] = behaviorFunctionTypes(fn).signatureKey(fn.Signature)
	}

	// Each round can only split a class or add an effect. All recursive
	// calls in a round refer to the previous partition. The other
	// components are final and need no copy.
	classes, count := behaviorClasses(component, keys)

	effects := make(map[*ssa.Function]behaviorEffects, len(component))
	for {
		for _, fn := range component {
			summaries[fn] = behaviorSummary{
				digest:  "recursive:" + classes[fn],
				effects: effects[fn],
			}
		}

		changed := false

		for _, fn := range component {
			encoded := newBehaviorSSAEncoder(fn, summaries, aliases).encode()
			if !encoded.ok {
				for _, member := range component {
					delete(summaries, member)
				}

				return
			}

			keys[fn] = classes[fn] + ":" + behaviorKeyDigest(encoded.text)
			if encoded.effects != effects[fn] {
				effects[fn] = encoded.effects
				changed = true
			}
		}

		next, n := behaviorClasses(component, keys)
		if n == count && !changed {
			break
		}

		classes, count = next, n
	}

	// Class numbers have meaning only within this cycle. Include every
	// definition, even when comparing a caller of a single member.
	definitions := slices.Sorted(maps.Values(keys))

	cycle := behaviorKeyDigest(strings.Join(slices.Compact(definitions), ","))
	for _, fn := range component {
		summaries[fn] = behaviorSummary{digest: cycle + ":" + classes[fn], effects: effects[fn]}
	}
}

func behaviorClasses(
	functions []*ssa.Function,
	keys map[*ssa.Function]string,
) (map[*ssa.Function]string, int) {
	unique := make(map[string]struct{}, len(functions))
	for _, fn := range functions {
		unique[keys[fn]] = struct{}{}
	}

	sorted := slices.Sorted(maps.Keys(unique))

	classByKey := make(map[string]string, len(sorted))
	for idx, key := range sorted {
		classByKey[key] = "c" + strconv.Itoa(idx)
	}

	classes := make(map[*ssa.Function]string, len(functions))
	for _, fn := range functions {
		classes[fn] = classByKey[keys[fn]]
	}

	return classes, len(sorted)
}

func behaviorKeyDigest(key string) string {
	digest := sha256.Sum256([]byte(key))

	return hex.EncodeToString(digest[:])
}

// behaviorMemory is the shared memory a function or statement may read and
// write. Keys name struct fields by owner type, so two values of one type
// share a key, and package variables; anyRead and anyWrite cover memory
// reached through parameters, interfaces and calls with unknown bodies.
type behaviorMemory struct {
	reads    map[string]struct{}
	writes   map[string]struct{}
	anyRead  bool
	anyWrite bool
}

// behaviorParamPrefix keys memory reached through a parameter; callers bind
// it to their argument.
const behaviorParamPrefix = "param:"

// behaviorPurePackages hold functions that touch no shared memory except
// through their pointer, slice and map arguments.
var behaviorPurePackages = map[string]bool{
	"bytes": true, "cmp": true, "errors": true, "maps": true, "math": true,
	"math/bits": true, "slices": true, "sort": true, "strconv": true,
	"strings": true, "unicode": true, "unicode/utf16": true, "unicode/utf8": true,
}

func behaviorAnyMemory() behaviorMemory {
	return behaviorMemory{anyRead: true, anyWrite: true}
}

func (m *behaviorMemory) read(key string) {
	if key == "" {
		m.anyRead = true
		return
	}

	if m.reads == nil {
		m.reads = make(map[string]struct{})
	}

	m.reads[key] = struct{}{}
}

func (m *behaviorMemory) write(key string) {
	if key == "" {
		m.anyWrite = true
		return
	}

	if m.writes == nil {
		m.writes = make(map[string]struct{})
	}

	m.writes[key] = struct{}{}
}

func (m *behaviorMemory) add(other behaviorMemory) {
	m.anyRead = m.anyRead || other.anyRead
	m.anyWrite = m.anyWrite || other.anyWrite

	for key := range other.reads {
		m.read(key)
	}

	for key := range other.writes {
		m.write(key)
	}
}

func (m behaviorMemory) equal(other behaviorMemory) bool {
	return m.anyRead == other.anyRead && m.anyWrite == other.anyWrite &&
		maps.Equal(m.reads, other.reads) && maps.Equal(m.writes, other.writes)
}

func (m behaviorMemory) touches() bool {
	return m.anyRead || m.anyWrite || len(m.reads) != 0 || len(m.writes) != 0
}

func (m behaviorMemory) writesAt() bool {
	return m.anyWrite || len(m.writes) != 0
}

// conflicts reports whether running m and other in either order can differ:
// one writes memory the other reads or writes.
func (m behaviorMemory) conflicts(other behaviorMemory) bool {
	return m.anyWrite && other.touches() || other.anyWrite && m.touches() ||
		m.anyRead && other.writesAt() || other.anyRead && m.writesAt() ||
		behaviorWritesConflict(m.reads, m.writes, other.reads, other.writes)
}

func behaviorWritesConflict[K comparable](
	reads, writes, otherReads, otherWrites map[K]struct{},
) bool {
	shares := func(left, right map[K]struct{}) bool {
		for key := range left {
			if _, ok := right[key]; ok {
				return true
			}
		}

		return false
	}

	return shares(writes, otherReads) || shares(writes, otherWrites) || shares(reads, otherWrites)
}

// behaviorFieldKey names a field by its owner struct type. Generic owners use
// their origin, so instances and the generic body share keys.
func behaviorFieldKey(owner types.Type, name string) string {
	if ptr, ok := owner.Underlying().(*types.Pointer); ok {
		owner = ptr.Elem()
	}

	if named, ok := types.Unalias(owner).(*types.Named); ok {
		obj := named.Origin().Obj()
		return "field:" + behaviorObjectPackage(obj) + "." + obj.Name() + "." + name
	}

	return "field:" + types.TypeString(owner.Underlying(), behaviorPackagePath) + "." + name
}

func behaviorGlobalKey(obj types.Object) string {
	return "global:" + behaviorObjectPackage(obj) + "." + obj.Name()
}

func behaviorPointerLike(typ types.Type) bool {
	switch typ := typ.Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Slice, *types.Chan, *types.Signature,
		*types.Interface:
		return true
	case *types.Basic:
		return typ.Kind() == types.UnsafePointer
	default:
		return false
	}
}

// behaviorPureFuncs decides, for packages with only some pure functions,
// which of their functions touch only what their arguments point to. A mutex
// call touches only its mutex.
var behaviorPureFuncs = map[string]func(obj *types.Func) bool{
	"time": func(obj *types.Func) bool {
		signature, _ := obj.Type().(*types.Signature)

		return signature != nil && signature.Recv() != nil || !slices.Contains(
			[]string{"Sleep", "After", "AfterFunc", "Tick", "NewTimer", "NewTicker"},
			obj.Name(),
		)
	},
	"sync": func(obj *types.Func) bool {
		return slices.Contains(
			[]string{"Lock", "Unlock", "RLock", "RUnlock", "TryLock", "TryRLock"},
			obj.Name(),
		)
	},
}

// behaviorPureExternal reports whether a function without a body touches
// only what its arguments point to.
func behaviorPureExternal(obj *types.Func) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}

	// Interface dispatch and callbacks can touch arbitrary state, even in
	// a standard library operation. Formatting also calls methods on
	// variadic arguments, so fmt is deliberately outside this set.
	if recv := obj.Signature().Recv(); recv != nil && types.IsInterface(recv.Type()) {
		return false
	}

	for param := range obj.Signature().Params().Variables() {
		switch param.Type().Underlying().(type) {
		case *types.Signature, *types.Interface:
			return false
		}
	}

	if pure, ok := behaviorPureFuncs[obj.Pkg().Path()]; ok {
		return pure(obj)
	}

	return behaviorPurePackages[obj.Pkg().Path()]
}

type behaviorMemoryBuilder struct {
	aliases   map[*ssa.Function]*ssa.Function
	summaries map[*ssa.Function]behaviorMemory
}

func (b behaviorMemoryBuilder) summarize(component []*ssa.Function, recursive bool) {
	for changed := true; changed; {
		changed = false

		for _, fn := range component {
			memory := b.functionMemory(fn)
			if !memory.equal(b.summaries[fn]) {
				b.summaries[fn] = memory
				changed = recursive
			}
		}
	}
}

func (b behaviorMemoryBuilder) functionMemory(fn *ssa.Function) behaviorMemory {
	var memory behaviorMemory

	for _, block := range fn.Blocks {
		for _, instruction := range block.Instrs {
			b.instructionMemory(&memory, instruction)
		}
	}

	return memory
}

func (b behaviorMemoryBuilder) instructionMemory(
	memory *behaviorMemory,
	instruction ssa.Instruction,
) {
	switch instruction := instruction.(type) {
	case *ssa.Store:
		memory.writeValue(instruction.Addr)
	case *ssa.MapUpdate:
		memory.writeValue(instruction.Map)
	case *ssa.UnOp:
		if instruction.Op == token.ARROW {
			memory.add(behaviorAnyMemory())
		}

		if instruction.Op == token.MUL {
			memory.readValue(instruction.X)
		}
	case *ssa.Lookup:
		memory.readValue(instruction.X)
	case *ssa.Range:
		memory.readValue(instruction.X)
	case *ssa.Convert:
		memory.readValue(instruction.X)
	case *ssa.Call:
		memory.add(b.callMemory(&instruction.Call))
	case *ssa.Defer:
		memory.add(b.callMemory(&instruction.Call))
	case *ssa.Go, *ssa.Send, *ssa.Select:
		memory.add(behaviorAnyMemory())
	}
}

func (b behaviorMemoryBuilder) callMemory(call *ssa.CallCommon) behaviorMemory {
	var memory behaviorMemory

	switch callee := call.Value.(type) {
	case *ssa.Builtin:
		memory, _ = behaviorBuiltinMemory(
			callee.Name(),
			len(call.Args),
			func(index int) (string, bool) {
				if !behaviorPointerLike(call.Args[index].Type()) {
					return "", false
				}

				return behaviorMemoryLocation(call.Args[index])
			},
		)
	case *ssa.Function:
		if target := b.aliases[callee]; target != nil {
			return behaviorBind(b.summaries[target], func(index int) (string, bool) {
				if index >= len(call.Args) {
					return "", true
				}

				return behaviorMemoryLocation(call.Args[index])
			})
		}

		obj, _ := callee.Object().(*types.Func)
		if !behaviorPureExternal(obj) {
			return behaviorAnyMemory()
		}

		for _, arg := range call.Args {
			if behaviorPointerLike(arg.Type()) {
				memory.writeValue(arg)
				memory.readValue(arg)
			}
		}
	default:
		return behaviorAnyMemory()
	}

	return memory
}

// behaviorBuiltinMemory is what a builtin call touches through the
// locations of its count arguments: it reads what each points to, and the
// builtins that write or append write what the first points to. It is false
// for a builtin that may touch any memory.
func behaviorBuiltinMemory(
	name string,
	count int,
	location func(index int) (string, bool),
) (behaviorMemory, bool) {
	effects := behaviorBuiltinEffects(name)
	if effects&^(behaviorEffectAllocate|behaviorEffectWrite) != 0 {
		return behaviorAnyMemory(), false
	}

	var memory behaviorMemory

	for index := range count {
		key, shared := location(index)
		if !shared {
			continue
		}

		memory.read(key)

		if index == 0 && (effects == behaviorEffectWrite || name == behaviorAppendBuiltin) {
			memory.write(key)
		}
	}

	return memory, true
}

// readValue records a read of the memory value points into, unless value
// is not a pointer or the function just made that memory.
func (m *behaviorMemory) readValue(value ssa.Value) {
	if !behaviorPointerLike(value.Type()) {
		return
	}

	if key, shared := behaviorMemoryLocation(value); shared {
		m.read(key)
	}
}

// writeValue records a write of the memory value points into, unless the
// function just made that memory.
func (m *behaviorMemory) writeValue(value ssa.Value) {
	if key, shared := behaviorMemoryLocation(value); shared {
		m.write(key)
	}
}

// behaviorMemoryLocation returns the key of the memory value points into, ""
// for any memory, and shared false for memory the function just made, which
// its caller cannot see yet, or for a constant, which points to none.
func behaviorMemoryLocation(value ssa.Value) (string, bool) {
	return behaviorLocation(value, make(map[ssa.Value]struct{}))
}

//nolint:cyclop // One case per SSA value form that addresses memory.
func behaviorLocation(value ssa.Value, seen map[ssa.Value]struct{}) (string, bool) {
	if _, ok := seen[value]; ok {
		return "", false
	}

	seen[value] = struct{}{}

	switch value := value.(type) {
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan, *ssa.Const:
		return "", false
	case *ssa.FieldAddr:
		if behaviorLocalMemory(value.X) {
			return "", false
		}

		return behaviorFieldKey(
			value.X.Type(),
			behaviorStructField(value.X.Type(), value.Field),
		), true
	case *ssa.Field:
		return behaviorFieldKey(
			value.X.Type(),
			behaviorStructField(value.X.Type(), value.Field),
		), true
	case *ssa.IndexAddr:
		return behaviorLocation(value.X, seen)
	case *ssa.Index:
		return behaviorLocation(value.X, seen)
	case *ssa.Slice:
		return behaviorLocation(value.X, seen)
	case *ssa.Lookup:
		return behaviorLocation(value.X, seen)
	case *ssa.ChangeType:
		return behaviorLocation(value.X, seen)
	case *ssa.Extract:
		if lookup, ok := value.Tuple.(*ssa.Lookup); ok {
			return behaviorLocation(lookup.X, seen)
		}
	case *ssa.UnOp:
		// A pointer loaded from a local cell, such as a captured variable,
		// may point anywhere.
		if _, cell := value.X.(*ssa.Alloc); !cell && value.Op == token.MUL {
			return behaviorLocation(value.X, seen)
		}
	case *ssa.Phi:
		return behaviorPhiLocation(value, seen)
	case *ssa.Global:
		if obj := value.Object(); obj != nil {
			return behaviorGlobalKey(obj), true
		}
	case *ssa.Parameter:
		if index := slices.Index(value.Parent().Params, value); index >= 0 {
			return behaviorParamPrefix + strconv.Itoa(index), true
		}
	}

	return "", true
}

// behaviorBind replaces the parameter keys of a callee's memory with the
// memory its arguments point into; arg reports shared false for an argument
// the caller just made.
func behaviorBind(callee behaviorMemory, arg func(index int) (string, bool)) behaviorMemory {
	bound := &behaviorMemory{anyRead: callee.anyRead, anyWrite: callee.anyWrite}

	for _, side := range []struct {
		keys  map[string]struct{}
		touch func(string)
	}{{callee.reads, bound.read}, {callee.writes, bound.write}} {
		for key := range side.keys {
			index, err := strconv.Atoi(strings.TrimPrefix(key, behaviorParamPrefix))
			if !strings.HasPrefix(key, behaviorParamPrefix) || err != nil {
				side.touch(key)
				continue
			}

			if location, shared := arg(index); shared {
				side.touch(location)
			}
		}
	}

	return *bound
}

// behaviorPhiLocation returns the one location the shared edges of a phi
// point into, or any memory when they differ.
func behaviorPhiLocation(phi *ssa.Phi, seen map[ssa.Value]struct{}) (string, bool) {
	location, shared := "", false

	for _, edge := range phi.Edges {
		key, edgeShared := behaviorLocation(edge, seen)
		if !edgeShared {
			continue
		}

		if shared && key != location {
			return "", true
		}

		location, shared = key, true
	}

	return location, shared
}

func behaviorStructField(typ types.Type, index int) string {
	if ptr, ok := typ.Underlying().(*types.Pointer); ok {
		typ = ptr.Elem()
	}

	fields, ok := typ.Underlying().(*types.Struct)
	if !ok {
		return ""
	}

	return fields.Field(index).Name()
}

const behaviorAppendBuiltin = "append"

func behaviorBuiltinEffects(name string) behaviorEffects {
	switch name {
	case "len", "cap", "complex", "real", "imag", "min", "max":
		return 0
	case "make", "new", behaviorAppendBuiltin:
		return behaviorEffectAllocate
	case "panic":
		return behaviorEffectPanic
	case "copy", "delete", "clear":
		return behaviorEffectWrite
	case "close":
		return behaviorEffectConcurrent
	default:
		return behaviorEffectCall
	}
}

func (b behaviorPackage) blockBehaviorEffects(stmts []ast.Stmt) behaviorEffects {
	var effects behaviorEffects

	for _, stmt := range stmts {
		ast.Inspect(stmt, func(node ast.Node) bool {
			nodeEffects, descend := b.behaviorEffectsForNode(node)
			effects |= nodeEffects

			return descend
		})
	}

	return effects
}

func (b behaviorPackage) behaviorEffectsForNode(node ast.Node) (behaviorEffects, bool) {
	switch node := node.(type) {
	case *ast.FuncLit:
		// Only the SSA check can establish how a closure is used.
		return behaviorEffectOpaque, false
	case *ast.RangeStmt:
		// Range over an iterator invokes it with a synthesized callback.
		switch b.pkg.TypesInfo.TypeOf(node.X).Underlying().(type) {
		case *types.Signature, *types.Interface:
			return behaviorEffectCall | behaviorEffectOpaque, true
		}
	case *ast.AssignStmt:
		if node.Tok.String() != ":=" && slices.ContainsFunc(node.Lhs, func(lhs ast.Expr) bool {
			return exprIsBehaviorWrite(b.pkg.TypesInfo, lhs)
		}) {
			return behaviorEffectWrite, true
		}
	case *ast.IncDecStmt:
		if exprIsBehaviorWrite(b.pkg.TypesInfo, node.X) {
			return behaviorEffectWrite, true
		}
	case *ast.CallExpr:
		return b.callBehaviorEffects(node), true
	default:
		return behaviorNonMutationEffects(node), true
	}

	return 0, true
}

func behaviorNonMutationEffects(node ast.Node) behaviorEffects {
	switch node := node.(type) {
	case *ast.CompositeLit:
		return behaviorEffectAllocate
	case *ast.GoStmt, *ast.SendStmt, *ast.SelectStmt:
		return behaviorEffectConcurrent
	case *ast.DeferStmt:
		return behaviorEffectDefer
	case *ast.UnaryExpr:
		if node.Op == token.ARROW {
			return behaviorEffectConcurrent
		}
	}

	return 0
}

func exprIsBehaviorWrite(info *types.Info, expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)

	return !ok || !behaviorNormalizableObject(info.ObjectOf(id))
}

func (b behaviorPackage) callBehaviorEffects(call *ast.CallExpr) behaviorEffects {
	if b.pkg.TypesInfo.Types[call.Fun].IsType() {
		return 0
	}

	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if builtin, ok := b.pkg.TypesInfo.ObjectOf(id).(*types.Builtin); ok {
			return behaviorBuiltinEffects(builtin.Name())
		}
	}

	if fn, _, ok := calledFunc(b.pkg.TypesInfo, call); ok {
		if summary, exists := b.calls[FuncObjectKey(fn)]; exists {
			return behaviorEffectCall | summary.effects
		}

		return externalCallEffects(fn)
	}

	return behaviorEffectCall | behaviorEffectOpaque
}

// Unknown calls can observe the call site (for example via a logger or a
// stack trace). Only modeled library operations support an exact match.
func externalCallEffects(fn *types.Func) behaviorEffects {
	if behaviorPureExternal(fn) {
		return behaviorEffectCall
	}

	return behaviorEffectCall | behaviorEffectOpaque
}

// sort.Slice only invokes the comparator. Its body must be known, even
// when both sites pass the very same function value.
func (e *behaviorSSAEncoder) externalEffects(fn *types.Func, args []ssa.Value) behaviorEffects {
	if behaviorSortSlice(fn) {
		value := args[1]
		if closure, ok := value.(*ssa.MakeClosure); ok {
			value = closure.Fn
		}

		if callback, ok := value.(*ssa.Function); ok {
			if s, known := e.functionSummary(callback); known {
				return behaviorEffectCall | s.effects
			}
		}
	}

	return externalCallEffects(fn)
}
