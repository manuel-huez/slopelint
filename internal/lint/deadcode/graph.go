package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

type deadCodeMode uint8

const (
	deadCodePrivate deadCodeMode = iota
	deadCodeRepo
)

type deadCodeDecl struct {
	obj      types.Object
	node     ast.Node
	owner    string
	name     string
	kind     string
	pos      token.Pos
	exported bool
	pkg      *Package
}

type deadCodeGraph struct {
	dependencies    deadCodeEdges
	rootOwner       map[string]ast.Node
	live            map[string]struct{}
	reverse         deadCodeEdges
	calls           callIndex
	targetDependent map[string]bool
	definitions     map[string]constantSource
	candidates      map[string]deadCodeDecl
	rootUses        []deadCodeRootUse
	rootKeys        map[string]struct{}
	tests           *testGraph
	roots           map[string]struct{}
	edges           deadCodeEdges
}

type deadCodeRootUse struct {
	pkg  *Package
	node ast.Node
}

// funcDeclIndex finds source declarations of functions in the analyzed
// packages. Lookups are cached for the whole run.
type funcDeclIndex struct {
	packages map[string]*Package
	cache    map[*types.Func]*ast.FuncDecl
	misses   map[*types.Func]struct{}
}

func (index *funcDeclIndex) forEachPackage(fn func(*Package)) {
	for _, pkg := range index.packages {
		fn(pkg)
	}
}

// Private reports production-dead private declarations within one package.
func Private(pkg *Package) []Finding {
	findings, _ := Repo([]*Package{pkg}, nil, nil)
	return findings
}

// Repo analyzes declaration reachability and returns a second pass for
// the guard cuts and function merges identified across packages.
func Repo(pkgs []*Package, program *ssa.Program, report *observe.Report) ([]Finding, Deletions) {
	mode := deadCodePrivate
	if program != nil {
		mode = deadCodeRepo
	}

	graph := &deadCodeGraph{
		calls:           callIndex{program: program},
		targetDependent: make(map[string]bool),
		candidates:      make(map[string]deadCodeDecl),
		rootUses:        make([]deadCodeRootUse, 0),
		rootKeys:        make(map[string]struct{}),
		edges:           make(deadCodeEdges),
	}
	decls := &funcDeclIndex{
		packages: make(map[string]*Package),
		cache:    make(map[*types.Func]*ast.FuncDecl),
		misses:   make(map[*types.Func]struct{}),
	}
	index := declIndex{graph: graph, linked: linkedNames(pkgs)}
	ignored := make(map[*Package]map[token.Pos]struct{})

	for _, pkg := range pkgs {
		if pkg != nil {
			decls.packages[pkg.ImportPath] = pkg
			l := newPackageLinter(pkg)
			ignored[pkg] = l.deadCodeIgnoredIdentPositions()
			index.addPackageDecls(l, mode)
		}
	}

	// Resolve implicit uses only after all receiver types are known.
	iface := ifaceUses{receivers: graph.candidateReceiverTypes()}
	uses := &useCollector{
		ignored: ignored,
		iface:   iface,
		fmt: fmtConcreteFlow{
			iface: iface,
			decls: decls,
			params: fmtParamFlow{
				decls:     decls,
				forwarded: make(map[string][]fmtStringerParamUse),
				results:   make(map[string]fmtStringerResultState),
			},
			summaries: &fmtVarSummaries{vars: make(map[string]fmtStringerTypes)},
		},
		reflect: reflectionUses{
			decls: decls,
			wrappers: reflectedWrappers{
				decls:        decls,
				decodeCache:  make(map[string]reflectedWrapperSummary),
				marshalCache: make(map[string]reflectedWrapperSummary),
			},
			typeParams: reflectedTypeParams{
				decls: decls,
				files: make(map[string]*ast.File),
				fset:  token.NewFileSet(),
			},
		},
	}

	live := graph.liveObjects(uses)

	graph.live = live
	graph.indexConstants(pkgs)

	scan := graph.scanUses(pkgs, mode, live)
	scan.signatures.propagate(graph.candidates)

	findings := graph.findings(live, scan.testRefs)

	var simulate Deletions

	if mode == deadCodeRepo {
		findings = append(findings, graph.testFindings(live, scan, report)...)
		graph.tests.references = scan.testRefs
		sim := graph.simulation(scan)
		simulate = func(merges []Merge) map[token.Position]observe.Removal {
			return sim.simulateAll(pkgs, report, merges)
		}
	} else {
		findings = append(findings, graph.signatureFindings(scan.signatures)...)
	}

	return append(findings, graph.fieldFindings(scan, live, mode)...), simulate
}

