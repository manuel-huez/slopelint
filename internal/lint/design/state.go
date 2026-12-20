package design

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// A successful assertion tells us which values a consumer handles. Only
// writes tell us which values are supplied. Keep those observations separate
// even when all known writers and readers agree.
type stateSlot struct {
	key      string
	readers  map[*function][]*ssa.TypeAssert
	variants typeutil.Map
	tests    []observe.Span
	open     bool
}

func (d *index) stateReaders() map[string]*stateSlot {
	slots := make(map[string]*stateSlot)
	d.calls = make(map[string]*invocation)
	d.stateStores = make(map[string][]*ssa.Store)

	for _, owner := range d.functions {
		for _, block := range owner.routine.Function.Blocks {
			for _, ins := range block.Instrs {
				if store, ok := ins.(*ssa.Store); ok {
					d.stateStore(store)
					continue
				}

				if call, ok := ins.(ssa.CallInstruction); ok && call.Common().IsInvoke() {
					d.invoke(owner, call)
					continue
				}

				check, ok := ins.(*ssa.TypeAssert)
				if !ok || !check.Pos().IsValid() || types.IsInterface(check.AssertedType) {
					continue
				}

				for field := range d.stateSources(check.X).fields {
					slot := slots[field]
					if slot == nil {
						slot = &stateSlot{
							key:     field,
							readers: make(map[*function][]*ssa.TypeAssert),
						}
						slots[field] = slot
					}

					slot.readers[owner] = append(slot.readers[owner], check)
				}
			}
		}
	}

	return slots
}

func (d *index) narrowStates() []edit {
	slots := d.stateReaders()
	methods := make(map[string]*observe.Routine)

	for _, s := range slots {
		if len(s.readers) <= 1 {
			continue
		}

		for owner := range s.readers {
			if owner.fn.Recv != nil && !owner.routine.TargetDependent {
				methods[owner.key] = &owner.routine
			}
		}
	}

	if len(methods) > 0 {
		production := make([]*observe.Routine, 0, len(d.functions))
		for _, owner := range d.functions {
			production = append(production, &owner.routine)
		}

		d.dispatch = d.program.Scenarios.Dispatched(methods, production)
	}

	var out []edit

	for _, key := range slices.Sorted(maps.Keys(slots)) {
		slot := slots[key]

		decl, ok := d.fields[key]
		if !ok || len(slot.readers) < 2 {
			continue
		}

		d.stateWriters(key, slot, make(map[string]bool))

		if edit, ok := slot.proposal(d, decl); ok {
			out = append(out, edit)
		}
	}

	return out
}

// A store of a parameter or a merged value has no concrete type at
// the assignment. Keep its evaluated SSA value, not its source spelling.
func (d *index) stateStore(store *ssa.Store) {
	addr, ok := store.Addr.(*ssa.FieldAddr)
	if !ok || !addr.Pos().IsValid() || !types.IsInterface(store.Val.Type()) {
		return
	}

	switch store.Val.(type) {
	case *ssa.Parameter, *ssa.Phi, *ssa.ChangeInterface:
		if key := deadcode.FieldKey(addr.X.Type(), []int{addr.Field}); key != "" {
			d.stateStores[key] = append(d.stateStores[key], store)
		}
	}
}

type stateOrigin struct {
	value ssa.Value
	site  *observe.CallSite
}

type stateOrigins struct {
	fields   map[string]bool
	concrete []stateOrigin
}

// Follow interface copies and actual arguments back to named fields or
// a concrete input. This identifies possible suppliers, never a proof
// that one particular write reaches a switch.
func (d *index) stateSources(start ssa.Value) stateOrigins {
	var sources stateOrigins

	seen := make(map[ssa.Value]bool)
	stack := []stateOrigin{{value: start}}

	for len(stack) > 0 {
		last := len(stack) - 1
		current := stack[last]
		stack = stack[:last]

		value := current.value
		if seen[value] {
			continue
		}

		seen[value] = true
		if key := stateField(value); key != "" {
			if sources.fields == nil {
				sources.fields = make(map[string]bool)
			}

			sources.fields[key] = true

			continue
		}

		switch x := value.(type) {
		case *ssa.ChangeInterface:
			stack = append(stack, stateOrigin{x.X, current.site})
		case *ssa.Phi:
			for _, edge := range x.Edges {
				stack = append(stack, stateOrigin{edge, current.site})
			}
		case *ssa.Parameter:
			stack = d.appendInputs(stack, x)
		case *ssa.MakeInterface:
			if !types.IsInterface(x.X.Type()) {
				sources.concrete = append(sources.concrete, stateOrigin{x.X, current.site})
			}
		}
	}

	return sources
}

