package observe

import (
	"encoding/json"
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe/model"
	"golang.org/x/tools/go/ssa"
)

// Rejection alone is a valid contract. Report an actual consequence of
// the fixtures: the assertion succeeds on every normal return, and a
// separate error exit in the callee cannot contribute to that success.
func (q assertionQuery) maskedCase(c *predicate, d Routine) string {
	site, slot := c.errorOnly()
	if site == nil {
		return ""
	}

	fn := q.resolve(site)
	if fn == nil || len(fn.Blocks) > instructionBudget {
		return ""
	}

	body := q.lookup(staticFunc(site))
	if body.Function != fn || body.TargetDependent || body.Files == nil {
		return ""
	}

	c.table = q.tableRows(site.Parent(), d.Info, c.failure)
	key := returnSlot{fn: fn, slot: slot}

	evidence := key.sharedInputs(site, c.table)
	if evidence.at == nil {
		evidence = key.missingField(site, c.table, q.lookup)
	}

	if evidence.at == nil {
		return ""
	}

	c.rejectedRows = evidence.rows
	pos := body.Files.PositionFor(evidence.at.Pos(), false)

	return fmt.Sprintf(
		"%s accepts any error from %s. %s cannot reach %s at %s:%d and must return an error on normal exit. Check the intended failure",
		d.Function.Name(),
		fn.Name(),
		evidence.reason,
		evidence.missed(),
		filepath.Base(pos.Filename),
		pos.Line,
	)
}

func (c predicate) errorOnly() (*ssa.Call, int) {
	cmp, ok := c.branch.Cond.(*ssa.BinOp)
	if !ok || (cmp.Op != token.EQL && cmp.Op != token.NEQ) || (cmp.Op == token.EQL) != c.rejects {
		return nil, 0
	}

	v, other := cmp.X, cmp.Y
	if model.IsNilConstant(v) {
		v, other = other, v
	}

	if !model.IsNilConstant(other) ||
		!types.Identical(v.Type(), types.Universe.Lookup("error").Type()) ||
		!soleUse(v, cmp) ||
		!soleUse(cmp, c.branch) {
		return nil, 0
	}

	site, slot := ResultCallSlot(v)
	if site == nil || !observesOnly(site, v) {
		return nil, 0
	}

	return site, slot
}

func soleUse(v ssa.Value, at ssa.Instruction) bool {
	refs := v.Referrers()
	return refs != nil && len(*refs) == 1 && (*refs)[0] == at
}

func observesOnly(site *ssa.Call, v ssa.Value) bool {
	if site == v {
		return true
	}

	for _, ins := range *site.Referrers() {
		extract, ok := ins.(*ssa.Extract)
		if !ok || extract != v && len(*extract.Referrers()) != 0 {
			return false
		}
	}

	return true
}

type rejection struct {
	at     *ssa.Call
	rows   []int
	reason string
}

func (r rejection) missed() string {
	if fn := staticFunc(r.at); fn != nil && !ErrorConstructor(fn) {
		return "the call to " + fn.Name()
	}

	return "the error return"
}

// Varying one input is immaterial if a shared input already rules out
// a later validation. Intersect rows before tracing, so the proof does
// not depend on either the order or the values of the varying column.
func (key returnSlot) sharedInputs(site *ssa.Call, table tableRows) rejection {
	if len(table.values) <= 1 {
		return rejection{}
	}

	common := make(arguments, len(key.fn.Params))
	varied := false

	var rows []int

	for row := range table.values {
		p := newBindings(nil)
		table.bind(&p, row+1)
		rows = append(rows, row+1)

		for i, v := range site.Call.Args {
			arg := p.get(v)
			if row == 0 {
				common[i] = arg
				continue
			}

			varied = varied || arg.known() && !arg.same(common[i])
			common[i] = common[i].common(arg)
		}
	}

	if !varied {
		return rejection{}
	}

	p := newBindings(nil).bind(key.fn, common)

	return rejection{at: key.missedError(p), rows: rows, reason: "The shared inputs in every row"}
}

// Unresolved branches keep both successors. Only eliminate a validation
// if even that overapproximation excludes its error return. An earlier
// helper might fail first, so do not ascribe the rejection to one error.
func (key returnSlot) missedError(p bindings) *ssa.Call {
	seen, forced := key.errorPaths(p)
	if !forced {
		return nil
	}

	unconstrained := newBindings(nil)

	possible, always := key.errorPaths(unconstrained)
	if always {
		return nil
	}

	var missed *ssa.Call

	beforeSuccess := key.successGuards(possible, seen, unconstrained)

	for _, b := range key.fn.Blocks {
		if seen[b.Index] || !possible[b.Index] {
			continue
		}

		call := unconstrained.errorSource(b, key.slot, seen)
		if call == nil {
			continue
		}

		if fn := staticFunc(call); fn != nil && !ErrorConstructor(fn) {
			return call
		}

		if missed == nil && len(b.Preds) == 1 && beforeSuccess[b.Preds[0].Index] {
			missed = call
		}
	}

	return missed
}