func (graph *deadCodeGraph) addCandidate(key string, decl deadCodeDecl) {
	graph.candidates[key] = decl
}

// Inspect production and test references in one walk. Whole-value use
// covers reflection, generic code, conversions and comparisons that may
// access a field without naming it.
type usageScan struct {
	signatures   *signatureScan
	sites        map[string][]fieldSite
	testRefs     map[string]string
	testReadAll  map[string]struct{}
	readAll      map[string]struct{}
	writeAll     map[string]struct{}
	overwritten  map[string]struct{}
	constructed  map[string]string
	reflectSeen  map[types.Type]reflectedMarshalAddressability
	comparedSeen map[types.Type]struct{}
}

func (graph *deadCodeGraph) scanUses(
	pkgs []*Package,
	mode deadCodeMode,
	live map[string]struct{},
) *usageScan {
	scan := &usageScan{
		sites:        make(map[string][]fieldSite),
		testRefs:     make(map[string]string),
		readAll:      make(map[string]struct{}),
		writeAll:     make(map[string]struct{}),
		overwritten:  make(map[string]struct{}),
		constructed:  make(map[string]string),
		reflectSeen:  make(map[types.Type]reflectedMarshalAddressability),
		comparedSeen: make(map[types.Type]struct{}),
	}

	scan.signatures = graph.signatureCandidates(mode, live)

	pkgs = slices.DeleteFunc(slices.Clone(pkgs), func(pkg *Package) bool { return pkg == nil })

	for _, pkg := range pkgs {
		scan.signatures.indexTests(pkg, graph.tests)

		for _, decl := range pkg.ProductionDecls {
			scan.visitDecl(fieldSite{pkg: pkg}, decl, nil)
		}
	}

	readAll := scan.readAll
	scan.readAll = make(map[string]struct{})

	for _, pkg := range pkgs {
		for _, decl := range pkg.TestDecls {
			scan.visitDecl(fieldSite{pkg: pkg, test: true}, decl, graph.tests)
		}
	}

	scan.testReadAll = scan.readAll
	scan.readAll = readAll

	if mode == deadCodePrivate {
		for _, pkg := range pkgs {
			scan.exposeAPI(pkg.TypesPkg)
		}
	}

	return scan
}

func (scan *usageScan) visitDecl(site fieldSite, decl ast.Decl, tests *testGraph) {
	site.fn, _ = decl.(*ast.FuncDecl)
	_, generated := site.pkg.GeneratedDecls[decl]

	var refs, required map[string]struct{}

	l := newPackageLinter(site.pkg)

	if tests != nil {
		refs = make(map[string]struct{})
		required = make(map[string]struct{})

		maps.Copy(refs, tests.uses.fmt.fmtStringerFlowUses(l, decl))
	}

	// A constant call such as unsafe.Sizeof can require the signature
	// of a function in its argument without evaluating any field values.
	var unevaluatedEnd token.Pos

	ast.PreorderStack(decl, nil, func(n ast.Node, stack []ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			// A generic value can have a non-constant layout.
			scan.layoutUse(site.pkg.TypesInfo, call)

			if l.constantCall(call) {
				unevaluatedEnd = max(unevaluatedEnd, call.End())
			}
		}

		scan.signatures.noteTarget(site, n)

		if id, ok := n.(*ast.Ident); ok {
			site.unevaluated = id.Pos() < unevaluatedEnd
			site.fixedSignature = generated || (!site.test && site.unevaluated)
			scan.recordIdent(site, id, stack)
		}

		if !site.test || n.Pos() >= unevaluatedEnd {
			scan.visit(site, n, stack)

			if refs != nil {
				tests.uses.addUse(l, refs, n, stack)
			}
		} else if tests != nil {
			tests.uses.addUse(l, required, n, stack)
		}

		return true
	})

	if tests != nil {
		tests.declaration(site, refs, required)
		scan.testReferences(site, refs, required)
	}
}

