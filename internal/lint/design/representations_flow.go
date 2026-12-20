package design

import (
	"go/ast"
	"go/token"
	"go/types"
	"iter"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"golang.org/x/tools/go/ssa"
)

// Slots identify the actual argument and field, independent of spelling,
// literal order and local variable names. Zero means no known origin.
type recordSlot struct {
	arg, field int
}

type recordFlow map[ssa.Value][]recordSlot

// Summarize only straight-line copies into fresh storage. A branch, an
// escaping address or even an unused effect disqualifies the whole helper.
type recordCopies struct {
	*declarations
	results map[*function][]recordSlot
}

func (r *recordCopies) summarize(owner *function) []recordSlot {
	if owner == nil || owner.routine.TargetDependent {
		return nil
	}

	if result, seen := r.results[owner]; seen {
		return result
	}

	// Recursion cannot establish a copy.
	r.results[owner] = nil

	fn := owner.routine.Function
	if len(fn.Blocks) != 1 || fn.Signature.Results().Len() != 1 {
		return nil
	}

	values := make(recordFlow)
	for i, arg := range fn.Params {
		slots := make([]recordSlot, recordWidth(arg.Type()))
		for j := range slots {
			slots[j] = recordSlot{arg: i + 1, field: j}
		}

		values[arg] = slots
	}

	for _, ins := range fn.Blocks[0].Instrs {
		if ret, ok := ins.(*ssa.Return); ok {
			result := values[ret.Results[0]]
			if slices.Contains(result, recordSlot{}) {
				return nil
			}

			r.results[owner] = result

			return result
		}

		if !r.transfer(values, ins) {
			return nil
		}
	}

	return nil
}

func recordWidth(typ types.Type) int {
	if st, ok := typ.Underlying().(*types.Struct); ok {
		return st.NumFields()
	}

	return 1
}

func (r *recordCopies) transfer(values recordFlow, ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.DebugRef:
		return true
	case *ssa.Field:
		if ins.Field >= len(values[ins.X]) {
			return false
		}

		values[ins] = []recordSlot{values[ins.X][ins.Field]}
	case *ssa.ChangeType:
		if _, ok := ins.Type().Underlying().(*types.Struct); !ok {
			return false
		}

		values[ins] = values[ins.X]
	case *ssa.Call:
		fn := r.byFunc[r.program.Scenarios.Callee(ins)]
		values[ins] = values.apply(r.summarize(fn), ins.Call.Args)

		return len(values[ins]) != 0
	default:
		return values.local(ins)
	}

	return true
}

// Only field addresses into local allocations are modeled. Dereferencing
// an argument could panic or observe an alias.
func (values recordFlow) local(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.Alloc:
		if ins.Heap {
			return false
		}

		values[ins] = make([]recordSlot, recordWidth(ins.Type().(*types.Pointer).Elem()))
	case *ssa.FieldAddr:
		if _, local := ins.X.(*ssa.Alloc); !local {
			return false
		}

		values[ins] = values[ins.X][ins.Field : ins.Field+1]
	case *ssa.Store:
		return values.store(ins)
	case *ssa.UnOp:
		if ins.Op != token.MUL || !localAddress(ins.X) {
			return false
		}

		values[ins] = slices.Clone(values[ins.X])
	default:
		return false
	}

	return true
}

func localAddress(value ssa.Value) bool {
	switch value.(type) {
	case *ssa.Alloc, *ssa.FieldAddr:
		return true
	}

	return false
}

func (values recordFlow) store(ins *ssa.Store) bool {
	dst, src := values[ins.Addr], values[ins.Val]
	if !localAddress(ins.Addr) || len(src) == 0 || len(dst) != len(src) {
		return false
	}

	copy(dst, src)

	return true
}

func (values recordFlow) apply(summary []recordSlot, args []ssa.Value) []recordSlot {
	out := make([]recordSlot, len(summary))
	for i, slot := range summary {
		if slot.arg > len(args) {
			return nil
		}

		arg := values[args[slot.arg-1]]
		if slot.field >= len(arg) {
			return nil
		}

		out[i] = arg[slot.field]
	}

	return out
}

type recordCopy struct {
	instance *ast.CompositeLit
	fn       *function
	from, to *types.Named
	slots    []recordSlot
}

func plainRecord(name *types.Named) *types.Named {
	if name == nil || !astutil.PackageType(name) || name.TypeParams().Len() != 0 {
		return nil
	}

	st, ok := name.Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 {
		return nil
	}

	for i := range st.NumFields() {
		field := st.Field(i)
		if field.Embedded() || field.Name() == "_" || st.Tag(i) != "" {
			return nil
		}
	}

	return name
}

// A projection may intentionally hide data. Require a permutation, not
// merely a type-compatible source for each field that happens to be read.
func (r *recordCopies) mapping(owner *function) *recordCopy {
	fn := owner.routine.Function
	if len(fn.Params) != 1 || fn.Signature.Results().Len() != 1 {
		return nil
	}

	from := plainRecord(r.Named(fn.Params[0].Type()))

	to := plainRecord(r.Named(fn.Signature.Results().At(0).Type()))
	if from == nil || to == nil || from == to || recordWidth(from) != recordWidth(to) {
		return nil
	}

	return recordMapping(owner, from, to, r.summarize(owner))
}