func stateField(value ssa.Value) string {
	switch x := value.(type) {
	case *ssa.Field:
		return deadcode.FieldKey(x.X.Type(), []int{x.Field})
	case *ssa.UnOp:
		if addr, ok := x.X.(*ssa.FieldAddr); ok && x.Op == token.MUL {
			return deadcode.FieldKey(addr.X.Type(), []int{addr.Field})
		}
	}

	return ""
}

func (d *index) appendInputs(stack []stateOrigin, param *ssa.Parameter) []stateOrigin {
	fn := param.Parent()
	if target := d.byFunc[fn]; target != nil {
		i := slices.Index(fn.Params, param)

		for j := range target.routine.Calls {
			site := &target.routine.Calls[j]
			if site.Production && !site.Test && !site.TargetDependent && i >= 0 &&
				len(fn.Params) == len(site.Call.Call.Args) {
				stack = append(stack, stateOrigin{site.Call.Call.Args[i], site})
			}
		}
	}

	return stack
}

func (d *index) stateWriters(key string, slot *stateSlot, seen map[string]bool) {
	if seen[key] {
		return
	}

	seen[key] = true
	f, ok := d.fields[key]

	slot.open = slot.open || f.Indirect || !ok
	for _, site := range f.Sites {
		if site.Test {
			slot.addTest(site)
			continue
		}

		if site.Value == nil {
			slot.open = true
			continue
		}

		if src := copiedField(site); src != "" {
			d.stateWriters(src, slot, seen)
			continue
		}

		slot.addWrite(d.declarations, site, site.Value)
	}

	for _, store := range d.stateStores[key] {
		sources := d.stateSources(store.Val)
		for field := range sources.fields {
			d.stateWriters(field, slot, seen)
		}

		slot.supplied(d.declarations, store, sources.concrete)
	}
}

func (s *stateSlot) supplied(d *declarations, store *ssa.Store, inputs []stateOrigin) {
	owner := d.byFunc[store.Parent()]
	at := store.Addr.Pos()
	write := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), at, at+1)

	for _, input := range inputs {
		v := s.write(d, input.value.Type(), write)
		if site := input.site; site != nil && site.Call.Pos().IsValid() {
			pos := site.Call.Pos()
			name := observe.Enclosing(site.Call.Parent()).Name()
			v.Inputs = append(v.Inputs, observe.Lines(nil).Add(site.Files, name, pos, pos+1))
		}
	}
}

func copiedField(site deadcode.Write) string {
	sel, ok := ast.Unparen(site.Value).(*ast.SelectorExpr)
	if !ok {
		return ""
	}

	info := site.Pkg.TypesInfo

	s := info.Selections[sel]
	if s == nil || s.Kind() != types.FieldVal || !types.IsInterface(info.TypeOf(sel)) {
		return ""
	}

	return deadcode.FieldKey(s.Recv(), s.Index())
}

func (s *stateSlot) addTest(site deadcode.Write) {
	var n ast.Node = site.Value
	if site.Selector != nil {
		n = site.Selector
	}

	if n != nil {
		s.tests = append(s.tests, spanOf(site.Pkg, n, site.Caller))
	}
}

func (s *stateSlot) addWrite(d *declarations, site deadcode.Write, value ast.Expr) {
	info := site.Pkg.TypesInfo
	raw := ast.Unparen(value)

	// A conversion to an interface keeps the dynamic type of its operand.
	for {
		call, ok := raw.(*ast.CallExpr)
		if !ok || !info.Types[call.Fun].IsType() || !types.IsInterface(info.TypeOf(call)) {
			break
		}

		raw = ast.Unparen(call.Args[0])
	}

	t := info.TypeOf(raw)
	if t == nil || types.IsInterface(t) || info.Types[raw].IsNil() {
		s.open = true
		return
	}

	s.write(d, t, spanOf(site.Pkg, value, site.Caller))
}