// A skipped constructor alone is not a skipped check. Require an
// excluded decision on a path to a nil exit. Visit each dominator once.
func (key returnSlot) successGuards(possible, seen []bool, p bindings) []bool {
	before := make([]bool, len(possible))
	for _, b := range key.fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok || !possible[b.Index] || !p.atReturn(ret, key.slot).IsNil() {
			continue
		}

		for prev := b.Idom(); prev != nil && !seen[prev.Index] && !before[prev.Index]; prev = prev.Idom() {
			before[prev.Index] = true
		}
	}

	return before
}

func (p bindings) errorSource(b *ssa.BasicBlock, slot int, seen []bool) *ssa.Call {
	ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
	if !ok || !p.atReturn(ret, slot).NonNil {
		return nil
	}

	call, _ := ResultCallSlot(ret.Results[slot])
	if call == nil || seen[call.Block().Index] || !call.Pos().IsValid() {
		return nil
	}

	return call
}

func (key returnSlot) errorPaths(p bindings) ([]bool, bool) {
	some, all := false, true
	seen := walkBlocks(key.fn, nil, func(last ssa.Instruction) outcome {
		switch x := last.(type) {
		case *ssa.If:
			return branchOutcome(p.decide(x))
		case *ssa.Return:
			some = true
			all = all && p.atReturn(x, key.slot).NonNil
		}

		return either
	})

	return seen, some && all
}

// For a fresh decode target, a missing key leaves its field at zero.
// We need no assumptions about whether decoding or an earlier validation
// succeeds. Only use this fact when every normal return is still an error.
func (key returnSlot) missingField(site *ssa.Call, t tableRows, lookup Lookup) rejection {
	for _, ins := range key.fn.Blocks[0].Instrs {
		call, ok := ins.(*ssa.Call)
		if !ok || len(call.Call.Args) != 2 {
			continue
		}

		record := decodeTarget(call)
		if record == nil {
			continue
		}

		path := inputPath{site}

		source := path.decodeSource(call, lookup)
		if source == nil {
			continue
		}

		objects := t.jsonObjects(source)
		if len(objects) == 0 {
			continue
		}

		if hit := key.checkMissing(record, objects); hit.at != nil {
			return hit
		}
	}

	return rejection{}
}

type jsonObject struct {
	row  int
	keys map[string]json.RawMessage
}

func (t tableRows) jsonObjects(source ssa.Value) []jsonObject {
	var out []jsonObject

	for i := range max(1, len(t.values)) {
		row := 0
		p := newBindings(nil)

		if len(t.values) > 0 {
			row = i + 1
			t.bind(&p, row)
		}

		body, ok := p.get(source).text()
		if !ok {
			continue
		}

		var keys map[string]json.RawMessage
		if json.Unmarshal([]byte(body), &keys) == nil && keys != nil {
			out = append(out, jsonObject{row, keys})
		}
	}

	return out
}

func (obj jsonObject) missing(field, tag string) bool {
	for key := range obj.keys {
		// Also exclude the default name. An invalid tag can revert to it.
		if strings.EqualFold(field, key) || strings.EqualFold(tag, key) {
			return false
		}
	}

	return true
}

func decodeTarget(call *ssa.Call) *ssa.Alloc {
	box, ok := call.Call.Args[1].(*ssa.MakeInterface)
	if !ok || !soleUse(box, call) {
		return nil
	}

	target, ok := box.X.(*ssa.Alloc)
	if !ok {
		return nil
	}

	if !plainJSONStruct(target.Type()) {
		return nil
	}

	for _, ref := range *target.Referrers() {
		switch ref.(type) {
		case *ssa.FieldAddr, *ssa.UnOp:
		default:
			if ref != box {
				return nil
			}
		}
	}

	return target
}

func plainJSONStruct(typ types.Type) bool {
	st, ok := typ.Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct)
	if !ok || st.NumFields() > collectionLimit {
		return false
	}

	for _, name := range []string{"UnmarshalJSONFrom", "UnmarshalJSON", "UnmarshalText"} {
		if obj, _, _ := types.LookupFieldOrMethod(typ, true, nil, name); obj != nil {
			return false
		}
	}

	for field := range st.Fields() {
		if field.Embedded() {
			return false
		}
	}

	return true
}

