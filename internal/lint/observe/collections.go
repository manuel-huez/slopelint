package observe

import (
	"go/constant"
	"go/token"
	"go/types"
	"math"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Keep sparse facts about small literal tables. Larger slices can still
// have a known length, without materializing their elements.
const collectionLimit = 64

func (v fact) index() (int, bool) {
	n, ok := v.integer()
	return int(n), ok && n >= 0 && n < collectionLimit
}

func (v fact) contains(index int) bool {
	return index >= 0 && int64(index) < v.length-1
}

func (p storage) element(x *ssa.Index) fact {
	if i, ok := p.arrayIndex(x); ok {
		return p.get(x.X).field(i, x.Type())
	}

	if x.X.Type().Underlying() != types.Typ[types.String] {
		return fact{}
	}

	text, ok := p.get(x.X).text()
	if !ok {
		return fact{}
	}

	i, ok := p.get(x.Index).integer()
	if !ok || i < 0 || i >= int64(len(text)) {
		return fact{}
	}

	return exactFact(constant.MakeInt64(int64(text[i])))
}

func (p storage) arrayIndex(x *ssa.Index) (int, bool) {
	a, ok := x.X.Type().Underlying().(*types.Array)
	if !ok {
		return 0, false
	}

	i, ok := p.get(x.Index).index()

	return i, ok && int64(i) < a.Len()
}

func (p storage) slice(x *ssa.Slice) fact {
	source := p.sliceSource(x)

	low, high, ok := p.bounds(x, source)
	if !ok {
		return fact{NonNil: source.NonNil}
	}

	if text, known := source.text(); known {
		return textFact(text[low:high])
	}

	if source.IsNil() {
		return source
	}

	out := source.subslice(low, high)
	if _, local := x.X.(*ssa.Alloc); local {
		return p.freshSlice(x, out)
	}

	return out
}

func (p storage) sliceSource(x *ssa.Slice) fact {
	ptr, ok := x.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return p.get(x.X)
	}

	array, ok := ptr.Elem().Underlying().(*types.Array)
	if !ok || array.Len() == math.MaxInt64 {
		return fact{}
	}

	out := fact{NonNil: true, length: array.Len() + 1}
	if a, ok := x.X.(*ssa.Alloc); ok && array.Len() <= collectionLimit {
		content := p.snapshot(a, x, nil)
		out.fields, out.zeroFields = content.fields, content.zeroFields
	}

	return out
}

func (v fact) subslice(low, high int64) fact {
	out := fact{NonNil: v.NonNil || high > 0, length: high - low + 1}
	// A re-slice can expose storage beyond the old length. Only the
	// original elements are covered by the implicit zero initializer.
	if high >= v.length {
		return out
	}

	out.zeroFields = v.zeroFields

	for i, item := range v.fields {
		if int64(i) >= low && int64(i) < high {
			if out.fields == nil {
				out.fields = make(map[int]fact)
			}

			out.fields[i-int(low)] = item
		}
	}

	return out
}

func (p storage) bounds(x *ssa.Slice, source fact) (int64, int64, bool) {
	low, high := int64(0), source.size()
	if x.High != nil {
		high = p.get(x.High)
	}

	if x.Low != nil {
		n, ok := p.get(x.Low).integer()
		if !ok || n < 0 {
			return 0, 0, false
		}

		low = n
	}

	n, ok := high.integer()
	if !ok || n < low || n == math.MaxInt64 {
		return 0, 0, false
	}

	limit := n

	if x.Max != nil {
		var known bool

		limit, known = p.get(x.Max).integer()
		if !known || n > limit {
			return 0, 0, false
		}
	}

	length, sized := source.size().integer()

	return low, n, !sized || limit <= length
}

// A fresh slice can receive one initializer before it becomes shared.
// Every subsequent consumer must see that write. Other writes and any
// escape of the backing array discard all contents, preserving length.
func (p storage) freshSlice(v ssa.Value, out fact) fact {
	if out.length <= 1 || out.length > collectionLimit+1 ||
		!out.zeroFields && len(out.fields) == 0 {
		return out.header()
	}

	kind, ok := v.Type().Underlying().(*types.Slice)
	if !ok {
		return out.header()
	}

	initial := sliceInitializer(v)
	if !p.readOnlySlice(v, initial) {
		return out.header()
	}

	switch init := initial.(type) {
	case *ssa.Call:
		return out.copyFrom(p.get(init.Call.Args[1]), kind.Elem())
	case *ssa.IndexAddr:
		return p.initializeElement(out, init)
	}

	return out
}