// An interface conversion or formatting call can require a method
// without naming it. Unevaluated operands still have to type-check.
func (scan *usageScan) testReferences(site fieldSite, refs, required map[string]struct{}) {
	for key := range refs {
		scan.recordTestUse(key, site)
	}

	for key := range required {
		scan.recordTestUse(key, site)
	}
}

// Each position in a tuple has its own consumers. A result used only
// to produce another result inherits that result's consumers.
type resultUse struct {
	observed bool
	test     testDemand
	discard  string
	forwards []*resultUse
}

type signatureScan struct {
	constants *observe.Constants
	lookup    observe.Lookup
	reported  map[*ssa.Function][]int
	callbacks map[*ast.FuncDecl][]*ast.Ident
	dependent map[string]bool
	modes     map[*types.Var]int
	inputs    observe.Arguments
	target    func(types.Object) bool
	calls     *callIndex
	functions map[string]*signatureUse
	methods   map[string]bool
	reflected bool
}

type signatureUse struct {
	helper      *fieldSite
	incomplete  bool
	unevaluated bool
	clients     []observe.Invocation
	calls       []observe.CallSite
	tests       []fieldSite
	params      *types.Tuple
	slots       []resultUse
	fixed       bool
	caller      string
}

func (graph *deadCodeGraph) signatureCandidates(
	mode deadCodeMode,
	live map[string]struct{},
) *signatureScan {
	scan := &signatureScan{
		lookup:    graph.sourceBody,
		reported:  make(map[*ssa.Function][]int),
		callbacks: make(map[*ast.FuncDecl][]*ast.Ident),
		dependent: graph.targetDependent,
		modes:     make(map[*types.Var]int),
		calls:     &graph.calls,
		inputs:    make(observe.Arguments),
		target:    graph.targetConstant,
		functions: make(map[string]*signatureUse),
		methods:   make(map[string]bool),
	}
	scan.constants = observe.NewConstants(graph.sourceBody, scan.inputs)

	for key, decl := range graph.candidates {
		fn, ok := decl.obj.(*types.Func)
		if !ok {
			continue
		}

		sig := fn.Signature()

		var (
			clients []observe.Invocation
			outputs int
		)

		if mode == deadCodeRepo {
			if _, ok := live[key]; !ok || (sig.Recv() != nil && fn.Exported()) {
				continue
			}

			outputs = sig.Results().Len()
			if fn.Exported() && !sig.Variadic() {
				clients = make([]observe.Invocation, 0)
			}
		}

		params := scan.inputs.Track(sig)
		if clients != nil {
			params = sig.Params()
		}

		// Even a function with no arguments or results can construct
		// callbacks or dispatch through its receiver.
		if mode == deadCodeRepo || params.Len() > 0 {
			scan.functions[key] = &signatureUse{
				params:  params,
				slots:   make([]resultUse, outputs),
				clients: clients,
			}
		}
	}

	return scan
}

