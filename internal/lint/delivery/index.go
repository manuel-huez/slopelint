package delivery

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

const initializer = "init"

// Index holds the checked program and reusable queue facts.
// The direct-call index deliberately leaves methods called through interfaces
// open. A delivery proof needs the actual invocations as well as bypasses in
// tests, initializers, closures and method values. Index the same checked SSA
// bodies once, including declarations that are not diagnostic candidates.
type Index struct {
	calls  callIndex
	queues map[queueField]queuePlan
	parts  map[projection]*projection
	loops  loopIndex
	astutil.Packages
	fields      map[string][]*ssa.FieldAddr
	globals     map[string][]ssa.Instruction
	initialized map[string]bool
	stops       map[*ssa.BasicBlock]bool
	pointers    map[*types.Named][]ssa.Value
	owners      map[*types.Named]*ownership
}

// callIndex maps a call to its possible declarations, and a declaration
// to every caller that can supply an input. An unresolved use is distinct
// from having no callers.
type callIndex struct {
	invocations map[*ssa.CallCommon][]*ssa.Function
	reflected   bool
	restricted  map[*ssa.Function]bool
	bodies      map[*ssa.Function]body
	defs        map[string]*ssa.Function
	incoming    map[*ssa.Function][]ssa.CallInstruction
	indirect    map[*ssa.Function]ssa.Instruction
	methods     map[string][]*ssa.Function
	boxed       map[types.Type]bool
}

type body struct {
	files *token.FileSet
	test  bool
}

// New indexes inputs and aliases once for all consumers in the repository.
func New(program *deadcode.Program, packages astutil.Packages, prog *ssa.Program) *Index {
	g := &Index{
		calls: callIndex{
			invocations: make(map[*ssa.CallCommon][]*ssa.Function),
			reflected:   program.ReflectedMethods,
			restricted:  make(map[*ssa.Function]bool),
			bodies:      make(map[*ssa.Function]body),
			defs:        make(map[string]*ssa.Function),
			incoming:    make(map[*ssa.Function][]ssa.CallInstruction),
			indirect:    make(map[*ssa.Function]ssa.Instruction),
			methods:     make(map[string][]*ssa.Function),
			boxed:       make(map[types.Type]bool),
		},
		pointers:    make(map[*types.Named][]ssa.Value),
		queues:      make(map[queueField]queuePlan),
		parts:       make(map[projection]*projection),
		loops:       make(loopIndex),
		Packages:    packages,
		fields:      make(map[string][]*ssa.FieldAddr),
		globals:     make(map[string][]ssa.Instruction),
		initialized: make(map[string]bool),
		stops:       make(map[*ssa.BasicBlock]bool),
		owners:      make(map[*types.Named]*ownership),
	}
	for _, owner := range program.Functions {
		if owner.TargetDependent || owner.CompileOnlyUse {
			g.calls.restricted[owner.Function] = true
		}
	}

	var ordered []*ssa.Function

	for _, p := range program.Packages {
		if p == nil || p.TypesPkg == nil || p.TypesInfo == nil {
			continue
		}

		unit := prog.Package(p.TypesPkg)
		if unit == nil {
			continue
		}

		g.calls.declarations(&ordered, unit, p)
	}

	for _, fn := range ordered {
		g.indexBody(fn)
	}

	g.calls.genericBoxes(program)

	return g
}

// A generic body can box T or *T. A method on an instantiated type can
// run through an interface with no concrete call instruction.
func (g *callIndex) genericBoxes(program *deadcode.Program) {
	for _, pkg := range program.Packages {
		if pkg == nil || pkg.TypesInfo == nil {
			continue
		}

		for _, inst := range pkg.TypesInfo.Instances {
			for arg := range inst.TypeArgs.Types() {
				g.boxedType(arg, nil)
			}
		}
	}
}

func (g *callIndex) declarations(ordered *[]*ssa.Function, unit *ssa.Package, p *deadcode.Package) {
	g.declare(ordered, unit.Func(initializer), body{files: p.FSet})

	for test, decls := range [][]ast.Decl{p.ProductionDecls, p.TestDecls} {
		for _, decl := range decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}

			obj, _ := p.TypesInfo.Defs[fd.Name].(*types.Func)
			if obj != nil {
				g.declare(ordered, unit.Prog.FuncValue(obj), body{files: p.FSet, test: test != 0})
			}
		}
	}
}

