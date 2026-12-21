package smells

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

const (
	behaviorMinFunctionInstructions = 6
	behaviorMinNamedInstructions    = 3
	behaviorMinimumCloneCount       = 2
	behaviorConditionalSuccessors   = 2
)

type behaviorSSAFunction struct {
	fn        *ssa.Function
	obj       *types.Func
	name      string
	signature string
	pos       tokenRange
	syntax    ast.Node
}

type behaviorSSAAnalysis struct {
	// Named functions remain searchable even when a folded build
	// constant or a test-only declaration makes their SSA unsuitable
	// for an equivalence proof.
	named         map[*Package][]behaviorSSAFunction
	candidates    map[*Package][]behaviorSSAFunction
	interfaces    []*types.Interface
	aliases       map[*ssa.Function]*ssa.Function
	objectTargets map[string]*ssa.Function
	summaries     map[*ssa.Function]behaviorSummary
	objectSummary map[string]behaviorSummary
	objectMemory  map[string]behaviorMemory
}

type tokenRange struct {
	start token.Pos
	end   token.Pos
}

func (b behaviorPackage) functionBehaviorCandidatesFrom(
	functions []behaviorSSAFunction,
	comparableSignatures map[string]struct{},
	analysis *behaviorSSAAnalysis,
) []behaviorCandidate {
	candidates := make([]behaviorCandidate, 0, len(functions))
	for _, function := range functions {
		if _, comparable := comparableSignatures[function.signature]; !comparable {
			continue
		}

		if behaviorInterfaceForwarder(b.pkg.TypesInfo, function, analysis.interfaces) {
			continue
		}

		encoder := newBehaviorSSAEncoder(
			function.fn,
			analysis.summaries,
			analysis.aliases,
		)

		encoded := encoder.encode()

		decl, _ := function.syntax.(*ast.FuncDecl)
		if !encoded.ok || encoded.weight < behaviorMinNamedInstructions ||
			decl == nil && encoded.weight < behaviorMinFunctionInstructions {
			continue
		}

		candidate := behaviorCandidate{
			fn:      decl,
			pkg:     b.pkg,
			name:    function.name,
			pos:     function.pos.start,
			end:     function.pos.end,
			kind:    behaviorCandidateFunction,
			weight:  encoded.weight,
			effects: encoded.effects,
		}

		if encoded.weight >= behaviorMinFunctionInstructions &&
			parametricCandidate(function, encoded) {
			encoder.holes = &behaviorHoles{index: make(map[string]int)}
			candidate.coarse = sha256.Sum256([]byte(encoder.encode().text))
			candidate.holes = encoder.holes
		}

		candidates = append(candidates, newBehaviorCandidate(candidate, "function|"+encoded.text))
	}

	return candidates
}

func behaviorComparableSignatures(functions []behaviorSSAFunction) map[string]struct{} {
	counts := make(map[string]int)
	comparable := make(map[string]struct{})

	for _, function := range functions {
		counts[function.signature]++
		if counts[function.signature] == behaviorMinimumCloneCount {
			comparable[function.signature] = struct{}{}
		}
	}

	return comparable
}

func buildBehaviorSSAAnalysis(pkgs []*Package, program *ssa.Program) *behaviorSSAAnalysis {
	analysis := &behaviorSSAAnalysis{
		named:         make(map[*Package][]behaviorSSAFunction, len(pkgs)),
		candidates:    make(map[*Package][]behaviorSSAFunction, len(pkgs)),
		interfaces:    behaviorInterfaces(pkgs),
		aliases:       make(map[*ssa.Function]*ssa.Function),
		objectTargets: make(map[string]*ssa.Function),
		objectSummary: make(map[string]behaviorSummary),
		objectMemory:  make(map[string]behaviorMemory),
	}

	var roots []*ssa.Function

	for _, pkg := range pkgs {
		b := behaviorPackage{pkg: pkg}

		analysis.named[pkg] = b.behaviorSSAFunctions(program.Package(pkg.TypesPkg))
		for _, root := range analysis.named[pkg] {
			decl := root.syntax.(*ast.FuncDecl)
			if pkg.Excluded[root.obj] || pkg.excludedBody(decl.Body) {
				continue
			}

			analysis.candidates[pkg] = append(analysis.candidates[pkg], root)
			roots = append(roots, root.fn)
			analysis.objectTargets[FuncObjectKey(root.obj)] = root.fn
		}
	}

	functions, edges := analysis.functionGraph(roots)
	byPackage := make(map[*ssa.Package][]*ssa.Function)

	for _, fn := range functions {
		if fn.Parent() != nil {
			byPackage[fn.Pkg] = append(byPackage[fn.Pkg], fn)
		}
	}

	for _, pkg := range pkgs {
		b := behaviorPackage{pkg: pkg}
		closures := b.behaviorClosureCandidates(byPackage[program.Package(pkg.TypesPkg)])
		analysis.candidates[pkg] = append(analysis.candidates[pkg], closures...)
	}

	analysis.summarizeFunctions(functions, edges)

	return analysis
}