func (key returnSlot) checkMissing(target *ssa.Alloc, objects []jsonObject) rejection {
	st := target.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct)
	for i := range st.NumFields() {
		f := st.Field(i)
		if _, ok := f.Type().Underlying().(*types.Basic); !ok || !f.Exported() {
			continue
		}

		raw := reflect.StructTag(st.Tag(i)).Get("json")

		tag, _, _ := strings.Cut(raw, ",")
		if tag == "-" || strings.Contains(raw, "'") {
			continue
		}

		var rows []int

		for _, obj := range objects {
			if obj.missing(f.Name(), tag) {
				rows = append(rows, obj.row)
			}
		}

		if len(rows) == 0 {
			continue
		}

		p := newBindings(nil)
		if !p.zeroReads(target, i, f.Type()) {
			continue
		}

		at := key.missedError(p)
		if at == nil {
			continue
		}

		where := "The input"
		if rows[0] > 0 {
			where = fmt.Sprintf("Source rows %v", rows)
		}

		return rejection{at: at, rows: rows, reason: where + " without field " + f.Name()}
	}

	return rejection{}
}

func (p bindings) zeroReads(target *ssa.Alloc, index int, t types.Type) bool {
	for _, ref := range *target.Referrers() {
		a, ok := ref.(*ssa.FieldAddr)
		if !ok || a.Field != index {
			continue
		}

		if !onlyLoads(a) {
			return false
		}

		for _, read := range *a.Referrers() {
			p.values[read.(*ssa.UnOp)] = zeroFact(t)
		}
	}

	return len(p.values) != 0
}

// Follow an unaliased reader back to the string supplied by the test.
// Each direct argument transfer consumes a frame. User I/O and unknown
// transforms end the proof, even if their names suggest a JSON parser.
type inputPath []*ssa.Call

func (path inputPath) decodeSource(call *ssa.Call, lookup Lookup) ssa.Value {
	if source := path.jsonSource(call); source != nil {
		return source
	}

	obj := staticFunc(call)
	if obj == nil {
		return nil
	}
	// A deferred close is harmless here. We only follow the input into
	// Decode, without assuming anything about how the helper returns.
	helper := lookup.Stable(obj)
	if helper == nil || len(helper.Params) != 2 || len(helper.Blocks) == 0 {
		return nil
	}

	for _, ins := range helper.Blocks[0].Instrs {
		decode, ok := ins.(*ssa.Call)
		if ok && len(decode.Call.Args) == 2 && decode.Call.Args[1] == helper.Params[1] &&
			soleUse(helper.Params[1], decode) {
			return append(path, call).jsonSource(decode)
		}
	}

	return nil
}

func libraryCall(call *ssa.Call, pkg, name string) bool {
	obj := staticFunc(call)
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == pkg && obj.Name() == name
}

const jsonPackage = "encoding/json"

func (path inputPath) jsonSource(call *ssa.Call) ssa.Value {
	arg := call.Call.Args[0]
	if libraryCall(call, jsonPackage, "Unmarshal") {
		return path.source(arg, call)
	}

	if !libraryCall(call, jsonPackage, "Decode") {
		return nil
	}

	decoder, ok := arg.(*ssa.Call)
	if !ok || !libraryCall(decoder, jsonPackage, "NewDecoder") {
		return nil
	}

	for _, ref := range *decoder.Referrers() {
		if instructionBefore(call, ref) {
			continue
		}

		config, ok := ref.(*ssa.Call)
		if !ok ||
			!libraryCall(config, jsonPackage, "DisallowUnknownFields") &&
				!libraryCall(config, jsonPackage, "UseNumber") {
			return nil
		}
	}

	return path.source(decoder.Call.Args[0], decoder)
}

func (path inputPath) source(v ssa.Value, use ssa.Instruction) ssa.Value {
	for range collectionLimit {
		if v == nil {
			return nil
		}

		if types.Identical(v.Type(), types.Typ[types.String]) {
			if _, param := v.(*ssa.Parameter); !param || len(path) == 0 {
				return v
			}
		} else if !freshForUse(v, use) {
			return nil
		}

		arg, ok := v.(*ssa.Parameter)
		if !ok {
			v, use = readerOrigin(v, use)
			continue
		}

		if len(path) == 0 {
			return nil
		}

		site := path[len(path)-1]
		path = path[:len(path)-1]

		i := slices.Index(arg.Parent().Params, arg)
		if i < 0 || i >= len(site.Call.Args) {
			return nil
		}

		v, use = site.Call.Args[i], site
	}

	return nil
}