func (g *callIndex) declare(ordered *[]*ssa.Function, fn *ssa.Function, info body) {
	if fn == nil || g.bodies[fn].files != nil {
		return
	}

	if parent := fn.Parent(); parent != nil && parent.Name() == initializer {
		info.test = info.test || testPosition(info, fn.Pos())
	}

	g.bodies[fn] = info

	*ordered = append(*ordered, fn)
	if obj, ok := fn.Object().(*types.Func); ok && fn.Parent() == nil {
		g.defs[obj.FullName()] = fn
		if obj.Signature().Recv() != nil {
			g.methods[obj.Id()] = append(g.methods[obj.Id()], fn)
		}
	}

	for _, child := range fn.AnonFuncs {
		g.declare(ordered, child, info)
	}
}

func testPosition(b body, pos token.Pos) bool {
	return b.files != nil && strings.HasSuffix(b.files.PositionFor(pos, false).Filename, "_test.go")
}

func (g *callIndex) testSite(at ssa.Instruction) bool {
	fn := at.Parent()
	b := g.bodies[fn]

	return b.test || fn.Name() == initializer && testPosition(b, at.Pos())
}

func (g *Index) indexBody(fn *ssa.Function) {
	for _, v := range fn.Params {
		g.indexPointer(v)
	}

	for _, v := range fn.FreeVars {
		g.indexPointer(v)
	}

	var scratch [8]*ssa.Value

	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			g.instruction(ins)

			if v, ok := ins.(ssa.Value); ok {
				g.indexPointer(v)
			}

			for _, operand := range ins.Operands(scratch[:0]) {
				g.operand(ins, *operand)
			}
		}
	}
}

// A function value can bypass the direct call index. A global location
// may have a separate SSA value in every package that references it.
func (g *Index) operand(ins ssa.Instruction, operand ssa.Value) {
	switch v := operand.(type) {
	case *ssa.Function:
		if c, ok := ins.(ssa.CallInstruction); !ok || c.Common().Value != v ||
			slices.Contains(c.Common().Args, operand) {
			g.calls.nonCall(v, ins)
		}
	case *ssa.Global:
		key := v.String()
		if len(g.globals[key]) == 0 {
			g.indexPointer(v)
		}

		g.globals[key] = append(g.globals[key], ins)
	}
}

func (g *Index) instruction(ins ssa.Instruction) {
	switch x := ins.(type) {
	case ssa.CallInstruction:
		g.calls.indexCall(x)
	case *ssa.FieldAddr:
		key := deadcode.FieldKey(x.X.Type(), []int{x.Field})
		if key != "" {
			g.fields[key] = append(g.fields[key], x)
		}
	case *ssa.MakeInterface:
		g.calls.boxedType(x.X.Type(), x)
	case *ssa.MakeClosure:
		// A bound method adapter carries its receiver in a free variable.
		adapter := x.Fn.(*ssa.Function)
		if adapter.Synthetic != "" && g.calls.bodies[adapter].files == nil {
			g.calls.bodies[adapter] = body{files: g.calls.bodies[x.Parent()].files}
		}
	}
}

func (g *callIndex) indexCall(x ssa.CallInstruction) {
	c := x.Common()
	if c.IsInvoke() {
		for _, target := range g.targets(c) {
			if supports(target, c) {
				g.incoming[target] = append(g.incoming[target], x)
			} else {
				g.indirect[target] = x
			}
		}

		return
	}

	fn := c.StaticCallee()
	if fn == nil {
		return
	}

	if target := g.definition(fn); target != nil {
		g.incoming[target] = append(g.incoming[target], x)
	} else if fn.Synthetic != "" {
		g.nonCall(fn, x)
	}
}

// A wrapper may inherit the handler while overriding its producer. The
// declared handler receiver then no longer identifies the dynamic worker.
func (g *callIndex) boxedType(t types.Type, x ssa.Instruction) {
	if g.boxed[t] {
		return
	}

	g.boxed[t] = true

	original := t
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	} else {
		// The pointer method set includes the promoted value methods.
		original = types.NewPointer(t)
	}

	record, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}

	for field := range record.Fields() {
		if !field.Embedded() {
			continue
		}

		g.promotions(original, x)

		return
	}
}

func (g *callIndex) promotions(t types.Type, x ssa.Instruction) {
	for sel := range types.NewMethodSet(t).Methods() {
		if len(sel.Index()) <= 1 {
			continue
		}

		method := sel.Obj().(*types.Func)
		if target := g.defs[method.Origin().FullName()]; target != nil {
			g.indirect[target] = x
		} else if recv := method.Signature().Recv(); recv != nil && types.IsInterface(recv.Type()) {
			for _, fn := range g.methods[method.Id()] {
				if possibleReceiver(fn.Signature.Recv().Type(), recv.Type()) {
					g.indirect[fn] = x
				}
			}
		}
	}
}