func (scan *usageScan) recordIdent(
	site fieldSite,
	id *ast.Ident,
	stack []ast.Node,
) {
	info := site.pkg.TypesInfo

	obj := info.Uses[id]
	if site.test {
		scan.recordTestUse(deadCodeObjectKey(obj), site)
	}

	signatures := scan.signatures

	if fn, ok := info.Defs[id].(*types.Func); ok && interfaceMethod(fn) {
		signatures.methods[fn.Id()] = true
	}

	fn, ok := obj.(*types.Func)
	if !ok {
		return
	}

	if fn.Pkg() != nil && fn.Pkg().Path() == "reflect" &&
		(fn.Name() == "Method" || fn.Name() == "MethodByName") {
		signatures.reflected = true
	}

	if interfaceMethod(fn) {
		signatures.methods[fn.Id()] = true
		return
	}

	sig := signatures.functions[deadCodeObjectKey(fn)]
	if sig == nil {
		return
	}

	value, parents := directCallResult(id, stack)
	if value == nil {
		signatures.noteCallback(site, fn, id, stack)
	}

	call := resultCall{scan: signatures, site: site, value: value, parents: parents}
	call.recordSignature(sig)
}

// Entry points and tests may not have production dependency edges.
// A local constant's initializer appears in the same body.
func (scan *signatureScan) noteTarget(site fieldSite, n ast.Node) {
	if site.fn == nil || scan.calls.program == nil {
		return
	}

	info := site.pkg.TypesInfo
	if id, ok := n.(*ast.Ident); ok {
		obj := info.Uses[id]
		if obj == nil || obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() ||
			!scan.target(obj) {
			return
		}
	} else if !astutil.TargetOperation(info, n) {
		return
	}

	scan.dependent[deadCodeObjectKey(info.Defs[site.fn.Name])] = true
}

// Every reference must allow the signature to change. Function values
// and generated code may impose a fixed signature.
func (call resultCall) recordSignature(sig *signatureUse) {
	if sig.fixed {
		return
	}

	site := call.site
	if call.value == nil || site.fixedSignature {
		sig.fixed = true
		return
	}

	if !site.test && sig.caller == "" {
		sig.caller = site.callerName()
	}

	var invocation observe.Invocation
	if sig.params.Len() > 0 {
		invocation = call.recordInputs(sig)
	}

	if call.scan.calls.program != nil {
		if site.unevaluated {
			// This signature must still type-check. No SSA call can
			// account for the arguments of an unevaluated operand.
			sig.unevaluated = true
		} else {
			call.recordSite(sig, invocation)
		}
	}

	if len(sig.slots) == 0 {
		return
	}

	if site.test {
		call.recordTest(sig)
	}

	forward := call.scan.forwarded(site, call.parents)
	for i := range sig.slots {
		call.record(&sig.slots[i], i, forward)
	}
}

// A test can check a score while a helper builds the input. The reference
// walk visits a declaration's calls together, so keep its first check only.
func (call resultCall) recordTest(sig *signatureUse) {
	site := call.site

	n := len(sig.tests)
	if site.fn == nil || site.unevaluated || n >= site.pkg.MaxStates || len(sig.slots) != 1 {
		return
	}

	if n > 0 && sig.tests[n-1].fn == site.fn {
		return
	}

	value, _ := call.scan.calls.lookup(site, call.value)
	if call.scan.lookup.ChecksScore(value) {
		sig.tests = append(sig.tests, site)
	}
}