// Discover the reachable bodies once for the whole program. Functions
// from export data may refer to a definition loaded in another package.
func (a *behaviorSSAAnalysis) functionGraph(
	roots []*ssa.Function,
) ([]*ssa.Function, [][]int) {
	index := make(map[*ssa.Function]int, len(roots))
	functions := make([]*ssa.Function, 0, len(roots))
	edges := make([][]int, 0, len(roots))

	add := func(fn *ssa.Function) {
		if _, ok := index[fn]; !ok {
			index[fn] = len(functions)
			functions = append(functions, fn)
			a.aliases[fn] = fn
		}
	}
	for _, fn := range roots {
		add(fn)
	}

	// Visiting a body can discover further functions.
	for len(edges) < len(functions) {
		fn := functions[len(edges)]
		for _, literal := range fn.AnonFuncs {
			add(literal)
		}

		var callees []int

		seen := make(map[*ssa.Function]bool)

		for _, callee := range behaviorSSAFunctionOperands(fn) {
			if len(callee.Blocks) > 0 {
				add(callee)
			} else if obj, ok := callee.Object().(*types.Func); ok {
				a.aliases[callee] = a.objectTargets[FuncObjectKey(obj)]
			}

			target := a.aliases[callee]
			if target != nil && !seen[target] {
				seen[target] = true
				callees = append(callees, index[target])
			}
		}

		edges = append(edges, callees)
	}

	return functions, edges
}

func behaviorSSAFunctionOperands(fn *ssa.Function) []*ssa.Function {
	var functions []*ssa.Function

	for _, block := range fn.Blocks {
		for _, instruction := range block.Instrs {
			for _, operand := range instruction.Operands(nil) {
				if operand == nil || *operand == nil {
					continue
				}

				if callee, ok := (*operand).(*ssa.Function); ok {
					functions = append(functions, callee)
				}
			}
		}
	}

	return functions
}

func (b behaviorPackage) behaviorClosureCandidates(
	functions []*ssa.Function,
) []behaviorSSAFunction {
	candidates := make([]behaviorSSAFunction, 0)
	autoSuppressed := b.behaviorAutoSuppressedClosures()

	for _, fn := range functions {
		syntax, ok := fn.Syntax().(*ast.FuncLit)
		if !ok || b.pkg.excludedBody(syntax.Body) {
			continue
		}

		if _, suppressed := autoSuppressed[syntax]; suppressed {
			continue
		}

		owner := "function literal"

		if parent := fn.Parent(); parent != nil {
			if obj, ok := parent.Object().(*types.Func); ok {
				owner = behaviorFunctionName(obj) + " closure"
			} else if parent.Name() != "" {
				owner = parent.Name() + " closure"
			}
		}

		candidates = append(candidates, behaviorSSAFunction{
			fn:        fn,
			name:      owner,
			signature: behaviorFunctionTypes(fn).signatureKey(fn.Signature),
			pos:       tokenRange{start: syntax.Type.Func, end: syntax.End()},
			syntax:    syntax,
		})
	}

	return candidates
}

func buildBehaviorSSAPackages(pkgs []*Package) *ssa.Program {
	if len(pkgs) == 0 {
		return nil
	}

	program := ssa.NewProgram(pkgs[0].FSet, ssa.InstantiateGenerics)
	for _, pkg := range pkgs {
		program.CreatePackage(pkg.TypesPkg, pkg.CompiledFiles, pkg.TypesInfo, true)
	}

	for _, pkg := range pkgs {
		for _, imported := range pkg.TypesPkg.Imports() {
			if program.Package(imported) == nil {
				program.CreatePackage(imported, nil, nil, true)
			}
		}
	}

	program.Build()

	return program
}

