package design

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// A successful assertion tells us which values a consumer handles. Only
// writes tell us which values are supplied. Keep those observations separate
// even when all known writers and readers agree.
type stateSlot struct {
	readers  map[*function][]*ssa.TypeAssert
	variants typeutil.Map
	tests    []observe.Span
	open     bool
}

func (d *index) stateReaders() map[string]*stateSlot {
	slots := make(map[string]*stateSlot)
	d.stateStores = make(map[string][]*ssa.Store)

	for _, owner := range d.functions {
		for _, block := range owner.routine.Function.Blocks {
			for _, ins := range block.Instrs {
				switch x := ins.(type) {
				case *ssa.Store:
					d.stateStore(x)
				case ssa.CallInstruction:
					d.instance(owner, x)
				case *ssa.TypeAssert:
					d.stateReader(slots, owner, x)
				}
			}
		}
	}

	return slots
}

func (d *index) stateReader(slots map[string]*stateSlot, owner *function, check *ssa.TypeAssert) {
	if !check.Pos().IsValid() || types.IsInterface(check.AssertedType) ||
		!astutil.StateShape(check.AssertedType, false) {
		return
	}

	for field := range d.stateSources(check.X, check.Block()).fields {
		slot := slots[field]
		if slot == nil {
			slot = &stateSlot{readers: make(map[*function][]*ssa.TypeAssert)}
			slots[field] = slot
		}

		slot.readers[owner] = append(slot.readers[owner], check)
	}
}

func (d *index) narrowStates() {
	slots := d.stateReaders()
	methods := make(map[string]*observe.Routine)

	for _, s := range slots {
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

	for _, key := range slices.Sorted(maps.Keys(slots)) {
		slot := slots[key]

		decl, ok := d.program.Field(key)
		if !ok {
			continue
		}

		if len(slot.readers) > 1 {
			slot.writers(d, key, decl, make(map[string]bool))
		}

		slot.check(d, decl)
	}
}

// A store of a parameter or a merged value has no concrete type at
// the assignment. Keep its evaluated SSA value, not its source spelling.
func (d *index) stateStore(store *ssa.Store) {
	addr, ok := store.Addr.(*ssa.FieldAddr)
	if !ok || !addr.Pos().IsValid() || !types.IsInterface(store.Val.Type()) {
		return
	}

	switch store.Val.(type) {
	case *ssa.Parameter, *ssa.Phi, *ssa.ChangeInterface, *ssa.Extract, *ssa.Call:
		if key := deadcode.FieldKey(addr.X.Type(), []int{addr.Field}); key != "" {
			d.stateStores[key] = append(d.stateStores[key], store)
		}
	}
}

type stateOrigin struct {
	value ssa.Value
	block *ssa.BasicBlock
	next  *ssa.BasicBlock // Required outgoing edge when the use is a phi input.
	site  *observe.CallSite
}

type stateSupply struct {
	typ  types.Type
	site *observe.CallSite
	exit *ssa.BasicBlock
}

type stateOrigins struct {
	fields   map[string]bool
	concrete []stateSupply
	results  []stateOrigin
}

// Follow interface copies and actual arguments back to named fields or
// a concrete input. This identifies possible suppliers, never a proof
// that one particular write reaches a switch.
func (d *index) stateSources(start ssa.Value, use *ssa.BasicBlock) stateOrigins {
	var sources stateOrigins

	seen := make(map[stateOrigin]bool)

	stack := []stateOrigin{{value: start, block: use}}
	for len(stack) > 0 {
		last := len(stack) - 1
		current := stack[last]
		stack = stack[:last]

		if seen[current] {
			continue
		}

		seen[current] = true
		if key := stateField(current.value); key != "" {
			if sources.fields == nil {
				sources.fields = make(map[string]bool)
			}

			sources.fields[key] = true

			continue
		}

		stack = sources.follow(d, current, stack)
	}

	return sources
}

func (s *stateOrigins) follow(
	d *index,
	input stateOrigin,
	stack []stateOrigin,
) []stateOrigin {
	switch x := input.value.(type) {
	case *ssa.ChangeInterface:
		input.value = x.X
		stack = append(stack, input)
	case *ssa.Phi:
		for i, edge := range x.Edges {
			stack = append(stack, stateOrigin{edge, x.Block().Preds[i], x.Block(), input.site})
		}
	case *ssa.Parameter:
		stack = d.appendInputs(stack, x)
	case *ssa.MakeInterface:
		if !types.IsInterface(x.X.Type()) {
			s.concrete = append(s.concrete, stateSupply{typ: x.X.Type(), site: input.site})
		}
	case *ssa.UnOp:
		for origin, at := range d.program.Scenarios.CapturedInputs(x) {
			stack = append(stack, stateOrigin{value: origin, block: at, site: input.site})
		}
	case *ssa.Call, *ssa.Extract:
		s.results = append(s.results, input)
	}

	return stack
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

	target := d.byFunc[fn]
	if target == nil {
		return stack
	}

	i := slices.Index(fn.Params, param)

	for j := range target.routine.Calls {
		site := &target.routine.Calls[j]
		if site.Production && !site.Test && !site.TargetDependent && i >= 0 &&
			len(fn.Params) == len(site.Call.Call.Args) {
			stack = append(stack, stateOrigin{
				value: site.Call.Call.Args[i], block: site.Call.Block(), site: site,
			})
		}
	}

	return stack
}

func (slot *stateSlot) writers(d *index, key string, f deadcode.Field, seen map[string]bool) {
	seen[key] = true
	follow := func(src string) {
		if seen[src] {
			return
		}

		origin, ok := d.program.Field(src)
		slot.open = slot.open || !ok
		slot.writers(d, src, origin, seen)
	}

	slot.open = slot.open || f.Indirect
	for _, site := range f.Sites {
		if site.Test {
			if d.report != nil {
				slot.addTest(site)
			}

			continue
		}

		if site.Value == nil {
			slot.open = true
			continue
		}

		if src := copiedField(site); src != "" {
			follow(src)
			continue
		}

		slot.addWrite(d, site)
	}

	for _, store := range d.stateStores[key] {
		sources := d.stateSources(store.Val, store.Block())
		for field := range sources.fields {
			follow(field)
		}

		for _, result := range sources.results {
			sources.returned(d, result)
		}

		slot.supplied(d, store, sources.concrete)
	}
}

func (s *stateSlot) supplied(d *index, store *ssa.Store, inputs []stateSupply) {
	owner := d.byFunc[store.Parent()]
	at := store.Addr.Pos()
	write := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), at, at+1)

	for _, input := range inputs {
		v := s.write(d, input.typ, write)
		if v == nil {
			continue
		}

		if b := input.exit; b != nil {
			at := b.Instrs[len(b.Instrs)-1].Pos()
			if owner := d.byFunc[observe.Enclosing(b.Parent())]; owner != nil && at.IsValid() {
				v.Inputs = append(
					v.Inputs,
					observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), at, at+1),
				)
			}
		}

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