// A literal boolean can select one of several modes, or simply be
// fixed everywhere. Record both facts during the same reference walk.
func (call resultCall) recordInputs(sig *signatureUse) observe.Invocation {
	params := sig.params

	var lookup func() *ssa.Call
	if call.scan.calls.program != nil {
		lookup = func() *ssa.Call { c, _ := call.scan.calls.lookup(call.site, call.value); return c }
	}

	expr := ast.Unparen(call.value).(*ast.CallExpr)
	info := call.site.pkg.TypesInfo

	var sample []observe.Input
	if !call.site.unevaluated && call.scan.calls.program != nil {
		sample = make([]observe.Input, params.Len())
	}

	call.scan.inputs.Record(params, info, expr, lookup, call.scan.target, sample)

	client := observe.Invocation{Call: expr, Args: sample}
	if sample != nil && call.site.test && call.site.fn != nil {
		client.Table(
			info,
			expr,
			call.site.fn,
			call.parents,
			call.scan.target,
			call.site.pkg.MaxStates,
		)
	}

	if sample != nil && sig.clients != nil {
		if call.site.test {
			client.Test = testSource(call.site.pkg, call.site.fn)
		}

		sig.clients = append(sig.clients, client)
	}

	if !call.site.test {
		call.scan.booleanModes(info, params, expr)
	}

	return client
}

func (scan *signatureScan) booleanModes(info *types.Info, params *types.Tuple, expr *ast.CallExpr) {
	for i, arg := range expr.Args[:min(len(expr.Args), params.Len())] {
		id, ok := ast.Unparen(arg).(*ast.Ident)
		if !ok || (id.Name != "true" && id.Name != "false") ||
			info.Uses[id] != types.Universe.Lookup(id.Name) {
			continue
		}

		param := params.At(i)
		if param.Type().Underlying() == types.Typ[types.Bool] {
			scan.modes[param] = i + 1
		}
	}
}

func interfaceMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && types.IsInterface(recv.Type())
}

// A function passed to another call can be used in ways we cannot see.
// Return the nearest direct call with any parentheses around its result.
func directCallResult(id *ast.Ident, stack []ast.Node) (ast.Expr, []ast.Node) {
	for i := len(stack) - 1; i > 0; i-- {
		call, ok := stack[i].(*ast.CallExpr)
		if !ok {
			continue
		}

		if astutil.CalleeIdent(call.Fun) != id {
			break
		}

		var value ast.Expr = call

		for i > 1 {
			paren, ok := stack[i-1].(*ast.ParenExpr)
			if !ok {
				break
			}

			value = paren
			i--
		}

		return value, stack[:i]
	}

	return nil, nil
}

func (scan *signatureScan) forwarded(site fieldSite, parents []ast.Node) []resultUse {
	if len(parents) == 0 || site.fn == nil || site.test {
		return nil
	}

	if _, ok := parents[len(parents)-1].(*ast.ReturnStmt); !ok {
		return nil
	}

	for _, n := range parents {
		if _, ok := n.(*ast.FuncLit); ok {
			return nil
		}
	}

	// A deferred call may read a named return before the caller can.
	if len(site.fn.Type.Results.List[0].Names) > 0 {
		return nil
	}

	return scan.outputs(site.pkg.TypesInfo.Defs[site.fn.Name])
}

func (scan *signatureScan) outputs(obj types.Object) []resultUse {
	if sig := scan.functions[deadCodeObjectKey(obj)]; sig != nil {
		return sig.slots
	}

	return nil
}

type resultCall struct {
	scan    *signatureScan
	site    fieldSite
	value   ast.Expr
	parents []ast.Node
}

func (call resultCall) record(
	use *resultUse,
	index int,
	forward []resultUse,
) {
	if use.observed {
		return
	}
	// A generic result may implement error only at this instantiation.
	value, site := call.value, call.site
	if protectedResult(site.pkg.TypesInfo.TypeOf(value), index) {
		use.observed = true
		return
	}

	parent := call.parents[len(call.parents)-1]
	if ret, ok := parent.(*ast.ReturnStmt); ok {
		if dst, found := resultOffset(ret.Results, value, index, len(forward)); found {
			forward[dst].forwards = append(forward[dst].forwards, use)
			return
		}
	}

	if discardsResult(parent, value, index) {
		if !site.test && use.discard == "" {
			use.discard = site.callerName()
		}

		return
	}

	if site.test {
		ssaCall, uses := call.scan.calls.lookup(call.site, call.value)
		check, unknown := uses.TestResult(ssaCall, index, site.pkg.FSet, call.scan.lookup.Stable)
		use.test.merge(
			testDemand{name: testSource(site.pkg, site.fn), check: check, unknown: unknown},
		)
	} else {
		use.observed = !call.forward(use, index)
	}
}