func (b behaviorPackage) behaviorSSAFunctions(ssaPkg *ssa.Package) []behaviorSSAFunction {
	functions := make([]behaviorSSAFunction, 0, len(b.pkg.ProductionFuncs))
	for _, decl := range b.pkg.ProductionFuncs {
		if decl.Body == nil || b.behaviorGenerated(decl) {
			continue
		}

		obj, ok := b.pkg.TypesInfo.Defs[decl.Name].(*types.Func)
		if !ok {
			continue
		}

		fn := ssaPkg.Prog.FuncValue(obj)
		if fn == nil || len(fn.Blocks) == 0 || fn.Synthetic != "" {
			continue
		}

		functions = append(functions, behaviorSSAFunction{
			fn:        fn,
			obj:       obj,
			name:      behaviorFunctionName(obj),
			signature: behaviorFunctionTypes(fn).signatureKey(fn.Signature),
			pos:       tokenRange{start: decl.Name.Pos(), end: decl.Body.End()},
			syntax:    decl,
		})
	}

	return functions
}

type behaviorSSAEncoder struct {
	fn        *ssa.Function
	summaries map[*ssa.Function]behaviorSummary
	aliases   map[*ssa.Function]*ssa.Function
	typeKeys  *behaviorTypeEncoder
	blocks    []*ssa.BasicBlock
	blockIDs  map[*ssa.BasicBlock]int
	valueIDs  map[ssa.Value]string
	// holes is nil for exact keys. Coarse keys replace constants, fields, and
	// named callees with holes numbered by first occurrence.
	holes *behaviorHoles
}

func newBehaviorSSAEncoder(
	fn *ssa.Function,
	summaries map[*ssa.Function]behaviorSummary,
	aliases map[*ssa.Function]*ssa.Function,
) *behaviorSSAEncoder {
	blocks := behaviorBlockOrder(fn)
	encoder := &behaviorSSAEncoder{
		fn:        fn,
		summaries: summaries,
		aliases:   aliases,
		typeKeys:  behaviorFunctionTypes(fn),
		blocks:    blocks,
		blockIDs:  make(map[*ssa.BasicBlock]int, len(blocks)),
		valueIDs:  make(map[ssa.Value]string),
	}

	for idx, block := range blocks {
		encoder.blockIDs[block] = idx
	}

	for idx, param := range fn.Params {
		encoder.valueIDs[param] = "p" + strconv.Itoa(idx)
	}

	for idx, free := range fn.FreeVars {
		encoder.valueIDs[free] = "f" + strconv.Itoa(idx)
	}

	nextValue := 0

	for _, block := range blocks {
		for _, instruction := range block.Instrs {
			value, isValue := instruction.(ssa.Value)
			if !isValue {
				continue
			}

			encoder.valueIDs[value] = "v" + strconv.Itoa(nextValue)
			nextValue++
		}
	}

	return encoder
}

func behaviorBlockOrder(fn *ssa.Function) []*ssa.BasicBlock {
	if len(fn.Blocks) == 0 {
		return nil
	}

	blocks := make([]*ssa.BasicBlock, 0, len(fn.Blocks))
	seen := make(map[*ssa.BasicBlock]struct{}, len(fn.Blocks))
	queue := []*ssa.BasicBlock{fn.Blocks[0]}

	for len(queue) > 0 {
		block := queue[0]
		queue = queue[1:]

		if _, exists := seen[block]; exists {
			continue
		}

		seen[block] = struct{}{}
		blocks = append(blocks, block)
		queue = append(queue, block.Succs...)
	}

	remaining := make([]*ssa.BasicBlock, 0)

	for _, block := range fn.Blocks {
		if _, exists := seen[block]; !exists {
			remaining = append(remaining, block)
		}
	}

	sort.Slice(remaining, func(i, j int) bool {
		return remaining[i].Index < remaining[j].Index
	})

	return append(blocks, remaining...)
}

// behaviorSSAEncoding is one encoded instruction or function. weight counts
// meaningful instructions; ok is false for unsupported SSA, which fails closed.
type behaviorSSAEncoding struct {
	text     string
	effects  behaviorEffects
	weight   int
	ok       bool
	branches bool
}

func behaviorSSAFailClosedOperandOp(
	text string,
	effects behaviorEffects,
	operandsOK bool,
) behaviorSSAEncoding {
	return behaviorSSAEncoding{text: text, effects: effects, weight: 1, ok: operandsOK}
}