func (g *callIndex) nonCall(fn *ssa.Function, at ssa.Instruction) {
	if target := g.declaration(fn); target != nil {
		g.indirect[target] = at
	}

	if fn.Synthetic == "" {
		return
	}
	// A generated thunk can invoke the method long after capture. Both
	// bound methods and method expressions may use interface dispatch.
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}

			c := call.Common()
			if c.IsInvoke() {
				for _, target := range g.targets(c) {
					g.indirect[target] = at
				}
			} else if target := g.definition(c.StaticCallee()); target != nil {
				g.indirect[target] = at
			}
		}
	}
}

func (g *callIndex) definition(fn *ssa.Function) *ssa.Function {
	target := g.declaration(fn)
	if target == nil || fn == target || fn.Synthetic == "" || fn.Origin() != nil {
		return target
	}

	// A method expression can select an embedded receiver or dereference
	// it. Binding the outer value directly to the declared method would
	// read different fields. Only actual instantiations preserve the
	// parameter mapping when the receiver signature changes.
	// Compare within one type universe. The indexed body can come from
	// a separate package load with a distinct copy of the named type.
	want, have := fn.Object().(*types.Func).Signature().Recv(), fn.Signature.Recv()
	if want != nil && (have == nil || !types.Identical(want.Type(), have.Type())) {
		return nil
	}

	return target
}

func (g *callIndex) declaration(fn *ssa.Function) *ssa.Function {
	if fn == nil || g.bodies[fn].files != nil {
		return fn
	}

	if obj, ok := fn.Object().(*types.Func); ok {
		return g.defs[obj.Origin().FullName()]
	}

	return nil
}

type callSet struct {
	sites   []ssa.CallInstruction
	unknown ssa.Instruction
	reason  string
}

// All proofs that depend on a complete caller list must apply the same
// exclusions, even when tracking only a test helper or a queue reader.
func (g *callIndex) callers(fn *ssa.Function) callSet {
	sites := g.incoming[fn]
	if at, seen := g.indirect[fn]; seen {
		return callSet{sites, at, "indirect or unresolved call"}
	}

	if g.reflected && fn.Signature.Recv() != nil && fn.Object() != nil && fn.Object().Exported() {
		return callSet{sites: sites, reason: "reflection can invoke an exported method"}
	}

	if len(sites) == 0 {
		return callSet{reason: "incomplete call set"}
	}

	return callSet{sites: sites}
}

// A type parameter in an interface method may stand for the exact
// argument type at a call. Exclude only distinct signatures. A potential
// but unverified implementation keeps the caller and result sets open.
func (g *callIndex) targets(c *ssa.CallCommon) []*ssa.Function {
	var out []*ssa.Function

	for _, candidate := range g.methods[c.Method.Id()] {
		if possibleReceiver(candidate.Signature.Recv().Type(), c.Value.Type()) {
			out = append(out, candidate)
		}
	}

	return out
}

func possibleReceiver(t, contract types.Type) bool {
	iface, ok := contract.Underlying().(*types.Interface)
	if !ok {
		return true
	}

	for method := range iface.Methods() {
		obj, _, _ := types.LookupFieldOrMethod(t, true, method.Pkg(), method.Name())

		fn, ok := obj.(*types.Func)
		if !ok {
			return false
		}

		have, want := fn.Signature(), method.Signature()
		if have.Variadic() != want.Variadic() || distinct(have.Params(), want.Params()) ||
			distinct(have.Results(), want.Results()) {
			return false
		}
	}

	return true
}

func distinct(a, b *types.Tuple) bool {
	if a.Len() != b.Len() {
		return true
	}

	for i := range a.Len() {
		if disjoint(a.At(i).Type(), b.At(i).Type()) {
			return true
		}
	}

	return false
}

func supports(fn *ssa.Function, c *ssa.CallCommon) bool {
	obj, ok := fn.Object().(*types.Func)
	return ok && deadcode.Implements(obj, c.Method, c.Value.Type())
}

func (g *callIndex) span(at ssa.Instruction) observe.Span {
	fn := at.Parent()
	files := g.bodies[fn].files

	pos := at.Pos()
	if !pos.IsValid() {
		pos = fn.Pos()
	}

	if files == nil || !pos.IsValid() {
		return observe.Span{Name: fn.String()}
	}

	return observe.Lines(nil).Add(files, fn.String(), pos, pos+1)
}

func (g *callIndex) concreteMethod(t types.Type, method *types.Func) *ssa.Function {
	obj, path, _ := types.LookupFieldOrMethod(t, true, method.Pkg(), method.Name())

	fn, ok := obj.(*types.Func)
	if !ok || len(path) != 1 {
		return nil
	}

	return g.defs[fn.Origin().FullName()]
}