// The usage walk visits all references in a declaration together. Keep only
// the current function's calls, including those inside its function literals.
type callIndex struct {
	program *ssa.Program
	decl    *ast.FuncDecl
	calls   map[token.Pos]*ssa.Call
	nested  map[ast.Node]bool
	uses    observe.Uses
}

func (idx *callIndex) lookup(site fieldSite, expr ast.Expr) (*ssa.Call, observe.Uses) {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || site.fn == nil {
		return nil, nil
	}

	idx.index(site)

	return idx.calls[call.Lparen], idx.uses
}

func (idx *callIndex) index(site fieldSite) {
	if idx.decl != site.fn {
		idx.decl = site.fn
		idx.calls = make(map[token.Pos]*ssa.Call)
		idx.nested = make(map[ast.Node]bool)
		idx.uses = make(observe.Uses)

		if fn, ok := site.pkg.TypesInfo.Defs[site.fn.Name].(*types.Func); ok {
			idx.add(idx.program.FuncValue(fn))
		}
	}
}

func (idx *callIndex) add(fn *ssa.Function) {
	if fn == nil {
		return
	}

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			if call, ok := ins.(*ssa.Call); ok && call.Pos().IsValid() {
				idx.calls[call.Pos()] = call
			}
		}
	}

	for _, child := range fn.AnonFuncs {
		idx.nested[child.Syntax()] = true
		idx.add(child)
	}
}

// A reached comparison can reject a replacement even if other parts
// of the test are opaque. An opaque use vetoes a claim of no observation.
type testDemand struct {
	name    string
	check   string
	unknown bool
}

func (d *testDemand) merge(other testDemand) bool {
	before := *d
	if d.name == "" || (d.check == "" && other.check != "") {
		d.name, d.check = other.name, other.check
	}

	d.unknown = d.unknown || other.unknown

	return before != *d
}

// Follow an evaluated, local result through total operations only. A control
// decision, possible panic, pointer write, call or escape can observe it even
// when the function's own return values go unread.
func (call resultCall) forward(use *resultUse, slot int) bool {
	if call.site.fn == nil {
		return false
	}

	info := call.site.pkg.TypesInfo
	obj := info.Defs[call.site.fn.Name]

	ssaCall, uses := call.scan.calls.lookup(call.site, call.value)
	if ssaCall == nil || ssaCall.Parent().Object() != obj {
		return false
	}

	targets, known := uses.ReturnedThrough(ssaCall, slot, nil)
	if !known {
		return false
	}

	if len(targets) == 0 {
		if use.discard == "" {
			use.discard = call.site.fn.Name.Name
		}

		return true
	}

	outputs := call.scan.outputs(obj)
	if len(outputs) == 0 {
		return false
	}

	for _, index := range targets {
		outputs[index].forwards = append(outputs[index].forwards, use)
	}

	return true
}

func protectedResult(typ types.Type, index int) bool {
	if tuple, ok := typ.(*types.Tuple); ok {
		if index >= tuple.Len() {
			return true
		}

		typ = tuple.At(index).Type()
	} else if typ == nil || index != 0 {
		return true
	}

	if _, generic := types.Unalias(typ).(*types.TypeParam); generic {
		return true
	}
	// Error() T can become Error() string in a caller of a generic helper.
	obj, _, _ := types.LookupFieldOrMethod(typ, false, nil, "Error")
	_, method := obj.(*types.Func)

	return method
}

func resultOffset(values []ast.Expr, value ast.Expr, index, count int) (int, bool) {
	start := slices.Index(values, value)
	return start + index, start >= 0 && start+index < count
}