// A single SSA use may execute repeatedly. A reader constructed outside
// a loop can have a different position on the next iteration.
func freshForUse(v ssa.Value, use ssa.Instruction) bool {
	if op, ok := v.(ssa.Instruction); ok && op.Block() != use.Block() {
		return false
	}

	_, local := v.(*ssa.Alloc)

	return local || soleUse(v, use)
}

func readerOrigin(v ssa.Value, use ssa.Instruction) (ssa.Value, ssa.Instruction) {
	switch x := v.(type) {
	case *ssa.MakeInterface:
		return x.X, x
	case *ssa.ChangeInterface:
		return x.X, x
	case *ssa.Convert:
		if types.Identical(x.Type(), types.NewSlice(types.Typ[types.Byte])) &&
			types.Identical(x.X.Type(), types.Typ[types.String]) {
			return x.X, x
		}
	case *ssa.Call:
		return readerArgument(x), x
	case *ssa.UnOp:
		return readerLoad(x)
	case *ssa.Alloc:
		return limitedSource(x, use)
	}

	return nil, nil
}

func readerArgument(call *ssa.Call) ssa.Value {
	switch {
	case libraryCall(call, "strings", "NewReader"), libraryCall(call, "bytes", "NewReader"):
		return call.Call.Args[0]
	case libraryCall(call, "net/http/httptest", "NewRequest"):
		return call.Call.Args[2]
	}

	return nil
}

func readerLoad(load *ssa.UnOp) (ssa.Value, ssa.Instruction) {
	if load.Op != token.MUL {
		return nil, nil
	}

	switch addr := load.X.(type) {
	case *ssa.FieldAddr:
		if !soleUse(addr, load) || !pointerTo(addr.X, "net/http", "Request") {
			return nil, nil
		}

		if fieldName(addr) == "Body" {
			return addr.X, addr
		}
	case *ssa.Alloc:
		return capturedSource(addr, load)
	}

	return nil, nil
}

func pointerTo(v ssa.Value, pkg, name string) bool {
	ptr, ok := v.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}

	typ, ok := types.Unalias(ptr.Elem()).(*types.Named)

	return ok && typ.Obj().Pkg() != nil && typ.Obj().Pkg().Path() == pkg && typ.Obj().Name() == name
}

// Both address owners have already been checked against the library type.
func fieldName(addr *ssa.FieldAddr) string {
	st := addr.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct)
	return st.Field(addr.Field).Name()
}

// Closing the body in a deferred closure does not affect an earlier
// decode. Any other use of the local pointer can change the input.
func capturedSource(a *ssa.Alloc, load *ssa.UnOp) (ssa.Value, ssa.Instruction) {
	var init *ssa.Store

	for _, ref := range *a.Referrers() {
		if ref == load {
			continue
		}

		switch x := ref.(type) {
		case *ssa.Store:
			if x.Addr != a || init != nil || !instructionBefore(x, load) {
				return nil, nil
			}

			init = x
		case *ssa.MakeClosure:
			if !onlyDeferred(x) {
				return nil, nil
			}
		default:
			return nil, nil
		}
	}

	if init == nil {
		return nil, nil
	}

	return init.Val, init
}

func onlyDeferred(c *ssa.MakeClosure) bool {
	refs := c.Referrers()
	if refs == nil || len(*refs) != 1 {
		return false
	}

	_, ok := (*refs)[0].(*ssa.Defer)

	return ok
}

func limitedSource(a *ssa.Alloc, use ssa.Instruction) (ssa.Value, ssa.Instruction) {
	if !pointerTo(a, "io", "LimitedReader") {
		return nil, nil
	}

	var init *ssa.Store

	for _, ref := range *a.Referrers() {
		if ref == use {
			continue
		}

		field, ok := ref.(*ssa.FieldAddr)
		if !ok {
			return nil, nil
		}

		st, ok := fieldStore(field)
		if !ok {
			return nil, nil
		}

		if fieldName(field) == "R" {
			// A second load of R can consume an arbitrary prefix.
			if st == nil || !soleUse(field, st) || init != nil || !instructionBefore(st, use) {
				return nil, nil
			}

			init = st
		}
	}

	if init == nil {
		return nil, nil
	}

	return init.Val, init
}

func onlyLoads(addr ssa.Value) bool {
	for _, ref := range *addr.Referrers() {
		if op, ok := ref.(*ssa.UnOp); !ok || op.Op != token.MUL {
			return false
		}
	}

	return true
}