func (e *behaviorSSAEncoder) encode() behaviorSSAEncoding {
	var out strings.Builder
	out.WriteString(e.typeKeys.bounds)
	out.WriteString(e.typeKeys.signatureKey(e.fn.Signature))

	result := behaviorSSAEncoding{ok: true}

	for _, block := range e.blocks {
		fmt.Fprintf(&out, "\nb%d{", e.blockIDs[block])

		for _, instruction := range block.Instrs {
			encoded := e.encodeInstruction(instruction)
			if !encoded.ok {
				return behaviorSSAEncoding{}
			}

			if encoded.text == "" {
				continue
			}

			out.WriteString(encoded.text)
			out.WriteByte(';')

			_, branch := instruction.(*ssa.If)
			result.branches = result.branches || branch || encoded.effects&behaviorEffectCall != 0
			result.effects |= encoded.effects
			result.weight += encoded.weight
		}

		out.WriteByte('}')
	}

	result.text = out.String()

	return result
}

func (e *behaviorSSAEncoder) encodeInstruction(instruction ssa.Instruction) behaviorSSAEncoding {
	var encoded behaviorSSAEncoding

	switch instruction.(type) {
	case *ssa.DebugRef:
		return behaviorSSAEncoding{ok: true}
	case *ssa.Phi, *ssa.Call, *ssa.BinOp, *ssa.UnOp:
		encoded = e.encodeComputeInstruction(instruction)
	case *ssa.ChangeType, *ssa.Convert, *ssa.MultiConvert, *ssa.ChangeInterface,
		*ssa.SliceToArrayPointer, *ssa.MakeInterface, *ssa.TypeAssert:
		encoded = e.encodeConversionInstruction(instruction)
	case *ssa.Alloc, *ssa.MakeClosure, *ssa.MakeMap, *ssa.MakeChan, *ssa.MakeSlice:
		encoded = e.encodeAllocationInstruction(instruction)
	case *ssa.Slice, *ssa.FieldAddr, *ssa.Field, *ssa.IndexAddr, *ssa.Index, *ssa.Lookup,
		*ssa.Extract:
		encoded = e.encodeAccessInstruction(instruction)
	case *ssa.Select, *ssa.Range, *ssa.Next:
		encoded = e.encodeIterationInstruction(instruction)
	default:
		encoded = e.encodeControlInstruction(instruction)
	}

	if value, isValue := instruction.(ssa.Value); isValue {
		encoded.text = e.valueIDs[value] + ":" + e.typeKeys.typeKey(
			value.Type(),
		) + "=" + encoded.text
	}

	return encoded
}

func (e *behaviorSSAEncoder) operands(values ...ssa.Value) (string, bool) {
	parts := make([]string, len(values))
	for idx, value := range values {
		encoded, ok := e.valueRef(value)
		if !ok {
			return "", false
		}

		parts[idx] = encoded
	}

	return strings.Join(parts, ","), true
}

func (e *behaviorSSAEncoder) encodeComputeInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.Phi:
		parts := make([]string, 0, len(instruction.Edges))
		for idx, edge := range instruction.Edges {
			value, ok := e.valueRef(edge)
			if !ok || idx >= len(instruction.Block().Preds) {
				return behaviorSSAEncoding{}
			}

			parts = append(
				parts,
				fmt.Sprintf("b%d:%s", e.blockIDs[instruction.Block().Preds[idx]], value),
			)
		}

		sort.Strings(parts)

		return behaviorSSAEncoding{
			text:   "phi(" + strings.Join(parts, ",") + ")",
			weight: 1,
			ok:     true,
		}
	case *ssa.Call:
		call, effects, ok := e.encodeCall(&instruction.Call)
		return behaviorSSAFailClosedOperandOp(call, effects, ok)
	case *ssa.BinOp:
		args, ok := e.operands(instruction.X, instruction.Y)
		return behaviorSSAFailClosedOperandOp("bin("+instruction.Op.String()+","+args+")", 0, ok)
	case *ssa.UnOp:
		arg, ok := e.operands(instruction.X)

		effects := behaviorEffects(0)
		if instruction.Op.String() == "*" && !behaviorLocalMemory(instruction.X) {
			effects |= behaviorEffectRead
		}

		if instruction.Op.String() == "<-" {
			effects |= behaviorEffectConcurrent
		}

		return behaviorSSAFailClosedOperandOp(
			fmt.Sprintf("unary(%s,ok=%t,%s)", instruction.Op, instruction.CommaOk, arg),
			effects,
			ok,
		)
	default:
		return behaviorSSAEncoding{}
	}
}