func discardsResult(parent ast.Node, value ast.Expr, index int) bool {
	switch n := parent.(type) {
	case *ast.ExprStmt, *ast.GoStmt, *ast.DeferStmt:
		return true
	case *ast.ValueSpec:
		// A typed declaration may constrain a function's signature.
		if n.Type != nil {
			return false
		}
	}

	return blankTarget(parent, value, index)
}

// A comma-ok check may discard the value and still observe presence.
func allTargetsBlank(info *types.Info, parent ast.Node, value ast.Expr) bool {
	count := 1
	if tuple, ok := info.TypeOf(value).(*types.Tuple); ok {
		count = tuple.Len()
	}

	for i := range count {
		if !blankTarget(parent, value, i) {
			return false
		}
	}

	return true
}

func blankTarget(parent ast.Node, value ast.Expr, index int) bool {
	switch n := parent.(type) {
	case *ast.AssignStmt:
		i, ok := resultOffset(n.Rhs, value, index, len(n.Lhs))
		if !ok {
			return false
		}

		dst, ok := ast.Unparen(n.Lhs[i]).(*ast.Ident)

		return ok && dst.Name == "_"
	case *ast.ValueSpec:
		i, ok := resultOffset(n.Values, value, index, len(n.Names))
		return ok && n.Names[i].Name == "_"
	}

	return false
}

// A result can have multiple consumers and be forwarded around a cycle.
// Each fact is added at most once to any position. A real production
// observation or an uncertain signature always vetoes a finding.
func (scan *signatureScan) propagate(candidates map[string]deadCodeDecl) {
	var pending []*resultUse

	for _, key := range slices.Sorted(maps.Keys(scan.functions)) {
		sig := scan.functions[key]
		if sig.helper != nil {
			continue
		}

		fn := candidates[key].obj.(*types.Func)

		sig.fixed = sig.fixed || scan.dynamicMethod(fn)
		if sig.fixed || sig.caller == "" {
			scan.inputs.Forget(sig.params)
		}

		for i := range sig.slots {
			use := &sig.slots[i]
			if sig.fixed {
				use.observed = true
			}

			if len(use.forwards) > 0 {
				pending = append(pending, use)
			}
		}
	}

	for len(pending) > 0 {
		use := pending[0]
		pending = pending[1:]

		for _, next := range use.forwards {
			if next.inherit(use) {
				pending = append(pending, next)
			}
		}
	}
}

func (use *resultUse) inherit(parent *resultUse) bool {
	if use.observed {
		return false
	}

	if parent.observed {
		use.observed = true
		return true
	}

	changed := false

	if use.discard == "" && parent.discard != "" {
		use.discard = parent.discard
		changed = true
	}

	return use.test.merge(parent.test) || changed
}

// This is a conditional review estimate. Count the largest group starting
// with an early return controlled by this field. Do not add overlapping
// estimates or assume that a missing direct assignment rules out a write.
func (graph *deadCodeGraph) guardedGroup(
	sites []fieldSite,
	tests map[string]string,
) (deadCodeGroup, fieldSite) {
	var (
		largest deadCodeGroup
		guard   fieldSite
	)

	for _, site := range sites {
		if site.test || site.sel == nil || site.fn == nil || !site.returnsForZero() {
			continue
		}

		key := deadCodeObjectKey(site.pkg.TypesInfo.Defs[site.fn.Name])
		if _, live := graph.live[key]; !live {
			continue
		}

		group := deadCodeGroup{root: graph.candidates[key]}
		group.include(group.root, tests[key])

		changed, _ := graph.newlyUnused(deadCodeEdges{key: graph.edges[key]}, nil, "")
		for _, child := range changed {
			group.include(graph.candidates[child], tests[child])
		}

		if group.lines > largest.lines {
			largest = group
			guard = site
		}
	}

	return largest, guard
}