func (v fact) copyFrom(src fact, elem types.Type) fact {
	if src.IsNil() || src.length == 1 {
		return v
	}

	if src.length == 0 {
		return v.header()
	}

	if v.fields == nil {
		v.fields = make(map[int]fact)
	}

	for i := range min(v.length, src.length) - 1 {
		v.fields[int(i)] = src.field(int(i), elem)
	}

	return v
}

func (p storage) initializeElement(out fact, first *ssa.IndexAddr) fact {
	store := elementStore(first)
	if !out.zeroFields || len(out.fields) != 0 || store == nil {
		return out.header()
	}

	_, path := p.addressPath(store.Addr)
	if len(path) == 0 || !out.contains(path[0]) {
		return out.header()
	}

	value := p.get(store.Val)
	for _, i := range slices.Backward(path) {
		value = fact{zeroFields: true, fields: map[int]fact{i: value}}
	}

	out.fields = value.fields

	return out
}

func sliceInitializer(v ssa.Value) ssa.Instruction {
	block := freshStorage(v)
	if block == nil {
		return nil
	}

	refs := *v.Referrers()

	var initial, writer ssa.Instruction

	for _, ref := range refs {
		switch x := ref.(type) {
		case *ssa.Call:
			if copyToDestinationOnly(x, v) {
				initial, writer = x, x
			}
		case *ssa.IndexAddr:
			if store := elementStore(x); store != nil {
				initial, writer = x, store
			}
		}
	}

	// Do not treat a store in a later loop as a one-time initialization.
	if writer == nil || writer.Block() != block {
		return nil
	}

	for _, ref := range refs {
		if ref != initial && !instructionBefore(writer, ref) {
			return nil
		}
	}

	return initial
}

func copyToDestinationOnly(call *ssa.Call, dst ssa.Value) bool {
	return builtinNamed(call, "copy") && call.Call.Args[0] == dst && call.Call.Args[1] != dst
}

// The backing array must be freshly allocated for this slice alone.
func freshStorage(v ssa.Value) *ssa.BasicBlock {
	switch x := v.(type) {
	case *ssa.MakeSlice:
		return x.Block()
	case *ssa.Slice:
		a, ok := x.X.(*ssa.Alloc)
		if ok && len(*a.Referrers()) == 1 && a.Block() == x.Block() {
			return a.Block()
		}
	}

	return nil
}

// An initializer address cannot also be read or passed elsewhere.
func elementStore(addr ssa.Value) *ssa.Store {
	for range collectionLimit {
		refs := *addr.Referrers()
		if len(refs) != 1 {
			return nil
		}

		switch x := refs[0].(type) {
		case *ssa.FieldAddr:
			addr = x
		case *ssa.Store:
			if x.Addr == addr {
				return x
			}

			return nil
		default:
			return nil
		}
	}

	return nil
}

func builtinNamed(call *ssa.Call, name string) bool {
	b, ok := call.Call.Value.(*ssa.Builtin)
	return ok && b.Name() == name
}

func (v fact) header() fact {
	v.zeroFields, v.fields = false, nil
	return v
}

func (p bindings) callValue(v ssa.Value) fact {
	if call, ok := v.(*ssa.Call); ok &&
		(builtinNamed(call, "append") || builtinNamed(call, "copy")) {
		return p.memory().copyOrAppend(call)
	}

	out := p.result(v)
	if (out.zeroFields || len(out.fields) > 0) && !p.memory().stableResult(v) {
		return out.copied(v.Type(), instructionBudget)
	}

	return out
}

// Check all tuple results together: a sibling slot can alias the selected
// value. A wrapper that forwards the result must also preserve the array.
func (p storage) stableResult(v ssa.Value) bool {
	if v == nil {
		return false
	}

	if !containsSlices(v.Type()) {
		return true
	}

	if extract, ok := v.(*ssa.Extract); ok {
		v = extract.Tuple
	}

	return p.readOnlySlice(v, nil)
}