func (s *stateSlot) write(d *declarations, t types.Type, write observe.Span) *observe.StateVariant {
	typ := d.stateType(types.Default(t))

	variant, _ := s.variants.At(typ).(*observe.StateVariant)
	if variant == nil {
		variant = &observe.StateVariant{Type: stateTypeName(typ)}
		s.variants.Set(typ, variant)
	}

	variant.Writes = append(variant.Writes, write)

	return variant
}

// The typeutil map checks Go type identity, including nested aliases
// and local declarations. Resolve copied package identities before lookup.
func (d *declarations) stateType(t types.Type) types.Type {
	raw := types.Unalias(t)
	switch x := raw.(type) {
	case *types.Pointer:
		return types.NewPointer(d.stateType(x.Elem()))
	case *types.Slice:
		return types.NewSlice(d.stateType(x.Elem()))
	case *types.Array:
		return types.NewArray(d.stateType(x.Elem()), x.Len())
	case *types.Map:
		return types.NewMap(d.stateType(x.Key()), d.stateType(x.Elem()))
	case *types.Chan:
		return types.NewChan(x.Dir(), d.stateType(x.Elem()))
	case *types.Named:
		return d.named(x)
	}

	return raw
}
func stateTypeName(t types.Type) string { return types.TypeString(types.Unalias(t), nil) }

func (s *stateSlot) acceptedTypes(d *declarations) int {
	consumers := 0

	for owner, checks := range s.readers {
		matched := false

		for _, check := range checks {
			v, _ := s.variants.At(d.stateType(check.AssertedType)).(*observe.StateVariant)
			if v == nil {
				continue
			}

			pos := check.Pos()
			span := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), pos, pos+1)
			v.Accepts = append(v.Accepts, span)
			matched = true
		}

		if matched {
			consumers++
		}
	}

	return consumers
}

func (s *stateSlot) proposal(d *index, decl deadcode.Field) (edit, bool) {
	p := observe.Refactoring{
		Kind: NarrowState, Target: spanOf(decl.Pkg, decl.Node, decl.Name),
		Tests: s.tests,
	}
	covered := 0

	consumers := s.acceptedTypes(d.declarations)
	if consumers <= 1 {
		return edit{}, false
	}

	s.variants.Iterate(func(_ types.Type, item any) {
		v := item.(*observe.StateVariant)
		if len(v.Accepts) > 0 {
			covered++
		}

		slices.SortFunc(v.Accepts, bySource)
		slices.SortFunc(v.Writes, bySource)
		v.Writes = slices.Compact(v.Writes)
		slices.SortFunc(v.Inputs, bySource)
		v.Inputs = slices.Compact(v.Inputs)
		p.Variants = append(p.Variants, *v)
	})
	slices.SortFunc(p.Variants, func(a, b observe.StateVariant) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), bySource(a.Writes[0], b.Writes[0]))
	})

	s.routes(d, &p, decl.Owner)
	slices.SortFunc(p.Tests, bySource)
	p.Action = fmt.Sprintf(
		"%s carries %d observed concrete types. Assertions in %d functions match %d of them. Consider typed variants",
		decl.Name,
		len(p.Variants),
		consumers,
		covered,
	)

	for _, family := range p.Families {
		p.Steps = append(
			p.Steps,
			fmt.Sprintf(
				"%d of %d matching implementations of %s check the field. Review %d lines of fallback behavior before changing dispatch.",
				family.Consumers,
				len(family.Implementations),
				family.Method,
				family.FallbackLines,
			),
		)
	}

	p.Limits = append(
		p.Limits,
		"Matching types do not prove which writes reach each consumer. Check zero values and indirect writes.",
	)
	if slices.ContainsFunc(
		p.Routes,
		func(r observe.StateRoute) bool { return len(r.Transitions) > 0 },
	) {
		p.Limits = append(
			p.Limits,
			"Transitions trace possible writes into returned data. They do not prove which caller consumes it, or that a queue delivers it.",
		)
	}

	if s.open {
		p.Limits = append(
			p.Limits,
			"Some assignments, aliases or nil values have no resolved concrete type.",
		)
	}

	return edit{pkg: decl.Pkg, pos: decl.Pos, plan: p}, true
}

func bySource(a, b observe.Span) int {
	return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(a.Name, b.Name))
}