func (e *behaviorSSAEncoder) encodeConversionInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.ChangeType:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("changetype("+arg+")", 0, ok)
	case *ssa.Convert:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("convert("+arg+")", 0, ok)
	case *ssa.MultiConvert:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("multiconvert("+arg+")", 0, ok)
	case *ssa.ChangeInterface:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("changeinterface("+arg+")", 0, ok)
	case *ssa.SliceToArrayPointer:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("slicetoarray("+arg+")", behaviorEffectPanic, ok)
	case *ssa.MakeInterface:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("makeinterface("+arg+")", 0, ok)
	case *ssa.TypeAssert:
		arg, ok := e.operands(instruction.X)

		effects := behaviorEffects(0)
		if !instruction.CommaOk {
			effects = behaviorEffectPanic
		}

		return behaviorSSAFailClosedOperandOp(fmt.Sprintf(
			"assert(%s,ok=%t,%s)",
			e.typeKeys.typeKey(instruction.AssertedType),
			instruction.CommaOk,
			arg,
		), effects, ok)
	default:
		return behaviorSSAEncoding{}
	}
}

func (e *behaviorSSAEncoder) encodeAllocationInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.Alloc:
		effects := behaviorEffects(0)
		if instruction.Heap {
			effects = behaviorEffectAllocate
		}

		return behaviorSSAEncoding{
			text:    fmt.Sprintf("alloc(heap=%t)", instruction.Heap),
			effects: effects,
			weight:  1,
			ok:      true,
		}
	case *ssa.MakeClosure:
		fn := instruction.Fn.(*ssa.Function)

		name, ok := e.exactValueRef(fn)

		summary, known := e.functionSummary(fn)
		if known && consumedClosure(instruction) {
			name = "local:" + summary.digest + e.typeArgsKey(fn)
		}

		args, bound := e.operands(instruction.Bindings...)

		return behaviorSSAFailClosedOperandOp(
			"closure("+name+","+args+")",
			behaviorEffectAllocate|(summary.effects&behaviorEffectOpaque),
			ok && bound,
		)
	case *ssa.MakeMap:
		arg, ok := e.operands(instruction.Reserve)
		return behaviorSSAFailClosedOperandOp("makemap("+arg+")", behaviorEffectAllocate, ok)
	case *ssa.MakeChan:
		arg, ok := e.operands(instruction.Size)
		return behaviorSSAFailClosedOperandOp("makechan("+arg+")", behaviorEffectAllocate, ok)
	case *ssa.MakeSlice:
		args, ok := e.operands(instruction.Len, instruction.Cap)
		return behaviorSSAFailClosedOperandOp("makeslice("+args+")", behaviorEffectAllocate, ok)
	default:
		return behaviorSSAEncoding{}
	}
}

func (e *behaviorSSAEncoder) encodeAccessInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.Slice:
		args, ok := e.operands(instruction.X, instruction.Low, instruction.High, instruction.Max)
		return behaviorSSAFailClosedOperandOp("slice("+args+")", behaviorEffectPanic, ok)
	case *ssa.FieldAddr:
		arg, ok := e.operands(instruction.X)

		effects := behaviorEffects(0)
		if !behaviorLocalMemory(instruction.X) {
			effects = behaviorEffectPanic
		}

		return behaviorSSAFailClosedOperandOp(
			"fieldaddr("+e.fieldRef(instruction.X.Type(), instruction.Field)+","+arg+")",
			effects,
			ok,
		)
	case *ssa.Field:
		arg, ok := e.operands(instruction.X)

		return behaviorSSAFailClosedOperandOp(
			"field("+e.fieldRef(instruction.X.Type(), instruction.Field)+","+arg+")",
			0,
			ok,
		)
	case *ssa.IndexAddr:
		args, ok := e.operands(instruction.X, instruction.Index)
		return behaviorSSAFailClosedOperandOp("indexaddr("+args+")", behaviorEffectPanic, ok)
	case *ssa.Index:
		args, ok := e.operands(instruction.X, instruction.Index)

		return behaviorSSAFailClosedOperandOp(
			"index("+args+")",
			behaviorEffectRead|behaviorEffectPanic,
			ok,
		)
	case *ssa.Lookup:
		args, ok := e.operands(instruction.X, instruction.Index)

		return behaviorSSAFailClosedOperandOp(
			fmt.Sprintf("lookup(ok=%t,%s)", instruction.CommaOk, args),
			behaviorEffectRead,
			ok,
		)
	case *ssa.Extract:
		arg, ok := e.operands(instruction.Tuple)

		return behaviorSSAFailClosedOperandOp(
			fmt.Sprintf("extract(%d,%s)", instruction.Index, arg),
			0,
			ok,
		)
	default:
		return behaviorSSAEncoding{}
	}
}