func (s *stateSlot) addWrite(d *index, site deadcode.Write) {
	info := site.Pkg.TypesInfo
	raw := ast.Unparen(site.Value)

	// A conversion to an interface keeps the dynamic type of its operand.
	for {
		call, ok := raw.(*ast.CallExpr)
		if !ok || !info.Types[call.Fun].IsType() || !types.IsInterface(info.TypeOf(call)) {
			break
		}

		raw = ast.Unparen(call.Args[0])
	}

	t := info.TypeOf(raw)
	if site.Func != nil {
		fn, _ := info.Defs[site.Func.Name].(*types.Func)
		if fn != nil &&
			(fn.Signature().TypeParams().Len() > 0 || fn.Signature().RecvTypeParams().Len() > 0) {
			s.genericWrite(d, fn, t, spanOf(site.Pkg, site.Value, site.Caller))
			return
		}
	}

	if t == nil || types.IsInterface(t) || info.Types[raw].IsNil() {
		s.open = true
		return
	}

	s.write(d, t, spanOf(site.Pkg, site.Value, site.Caller))
}

func (s *stateSlot) write(d *index, t types.Type, write observe.Span) *observe.StateVariant {
	if !astutil.StateShape(t, false) {
		s.open = true
		return nil
	}

	typ := d.Canonical(types.Default(t))

	variant, _ := s.variants.At(typ).(*observe.StateVariant)
	if variant == nil {
		variant = new(observe.StateVariant)
		s.variants.Set(typ, variant)
	}

	if d.report == nil {
		return nil
	}

	variant.Writes = append(variant.Writes, write)

	return variant
}

func (s *stateSlot) warning(d *index, field string) string {
	consumers := 0
	covered := make(map[*observe.StateVariant]bool)

	for owner, checks := range s.readers {
		matched := false

		for _, check := range checks {
			v, _ := s.variants.At(d.Canonical(check.AssertedType)).(*observe.StateVariant)
			if v == nil {
				continue
			}

			matched = true
			covered[v] = true

			if d.report != nil {
				pos := check.Pos()
				span := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), pos, pos+1)
				v.Accepts = append(v.Accepts, span)
			}
		}

		if matched {
			consumers++
		}
	}

	if consumers <= 1 {
		return ""
	}

	if s.variants.Len() == 1 {
		return fmt.Sprintf(
			"%d functions check %s for %s. Consider a typed argument",
			consumers, field, stateTypeName(s.variants.Keys()[0]),
		)
	}

	return fmt.Sprintf(
		"%d functions check the type of %s. Their assertions match %d of %d concrete types seen in writes. Consider a typed argument",
		consumers,
		field,
		len(covered),
		s.variants.Len(),
	)
}

func (s *stateSlot) check(d *index, decl deadcode.Field) {
	action := s.warning(d, decl.Name)
	if action != "" {
		d.findings = append(d.findings, deadcode.Finding{
			Kind: NarrowState, Pos: decl.Pos, FSet: decl.Pkg.FSet, Message: action,
		})
	}

	if action == "" || d.report == nil {
		s.routes(d, nil, decl)
		return
	}

	p := observe.Refactoring{
		Kind: NarrowState, Target: spanOf(decl.Pkg, decl.Node, decl.Name), Action: action,
		Position: decl.Pkg.FSet.PositionFor(decl.Pos, false).String(), Tests: s.tests,
	}
	s.variants.Iterate(func(t types.Type, item any) {
		v := item.(*observe.StateVariant)
		v.Type = stateTypeName(t)
		slices.SortFunc(v.Accepts, observe.BySource)
		slices.SortFunc(v.Writes, observe.BySource)
		v.Writes = slices.Compact(v.Writes)
		slices.SortFunc(v.Inputs, observe.BySource)
		v.Inputs = slices.Compact(v.Inputs)
		p.Variants = append(p.Variants, *v)
	})
	slices.SortFunc(p.Variants, func(a, b observe.StateVariant) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), observe.BySource(a.Writes[0], b.Writes[0]))
	})

	s.routes(d, &p, decl)
	slices.SortFunc(p.Tests, observe.BySource)

	if s.open {
		p.Limits = append(
			p.Limits,
			"Some assignments, aliases or nil values have no resolved concrete type.",
		)
	}

	d.report.Refactorings = append(d.report.Refactorings, p)
}