func (p storage) copyOrAppend(call *ssa.Call) fact {
	args := call.Call.Args

	const operands = 2
	if len(args) != operands {
		return fact{}
	}

	dst, src := p.get(args[0]), p.get(args[1])
	n, first := dst.size().integer()

	m, second := src.size().integer()
	if !first || !second {
		return fact{}
	}

	if builtinNamed(call, "copy") {
		return exactFact(constant.MakeInt64(min(n, m)))
	}

	return p.appendFields(call, dst, src, n, m)
}

func (p storage) appendFields(call *ssa.Call, dst, src fact, n, m int64) fact {
	if n >= math.MaxInt64-m {
		return fact{}
	}

	if m == 0 {
		if !p.readOnlySlice(call, nil) {
			return dst.header()
		}

		return dst
	}

	out := fact{NonNil: true, length: n + m + 1}
	if n+m > collectionLimit || !dst.IsNil() && !appendBase(call) ||
		!p.readOnlySlice(call, nil) {
		return out
	}

	kind, ok := call.Type().Underlying().(*types.Slice)
	if !ok {
		return out
	}

	t := kind.Elem()

	out.fields = make(map[int]fact, n+m)
	for i := range n {
		out.fields[int(i)] = dst.field(int(i), t)
	}

	for i := range m {
		out.fields[int(n+i)] = src.field(int(i), t)
	}

	return out
}

// A returned append can reuse its destination. Check both the new
// header and any aliases of the original storage. A loop accumulator
// must start with nil or a fresh allocation on every incoming path.
func (p storage) stableAppend(call *ssa.Call) bool {
	if !p.readOnlySlice(call, call) {
		return false
	}

	seen := map[ssa.Value]bool{call: true}
	work := []ssa.Value{call.Call.Args[0]}
	fresh := false

	for len(work) > 0 {
		last := len(work) - 1
		v := work[last]
		work = work[:last]

		if seen[v] {
			continue
		}

		seen[v] = true
		if len(seen) > collectionLimit {
			return false
		}

		switch x := v.(type) {
		case *ssa.Phi:
			work = append(work, x.Edges...)
		case *ssa.Const:
			if !x.IsNil() {
				return false
			}

			fresh = true
		default:
			if freshStorage(v) == nil || !p.readOnlySlice(v, call) {
				return false
			}

			fresh = true
		}
	}

	return fresh
}

// A single append site can reuse spare capacity on each loop iteration.
// Require a fresh destination in the same block for each execution, or
// a full array view that must grow.
func appendBase(call *ssa.Call) bool {
	v := call.Call.Args[0]
	for range collectionLimit {
		if c, ok := v.(*ssa.Const); ok {
			return c.IsNil()
		}

		if len(*v.Referrers()) != 1 {
			return false
		}

		if freshStorage(v) == call.Block() {
			return true
		}

		switch x := v.(type) {
		case *ssa.Slice:
			_, local := x.X.(*ssa.Alloc)
			return local && x.High == nil
		case *ssa.Call:
			if x.Block() != call.Block() || !builtinNamed(x, "append") {
				return false
			}

			v = x.Call.Args[0]
		default:
			return false
		}
	}

	return false
}

// Value copies of a struct or array can retain a slice header, so check
// aliases through containers as well as through the slice itself.
func containsSlices(t types.Type) bool {
	remaining := collectionLimit
	return nestedSlice(t, &remaining)
}

func nestedSlice(t types.Type, remaining *int) bool {
	*remaining--
	if *remaining < 0 {
		return true
	}

	// A conversion to a type parameter can preserve a slice's backing
	// array even though its underlying constraint is an interface.
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return true
	}

	switch x := t.Underlying().(type) {
	case *types.Slice:
		return true
	case *types.Array:
		return nestedSlice(x.Elem(), remaining)
	case *types.Struct:
		for f := range x.Fields() {
			if nestedSlice(f.Type(), remaining) {
				return true
			}
		}
	case *types.Tuple:
		for v := range x.Variables() {
			if nestedSlice(v.Type(), remaining) {
				return true
			}
		}
	}

	return false
}

type sliceUses struct {
	remaining int
	checked   map[ssa.Value]bool
	resolve   callResolver
	init      ssa.Instruction
}