func (e *behaviorSSAEncoder) encodeIterationInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.Select:
		parts := make([]string, 0, len(instruction.States))
		for _, state := range instruction.States {
			args, ok := e.operands(state.Chan, state.Send)
			if !ok {
				return behaviorSSAEncoding{}
			}

			parts = append(parts, fmt.Sprintf("%d:%s", state.Dir, args))
		}

		return behaviorSSAEncoding{
			text: fmt.Sprintf(
				"select(block=%t,%s)",
				instruction.Blocking,
				strings.Join(parts, "|"),
			),
			effects: behaviorEffectConcurrent,
			weight:  1,
			ok:      true,
		}
	case *ssa.Range:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("range("+arg+")", behaviorEffectRead, ok)
	case *ssa.Next:
		arg, ok := e.operands(instruction.Iter)

		return behaviorSSAFailClosedOperandOp(
			fmt.Sprintf("next(string=%t,%s)", instruction.IsString, arg),
			behaviorEffectRead,
			ok,
		)
	default:
		return behaviorSSAEncoding{}
	}
}

//nolint:cyclop // Control instructions use the same exhaustive, fail-closed dispatch.
func (e *behaviorSSAEncoder) encodeControlInstruction(
	instruction ssa.Instruction,
) behaviorSSAEncoding {
	switch instruction := instruction.(type) {
	case *ssa.Jump:
		if len(instruction.Block().Succs) != 1 {
			return behaviorSSAEncoding{}
		}

		// Jumps keep block shape but do not count as meaningful work.
		return behaviorSSAEncoding{
			text: fmt.Sprintf("jump(b%d)", e.blockIDs[instruction.Block().Succs[0]]),
			ok:   true,
		}
	case *ssa.If:
		cond, ok := e.operands(instruction.Cond)
		if len(instruction.Block().Succs) != behaviorConditionalSuccessors {
			return behaviorSSAEncoding{}
		}

		return behaviorSSAFailClosedOperandOp(fmt.Sprintf(
			"if(%s,b%d,b%d)",
			cond,
			e.blockIDs[instruction.Block().Succs[0]],
			e.blockIDs[instruction.Block().Succs[1]],
		), 0, ok)
	case *ssa.Return:
		args, ok := e.operands(instruction.Results...)
		return behaviorSSAFailClosedOperandOp("return("+args+")", 0, ok)
	case *ssa.RunDefers:
		return behaviorSSAEncoding{
			text:    "rundefers",
			effects: behaviorEffectDefer,
			weight:  1,
			ok:      true,
		}
	case *ssa.Panic:
		arg, ok := e.operands(instruction.X)
		return behaviorSSAFailClosedOperandOp("panic("+arg+")", behaviorEffectPanic, ok)
	case *ssa.Go:
		call, callEffects, ok := e.encodeCall(&instruction.Call)

		return behaviorSSAFailClosedOperandOp(
			"go("+call+")",
			callEffects|behaviorEffectConcurrent,
			ok,
		)
	case *ssa.Defer:
		call, callEffects, ok := e.encodeCall(&instruction.Call)
		stack, stackOK := e.valueRef(instruction.DeferStack)

		return behaviorSSAFailClosedOperandOp(
			"defer("+call+","+stack+")",
			callEffects|behaviorEffectDefer,
			ok && stackOK,
		)
	case *ssa.Send:
		args, ok := e.operands(instruction.Chan, instruction.X)
		return behaviorSSAFailClosedOperandOp("send("+args+")", behaviorEffectConcurrent, ok)
	case *ssa.Store:
		args, ok := e.operands(instruction.Addr, instruction.Val)

		effects := behaviorEffects(0)
		if !behaviorLocalMemory(instruction.Addr) {
			effects = behaviorEffectWrite
		}

		return behaviorSSAFailClosedOperandOp("store("+args+")", effects, ok)
	case *ssa.MapUpdate:
		args, ok := e.operands(instruction.Map, instruction.Key, instruction.Value)
		return behaviorSSAFailClosedOperandOp("mapupdate("+args+")", behaviorEffectWrite, ok)
	default:
		return behaviorSSAEncoding{}
	}
}