func recordMapping(owner *function, from, to *types.Named, slots []recordSlot) *recordCopy {
	if len(slots) != recordWidth(to) {
		return nil
	}

	input, output := from.Underlying().(*types.Struct), to.Underlying().(*types.Struct)
	seen := make([]bool, input.NumFields())

	for i, slot := range slots {
		if slot.arg != 1 || slot.field >= input.NumFields() || seen[slot.field] ||
			!types.Identical(input.Field(slot.field).Type(), output.Field(i).Type()) {
			return nil
		}

		seen[slot.field] = true
	}

	// A local projection must not add copies of locks, mutable
	// aggregates or other values with an unknown copying contract.
	for i, used := range seen {
		if _, basic := input.Field(i).Type().Underlying().(*types.Basic); !used && !basic {
			return nil
		}
	}

	return &recordCopy{fn: owner, from: from, to: to, slots: slots}
}

func (m *recordCopy) projection() bool {
	return recordWidth(m.from) != len(m.slots)
}

// A call boundary is optional. Reuse the same field mapping for a
// literal at a use site, but leave its enclosing function intact.
func (r *recordCopies) copies(functions []*function) iter.Seq[*recordCopy] {
	return func(yield func(*recordCopy) bool) {
		for _, owner := range functions {
			if m := r.mapping(owner); m != nil {
				if !yield(m) {
					return
				}

				continue
			}

			for node := range ast.Preorder(owner.fn.Body) {
				if lit, ok := node.(*ast.CompositeLit); ok {
					if m := r.literal(owner, lit); m != nil && !yield(m) {
						return
					}
				}
			}
		}
	}
}

// A stable value name is essential. Two evaluations of a getter or
// dereferencing a pointer can change the result or have side effects.
func (r *recordCopies) literal(owner *function, lit *ast.CompositeLit) *recordCopy {
	if lit.Type == nil {
		return nil
	}

	info := owner.routine.Info

	to := plainRecord(r.Named(info.TypeOf(lit)))
	if to == nil || len(lit.Elts) != recordWidth(to) {
		return nil
	}

	output := to.Underlying().(*types.Struct)

	base, slots := literalSource(info, lit, output)
	if base == nil {
		return nil
	}

	from := plainRecord(r.Named(base.Type()))
	if from == nil || from == to {
		return nil
	}

	m := recordMapping(owner, from, to, slots)
	if m != nil && m.projection() && !owner.privateReads(base) {
		return nil
	}

	if m != nil {
		m.instance = lit
	}

	return m
}

func literalSource(
	info *types.Info,
	lit *ast.CompositeLit,
	output *types.Struct,
) (*types.Var, []recordSlot) {
	slots := make([]recordSlot, output.NumFields())

	indexes := make(map[*types.Var]int, len(slots))
	for i := range slots {
		indexes[output.Field(i)] = i
	}

	var base *types.Var

	deadcode.LiteralFields(lit, output, func(value ast.Expr, field *types.Var, _ string) {
		source, i := recordInput(info, value)
		if source == nil || base != nil && base != source {
			return
		}

		base = source

		if dst, ok := indexes[field]; ok {
			slots[dst] = recordSlot{arg: 1, field: i}
		}
	})

	return base, slots
}

func recordInput(info *types.Info, value ast.Expr) (*types.Var, int) {
	sel, ok := ast.Unparen(value).(*ast.SelectorExpr)
	if !ok {
		return nil, 0
	}

	id, ok := ast.Unparen(sel.X).(*ast.Ident)

	s := info.Selections[sel]
	if !ok || s == nil || s.Kind() != types.FieldVal || s.Indirect() || len(s.Index()) != 1 {
		return nil, 0
	}

	v, _ := info.Uses[id].(*types.Var)
	if v == nil || v.Pkg() == nil || v.Parent() == v.Pkg().Scope() {
		return nil, 0
	}

	return v, s.Index()[0]
}

// Reading a whole record can race with a write to an omitted field.
// Require a local with only read-only field selections, including uses
// outside the candidate literal. Captures and addresses fail this test.
func (owner *function) privateReads(base *types.Var) bool {
	info := owner.routine.Info
	safe := true

	ast.PreorderStack(owner.fn.Body, nil, func(node ast.Node, stack []ast.Node) bool {
		id, ok := node.(*ast.Ident)
		if !ok || info.Uses[id] != base {
			return safe
		}

		last := len(stack) - 1

		sel, ok := stack[last].(*ast.SelectorExpr)
		if !ok || sel.X != id || info.Selections[sel] == nil ||
			info.Selections[sel].Kind() != types.FieldVal ||
			!deadcode.ReadOnlyField(info, sel, stack[:last]) {
			safe = false
			return false
		}

		for _, n := range stack {
			if f, closure := n.(*ast.FuncLit); closure && base.Pos() < f.Pos() {
				safe = false
			}
		}

		return safe
	})

	return safe
}