// Writer reachability depends on the SSA uses and the permitted
// initializer. Reuse this check across rows and edits, never its data.
type sliceCheck struct {
	source ssa.Value
	init   ssa.Instruction
}

func (p storage) readOnlySlice(v ssa.Value, init ssa.Instruction) bool {
	key := sliceCheck{v, init}
	if p.replay != nil {
		if ok, found := p.replay.readonly[key]; found {
			return ok
		}
	}

	g := sliceUses{remaining: instructionBudget, checked: make(map[ssa.Value]bool), init: init}
	g.resolve = p.resolve

	ok := g.check(v)
	if p.replay != nil {
		if !p.replay.spend(instructionBudget - g.remaining) {
			return false
		}

		p.replay.readonly[key] = ok
	}

	return ok
}

func (g *sliceUses) check(v ssa.Value) bool {
	if ok, seen := g.checked[v]; seen {
		return ok
	}

	refs := v.Referrers()
	if refs == nil {
		return false
	}

	g.remaining -= 1 + len(*refs)
	if g.remaining < 0 {
		return false
	}

	// A skipped iteration can feed the unchanged accumulator back into
	// its own phi. Check all of its uses once. Other cycles, including
	// recursive helpers, do not establish immutability.
	g.checked[v] = false
	if start, ok := g.init.(*ssa.Call); ok && builtinNamed(start, "append") &&
		start.Call.Args[0] == v {
		_, g.checked[v] = v.(*ssa.Phi)
	}

	for _, ref := range *refs {
		if ref != g.init && !g.allow(v, ref) {
			return false
		}
	}

	g.checked[v] = true

	return true
}

func (g *sliceUses) allow(v ssa.Value, ref ssa.Instruction) bool {
	_, address := v.Type().Underlying().(*types.Pointer)

	switch x := ref.(type) {
	case *ssa.Return:
		// The result is checked again at the actual call. A returned pointer
		// would expose the underlying array independently of the slice.
		return !address
	case *ssa.UnOp:
		return x.Op == token.MUL && g.copied(x)
	case *ssa.IndexAddr, *ssa.FieldAddr, *ssa.Slice:
		return g.check(ref.(ssa.Value))
	case *ssa.ChangeType, *ssa.Index, *ssa.Field, *ssa.Extract, *ssa.Phi:
		return !address && g.copied(ref.(ssa.Value))
	case *ssa.BinOp:
		return true // A comparison of addresses or slice nilness cannot write.
	case *ssa.Store:
		return g.localStore(v, x)
	case *ssa.Call:
		return !address && g.call(v, x)
	}

	return false
}

// Only a local container can receive the header. Walking its address
// accounts for all aliases that could load the header back out.
func (g *sliceUses) localStore(v ssa.Value, store *ssa.Store) bool {
	root := store.Addr
	for {
		switch x := root.(type) {
		case *ssa.FieldAddr:
			root = x.X
		case *ssa.IndexAddr:
			root = x.X
		case *ssa.Alloc:
			if v == store.Addr {
				return true
			}

			_, pointer := v.Type().Underlying().(*types.Pointer)

			return !pointer && g.check(x)
		default:
			return false
		}
	}
}

func (g *sliceUses) copied(v ssa.Value) bool {
	return !containsSlices(v.Type()) || g.check(v)
}

func (g *sliceUses) call(v ssa.Value, call *ssa.Call) bool {
	if _, builtin := call.Call.Value.(*ssa.Builtin); builtin {
		return readOnlyBuiltin(v, call)
	}

	if g.resolve == nil {
		return false
	}

	fn := g.resolve(call)
	if fn == nil {
		return false
	}

	for i, arg := range call.Call.Args {
		if arg == v && !g.check(fn.Params[i]) {
			return false
		}
	}

	return g.copied(call)
}

func readOnlyBuiltin(v ssa.Value, call *ssa.Call) bool {
	if lengthOperand(call) == v || builtinNamed(call, "cap") {
		return true
	}

	if !builtinNamed(call, "copy") && !builtinNamed(call, "append") {
		return false
	}

	s, ok := v.Type().Underlying().(*types.Slice)
	if !ok || containsSlices(s.Elem()) {
		return false
	}

	return call.Call.Args[0] != v || builtinNamed(call, "append") && appendBase(call)
}