func behaviorLocalMemory(value ssa.Value) bool {
	switch value := value.(type) {
	case *ssa.Alloc:
		return !value.Heap
	case *ssa.FieldAddr:
		return behaviorLocalMemory(value.X)
	case *ssa.IndexAddr:
		return behaviorLocalMemory(value.X)
	case *ssa.ChangeType:
		return behaviorLocalMemory(value.X)
	case *ssa.Convert:
		return behaviorLocalMemory(value.X)
	default:
		return false
	}
}

func (e *behaviorSSAEncoder) encodeCall(call *ssa.CallCommon) (string, behaviorEffects, bool) {
	callee, effects, ok := e.callTarget(call)
	if !ok {
		return "", 0, false
	}

	args, ok := e.operands(call.Args...)
	if !ok {
		return "", 0, false
	}

	return "call(" + callee + "," + args + ")", effects, true
}

func (e *behaviorSSAEncoder) callTarget(call *ssa.CallCommon) (string, behaviorEffects, bool) {
	target := call.StaticCallee()
	summary, known := e.functionSummary(target)
	builtin, isBuiltin := call.Value.(*ssa.Builtin)

	effects := behaviorEffectCall | behaviorEffectOpaque

	switch {
	case known:
		effects = behaviorEffectCall | summary.effects
		// A closure also binds values. Keep its SSA reference below.
		if _, direct := call.Value.(*ssa.Function); direct {
			callee := "local:" + summary.digest + e.typeArgsKey(target)
			if e.holes != nil {
				callee = e.holeRef(target, callee)
			}

			return callee, effects, true
		}
	case target != nil:
		obj, _ := target.Object().(*types.Func)
		effects = e.externalEffects(obj, call.Args)
	case isBuiltin:
		effects = behaviorBuiltinEffects(builtin.Name())
	}

	value, ok := e.valueRef(call.Value)
	if !ok || !call.IsInvoke() {
		return value, effects, ok
	}

	method := e.typeKeys.objectKey(call.Method)
	if e.holes != nil {
		method = e.holes.ref(
			method,
			call.Method.Name(),
			behaviorQualifiedName(call.Method),
			e.typeKeys.typeKey(call.Method.Type()),
		)
	}

	return "invoke:" + method + ":" + value, effects, true
}

func (e *behaviorSSAEncoder) functionSummary(fn *ssa.Function) (behaviorSummary, bool) {
	if alias := e.aliases[fn]; alias != nil {
		fn = alias
	}

	summary, ok := e.summaries[fn]

	return summary, ok
}

func (e *behaviorSSAEncoder) valueRef(value ssa.Value) (string, bool) {
	if value == nil {
		return "-", true
	}

	if id, ok := e.valueIDs[value]; ok {
		return id, true
	}

	ref, ok := e.exactValueRef(value)
	if !ok || e.holes == nil {
		return ref, ok
	}

	return e.holeRef(value, ref), true
}

func (e *behaviorSSAEncoder) exactValueRef(value ssa.Value) (string, bool) {
	switch value := value.(type) {
	case *ssa.Const:
		return behaviorConstantKey(value.Value) + ":" + e.typeKeys.typeKey(value.Type()), true
	case *ssa.Global:
		return "global:" + value.Pkg.Pkg.Path() + "." + value.Name() + ":" +
			e.typeKeys.typeKey(value.Type()), true
	case *ssa.Builtin:
		return "builtin:" + value.Name(), true
	case *ssa.Function:
		// Function values can expose identity. Only calls use the body.
		if obj := value.Object(); obj != nil {
			// A method expression can adapt the declared receiver. The
			// resulting function type remains observable through an interface.
			return "function:" + e.typeKeys.objectKey(
				obj,
			) + ":" + e.typeKeys.typeKey(
				value.Signature,
			) + e.typeArgsKey(
				value,
			), true
		}

		return "function:" + value.String() + ":" +
			behaviorFunctionTypes(value).signatureKey(value.Signature), true
	default:
		return "", false
	}
}

func behaviorConstantKey(value constant.Value) string {
	if value == nil {
		return "nil"
	}

	return value.ExactString()
}
