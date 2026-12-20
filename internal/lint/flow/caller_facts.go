package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"

	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const everyCallerText = "every caller of"

// paramFact is what one argument guarantees for its parameter.
type paramFact struct {
	nonNil   bool
	nonEmpty bool
	value    *Scalar
	fields   []fieldFact
	bounds   []argumentBound
}

func (f paramFact) meet(other paramFact) paramFact {
	out := paramFact{nonNil: f.nonNil && other.nonNil, nonEmpty: f.nonEmpty && other.nonEmpty}
	if f.value != nil && other.value != nil && *f.value == *other.value {
		out.value = f.value
	}

	for _, field := range f.fields {
		if slices.Contains(other.fields, field) {
			out.fields = append(out.fields, field)
		}
	}

	if out.value == nil {
		out.commonBounds(f.orderedBounds(), other.orderedBounds())
	}

	return out
}

// A target is a function or a callback parameter used exclusively
// in direct calls. Every use, including test code, must be accounted for.
type callerTarget struct {
	name     string
	sig      *types.Signature
	body     *ast.BlockStmt
	callback callbackID
	calls    []*ast.CallExpr
	facts    []paramFact
	shared   []observe.Shared
	examples *callExamples
	external *observe.Calls
	observed bool
}

func mergeArguments(current, facts []paramFact) []paramFact {
	if current == nil {
		return facts
	}

	for index := range current {
		current[index] = current[index].meet(facts[index])
	}

	return current
}

// Keep the production join and one input per direct test call. Neither
// contributes assumptions to the normal walk, which still checks all calls.
type callExamples struct {
	production []paramFact
	tests      map[*ast.CallExpr]*testInput
	order      []*testInput
}

type testInput struct {
	name  string
	facts []paramFact
}

func (t *callerTarget) addTestCall(call *ast.CallExpr, stack []ast.Node) {
	if t.callback.key != "" {
		return
	}

	if t.examples == nil {
		t.examples = &callExamples{tests: make(map[*ast.CallExpr]*testInput)}
	}

	input := &testInput{name: "a package-level test fixture"}

	for _, n := range stack {
		if fn, ok := n.(*ast.FuncDecl); ok {
			input.name = fn.Name.Name
			break
		}
	}

	t.examples.tests[call] = input
	t.examples.order = append(t.examples.order, input)
}

func (e *callExamples) record(call *ast.CallExpr, facts []paramFact) {
	dst := &e.production
	if input := e.tests[call]; input != nil {
		dst = &input.facts
	}

	// The normal caller join will mutate its own slice.
	if *dst == nil {
		*dst = slices.Clone(facts)
		return
	}

	*dst = mergeArguments(*dst, facts)
}

// Callback facts are local to a run. Argument positions and field names
// travel between packages, never type objects from another type checker.
type callbackID struct {
	key   string
	index int
}

type Callbacks map[callbackID][]paramFact

type callbackLiteral struct {
	id   callbackID
	lit  *ast.FuncLit
	name string
}

type callerFacts struct {
	*pureValues
	calls     *callFacts
	sites     map[*ast.CallExpr]*callerTarget
	observed  map[*ast.CallExpr]struct{}
	providers map[callbackID]*callerTarget
	literals  []callbackLiteral
	targets   map[*ast.BlockStmt]*callerTarget
	before    map[*ast.BlockStmt][]*ast.BlockStmt
	inputs    Inputs
	outgoing  []*ast.BlockStmt
	ready     map[*ast.BlockStmt]bool
}

func collectCallerTargets(pkg *Package, calls *callFacts, inputs Inputs) *callerFacts {
	targets := make(map[types.Object]*callerTarget)
	closed := make(map[*ast.BlockStmt]*callerTarget)

	for _, file := range pkg.Files {
		if calls.q.inTest(file) {
			continue
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}

			sig := obj.Signature()

			sites, known := pkg.Callers[obj]
			if privateCallee(obj) {
				targets[obj] = &callerTarget{
					name:   obj.Name(),
					sig:    sig,
					body:   fn.Body,
					shared: sites.Shared,
				}
			} else if known {
				closed[fn.Body] = &callerTarget{
					name: obj.Name(), sig: sig, body: fn.Body,
					shared: sites.Shared, external: &sites,
				}
			}

			collectCallbackParams(targets, obj, fn.Body)
		}
	}

	c := &callerFacts{
		pureValues: calls.q.pure,
		calls:      calls,
		sites:      make(map[*ast.CallExpr]*callerTarget),
		observed:   make(map[*ast.CallExpr]struct{}),
		providers:  make(map[callbackID]*callerTarget),
		targets:    closed,
		before:     make(map[*ast.BlockStmt][]*ast.BlockStmt),
		inputs:     inputs,
		ready:      make(map[*ast.BlockStmt]bool, len(calls.q.pure.bodies)),
	}
	for _, body := range c.bodies {
		c.ready[body] = true
	}

	c.indexUses(pkg, targets)

	return c
}

// Join only after the callers have run. A skipped or unsupported site
// still participates, with only its original argument information.
func (t *callerTarget) joinExternal(inputs Inputs) {
	calls := t.external
	t.external = nil
	examples := &callExamples{}

	for _, site := range calls.Sites {
		facts := inputs.arguments(site)
		switch {
		case site.Test == "":
			examples.record(nil, facts)
		case len(site.Rows) == 0:
			examples.order = append(
				examples.order,
				&testInput{name: site.Test, facts: slices.Clone(facts)},
			)
		default:
			for i, args := range site.Rows {
				name := fmt.Sprintf("%s (table row %d)", site.Test, i+1)
				examples.order = append(
					examples.order,
					&testInput{name: name, facts: inputFacts(args)},
				)
			}
		}

		t.facts = mergeArguments(t.facts, facts)
	}

	for _, i := range calls.Fixed {
		t.facts[i] = paramFact{}
	}

	if len(examples.order) > 0 {
		t.examples = examples
	}
}

func inputFacts(args []observe.Input) []paramFact {
	facts := make([]paramFact, len(args))
	for i, arg := range args {
		facts[i] = inputFact(arg)
	}

	return facts
}

func (in Inputs) arguments(site observe.Invocation) []paramFact {
	facts := inputFacts(site.Args)

	source := in[site.Call]
	if source == nil || !source.observed {
		return facts
	}

	for i, fact := range source.facts {
		fact.nonNil = fact.nonNil || facts[i].nonNil
		if fact.value == nil {
			fact.value = facts[i].value
		}

		facts[i] = fact
	}

	return facts
}

func inputFact(arg observe.Input) paramFact {
	if arg.IsNil() {
		return scalarParam(nilScalar)
	}

	if arg.Value != nil {
		if v, ok := scalarFromConstantValue(arg.Value); ok {
			return scalarParam(v)
		}
	}

	return paramFact{nonNil: arg.NonNil}
}

func collectCallbackParams(
	targets map[types.Object]*callerTarget,
	fn *types.Func,
	body *ast.BlockStmt,
) {
	sig := fn.Signature()
	if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
		return
	}

	for i := range fixedParams(sig) {
		param := sig.Params().At(i)

		cb, ok := param.Type().Underlying().(*types.Signature)
		if !ok || cb.Params().Len() == 0 || cb.Variadic() {
			continue
		}

		targets[param] = &callerTarget{
			sig: cb, body: body,
			callback: callbackID{key: smellcheck.FuncObjectKey(fn), index: i},
		}
	}
}

// A private method can still be invoked through an interface declared
// in this package. The use index checks those while collecting calls.
func privateCallee(fn *types.Func) bool {
	sig := fn.Signature()

	return !fn.Exported() && fn.Name() != "init" && fn.Name() != "main" &&
		(sig.Params().Len() > 0 || sig.Recv() != nil)
}

func recordInterfaceMethods(names map[string]bool, iface *ast.InterfaceType) {
	for _, method := range iface.Methods.List {
		for _, name := range method.Names {
			names[name.Name] = true
		}
	}
}

func fixedParams(sig *types.Signature) int {
	count := sig.Params().Len()
	if sig.Variadic() {
		count--
	}

	return count
}

// Inspect every use, including bound method values and callbacks that
// escape. Only the calls to a candidate need a caller edge.
func (c *callerFacts) indexUses(pkg *Package, targets map[types.Object]*callerTarget) {
	owners := make(map[*ast.CallExpr]*ast.BlockStmt)
	production := make(map[*callerTarget]bool)
	ifaceMethods := make(map[string]bool)

	for _, file := range pkg.Files {
		test := c.q.inTest(file)

		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			switch n := node.(type) {
			case *ast.InterfaceType:
				recordInterfaceMethods(ifaceMethods, n)
			case *ast.CallExpr:
				return c.indexCall(n, stack)
			case *ast.Ident:
				obj := pkg.TypesInfo.Uses[n]
				if fn, ok := obj.(*types.Func); ok {
					obj = fn.Origin()
				}

				target := targets[obj]
				if target == nil {
					return true
				}

				call, owner := directCallSite(n, stack)
				if !argumentsMatch(pkg.TypesInfo, call, target.sig) {
					delete(targets, obj)
					return true
				}

				owners[call] = owner

				target.calls = append(target.calls, call)
				if !test {
					production[target] = true
				} else if pkg.Callers != nil {
					target.addTestCall(call, stack)
				}
			}

			return true
		})
	}

	for _, target := range targets {
		if production[target] {
			c.addTarget(target, owners, ifaceMethods)
		}
	}
}

func directCallSite(id *ast.Ident, stack []ast.Node) (*ast.CallExpr, *ast.BlockStmt) {
	for i, node := range slices.Backward(stack) {
		switch n := node.(type) {
		case *ast.CallExpr:
			if calleeIdent(n.Fun) == id {
				return n, enclosingBody(stack[:i])
			}

			return nil, nil
		case *ast.FuncDecl, *ast.FuncLit:
			return nil, nil
		}
	}

	return nil, nil
}

func enclosingBody(stack []ast.Node) *ast.BlockStmt {
	for _, node := range slices.Backward(stack) {
		switch n := node.(type) {
		case *ast.FuncDecl:
			return n.Body
		case *ast.FuncLit:
			return n.Body
		}
	}

	return nil
}

func (c *callerFacts) indexInput(call *ast.CallExpr, site *callerTarget, stack []ast.Node) {
	sig, ok := c.q.info.TypeOf(call.Fun).(*types.Signature)
	if !ok || sig.Variadic() || !argumentsMatch(c.q.info, call, sig) {
		return
	}

	site.sig = sig
	c.sites[call] = site

	owner := enclosingBody(stack)
	if owner == nil {
		return
	}

	fn, _ := c.q.info.Uses[calleeIdent(call.Fun)].(*types.Func)
	if fn == nil || fn.Pkg() != c.q.typesPkg {
		c.outgoing = append(c.outgoing, owner)
		return
	}

	if target := c.sources[smellcheck.FuncObjectKey(fn)].decl; target != nil {
		c.before[target.Body] = append(c.before[target.Body], owner)
	}
}

func (c *callerFacts) addTarget(
	t *callerTarget,
	owners map[*ast.CallExpr]*ast.BlockStmt,
	ifaceMethods map[string]bool,
) {
	if t.sig.Recv() != nil && ifaceMethods[t.name] {
		return
	}

	if t.callback.key != "" {
		c.providers[t.callback] = t
	} else {
		c.targets[t.body] = t
	}

	for _, call := range t.calls {
		c.sites[call] = t
		if owner := owners[call]; owner != nil && t.callback.key == "" {
			c.before[t.body] = append(c.before[t.body], owner)
		}
	}
}

func (c *callerFacts) indexCall(call *ast.CallExpr, stack []ast.Node) bool {
	// Constant calls such as unsafe.Sizeof evaluate no arguments.
	if c.q.info.Types[call].Value != nil {
		return false
	}

	if site := c.inputs[call]; site != nil {
		c.indexInput(call, site, stack)
	}

	for index, arg := range call.Args {
		lit, ok := ast.Unparen(arg).(*ast.FuncLit)
		if !ok {
			continue
		}

		fn, key, ok := c.q.implementationCall(call)
		if !ok || !argumentsMatch(c.q.info, call, fn.Signature()) || fn != fn.Origin() {
			continue
		}

		c.literals = append(c.literals, callbackLiteral{callbackID{key, index}, lit, fn.Name()})
	}

	return true
}

func argumentsMatch(info *types.Info, call *ast.CallExpr, sig *types.Signature) bool {
	if call == nil || call.Ellipsis.IsValid() || len(call.Args) < fixedParams(sig) ||
		isMethodExpr(info, call.Fun) {
		return false
	}

	// In f(pair()), a single expression can supply the fixed parameter
	// AND a variadic argument.
	if len(call.Args) == 1 {
		_, tuple := info.TypeOf(call.Args[0]).(*types.Tuple)
		return !tuple
	}

	return true
}

func calleeIdent(fun ast.Expr) *ast.Ident {
	switch fun := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return fun
	case *ast.SelectorExpr:
		return fun.Sel
	case *ast.IndexExpr:
		return calleeIdent(fun.X)
	case *ast.IndexListExpr:
		return calleeIdent(fun.X)
	default:
		return nil
	}
}

func isMethodExpr(info *types.Info, fun ast.Expr) bool {
	sel, ok := ast.Unparen(fun).(*ast.SelectorExpr)

	return ok && info.Selections[sel] != nil && info.Selections[sel].Kind() == types.MethodExpr
}

func (q *exprQuery) inTest(node ast.Node) bool {
	return q.testOnly || q.fset != nil &&
		strings.HasSuffix(q.fset.PositionFor(node.Pos(), false).Filename, "_test.go")
}

func (c *callerFacts) observe(st state, call *ast.CallExpr) {
	target := c.sites[call]
	if target == nil {
		return
	}

	c.observed[call] = struct{}{}
	target.observed = true
	c.record(target, call, &st)
}

// A guard edit can start evaluating an expression on additional paths.
// Include them before computing caller guarantees, even if a later walk
// with caller facts is the one that proves the edit. The original call
// must still be observed separately on the paths that already reach it.
func (c *callerFacts) includePaths(expr ast.Expr, states []state) {
	if c == nil {
		return
	}

	ast.Inspect(expr, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if target := c.sites[call]; target != nil {
			for i := range states {
				c.record(target, call, &states[i])
			}
		}

		return true
	})
}

func (c *callerFacts) record(target *callerTarget, call *ast.CallExpr, st *state) {
	sig := target.sig
	n := sig.Params().Len()
	values := argumentValues{facts: make([]paramFact, n, n+1)}
	observe := func(i int, arg ast.Expr) {
		typ := callParameter(sig, i).Type()
		fact, x := c.argumentFact(st, typ, call, arg)

		values.facts[i] = fact
		if x != nil && n <= defaultMaxStates {
			values.collect(c.pureValues, i, typ, x)
		}
	}

	fixed := fixedParams(sig)
	for index := range fixed {
		observe(index, call.Args[index])
	}

	// Go passes a nil slice when no variadic arguments are supplied.
	if sig.Variadic() && len(call.Args) == fixed {
		values.facts[fixed] = paramFact{value: &nilScalar}
	}

	if recv := sig.Recv(); recv != nil {
		values.facts = append(values.facts, paramFact{})

		if arg, s := c.q.directReceiver(call); s != nil {
			// A pointer receiver can be nil. An implicit & on a value cannot.
			if ptr, ok := recv.Type().(*types.Pointer); ok &&
				types.Identical(ptr.Elem(), s.Recv()) {
				values.facts[n] = paramFact{nonNil: true}
			} else {
				observe(n, arg)
			}
		}
	}

	c.propagateArguments(st, &values)

	if target.examples != nil {
		target.examples.record(call, values.facts)
	}

	target.facts = mergeArguments(target.facts, values.facts)
}

func (c *callerFacts) argumentFact(
	st *state,
	typ types.Type,
	call *ast.CallExpr,
	arg ast.Expr,
) (paramFact, *term) {
	if !c.q.preservesValue(typ, arg) {
		return paramFact{}, nil
	}

	fact := exprFact(c.q, arg)
	if st == nil {
		return fact, nil
	}
	// A local slice can have been reassigned before the guard. Use its
	// current header only if no sibling or escaped address can change it.
	x := c.q.stableValue(arg)
	if x == nil {
		if copiesLength(typ) {
			sym, ok := c.q.symbolOf(arg)

			_, escapes := c.q.indirectWrites[sym.root]
			if ok && sym.key == sym.root && !escapes && !c.q.writesOf(call).out[sym.root] {
				return c.stateFact(*st, arg, fact), nil
			}
		}

		return fact, nil
	}

	return c.stateFact(*st, arg, fact), x
}

// Keep the receiver after the ordinary parameters so a proven
// relation can name a receiver on either side of the comparison.
func callParameter(sig *types.Signature, i int) *types.Var {
	if i == sig.Params().Len() {
		return sig.Recv()
	}

	return sig.Params().At(i)
}

func scalarParam(v Scalar) paramFact {
	return paramFact{value: &v, nonNil: v.Kind != ScalarNil}
}

// exprFact is what the syntax of expr alone proves about its value.
func exprFact(q *exprQuery, expr ast.Expr) paramFact {
	expr = ast.Unparen(expr)
	out := paramFact{}

	if value, ok := q.scalarOf(expr); ok {
		return scalarParam(value)
	}

	switch expr := expr.(type) {
	case *ast.UnaryExpr:
		out.nonNil = expr.Op == token.AND
	case *ast.CompositeLit:
		out.nonNil = true
		out.nonEmpty = len(expr.Elts) > 0 && hasNilLen(q.info.TypeOf(expr))
	case *ast.FuncLit:
		out.nonNil = true
	case *ast.CallExpr:
		out.nonNil = q.nonNilConstructor(expr)
	}

	return out
}

func (q *exprQuery) nonNilConstructor(call *ast.CallExpr) bool {
	builtin := astutil.BuiltinName(q.info, call)
	if builtin == "new" || builtin == "make" {
		return true
	}

	fn, _ := q.info.ObjectOf(calleeIdent(call.Fun)).(*types.Func)

	return observe.ErrorConstructor(fn)
}

func (c *callerFacts) stateFact(st state, arg ast.Expr, out paramFact) paramFact {
	sym, ok := c.q.symbolOf(arg)
	if !ok {
		return out
	}

	f := st.facts[sym.key]
	if f.exact != nil && out.value == nil {
		value := f.exact.value
		out.value = &value
		out.nonNil = out.nonNil || value.Kind != ScalarNil
	}

	if _, ok := f.not[nilScalar]; ok {
		out.nonNil = true
	}

	if st.facts[lenSymbolForBase(sym).key].excludes(zeroScalar) {
		out.nonEmpty = true
		out.nonNil = true
	}

	if _, ok := sym.typ.Underlying().(*types.Struct); ok {
		out.fields = st.order.fieldFacts(c.q.stableValue(arg))
		out.fields = copiedFields(st, sym, out.fields)
	}

	return out
}

var (
	nilScalar  = Scalar{Kind: ScalarNil, Text: nilText}
	zeroScalar = Scalar{Kind: ScalarInt, Text: zeroIntText}
)

// callerSeed is a target's start state from the facts its callers guarantee.
type callerSeed struct {
	state   state
	because string
}

func (c *callerFacts) bindLiteral(binding callbackLiteral, imported Callbacks) bool {
	lit := binding.lit
	sig := c.q.info.TypeOf(lit).Underlying().(*types.Signature)

	t := &callerTarget{sig: sig, body: lit.Body, name: "the callback to " + binding.name}
	if provider := c.providers[binding.id]; provider != nil {
		t.callback = binding.id
		c.before[t.body] = append(c.before[t.body], provider.body)
	} else if facts := imported[binding.id]; len(facts) == sig.Params().Len() && len(facts) > 0 {
		t.facts = facts
	} else {
		return false
	}

	c.targets[t.body] = t

	return true
}

func (c *callerFacts) complete(target *callerTarget) {
	if target.external != nil {
		target.joinExternal(c.inputs)
	}

	for _, call := range target.calls {
		if _, ok := c.observed[call]; !ok {
			c.record(target, call, nil)
		}
	}

	// Several callbacks may share one provider. Syntax on unobserved
	// edges is conservative even if a recursive edge is visited later.
	target.calls = nil
	if target.facts == nil && len(target.shared) > 0 {
		target.facts = make([]paramFact, len(target.shared))
	}

	for i, extra := range target.shared {
		target.facts[i].refine(extra)
	}

	target.shared = nil
}

// Each analysis has already joined every caller. Keep the facts from
// either proof, separate from the examples for individual test calls.
func (f *paramFact) refine(extra observe.Shared) {
	base := inputFact(extra.Input)
	f.nonEmpty = f.nonEmpty || extra.NonEmpty

	f.nonNil = f.nonNil || base.nonNil
	if f.value == nil {
		f.value = base.value
	}

	for _, v := range extra.Fields {
		fact := inputFact(v.Value)

		field := fieldFact{field: v.Name, value: nilScalar}
		switch {
		case fact.value != nil:
			field.value, field.equal = *fact.value, true
		case !fact.nonNil:
			continue
		}

		if !slices.Contains(f.fields, field) {
			f.fields = append(f.fields, field)
		}
	}
}

func (c *callerFacts) seed(target *callerTarget) (callerSeed, bool) {
	if target == nil {
		return callerSeed{}, false
	}

	if provider := c.providers[target.callback]; provider != nil {
		c.complete(provider)
		target.facts = provider.facts
	} else {
		c.complete(target)
	}

	return c.seedState(target, target.facts)
}

func (c *callerFacts) seedState(target *callerTarget, facts []paramFact) (callerSeed, bool) {
	st := newState()
	name := target.name
	texts := make([]string, 0, len(facts))
	orderProof := &evidence{callers: name}

	var bounds []string

	add := func(sym symbol, value Scalar, equal bool, pos token.Pos) bool {
		op := "!="
		if equal {
			op = "=="
		}

		why := evidence{pos: pos, text: relationText(sym, op, value), callers: name}
		texts = append(texts, strconv.Quote(why.text))

		var ok bool
		if equal {
			st, ok = setExact(st, sym, value, why)
		} else {
			st, ok = addNot(st, sym, value, why)
		}

		return ok
	}

	for index, fact := range facts {
		param := callParameter(target.sig, index)

		if !fact.seed(param, add) {
			return callerSeed{}, false
		}

		for _, bound := range fact.bounds {
			if cmp, text, ok := c.bindBound(&st, target.sig, param, bound); ok {
				st.order = st.order.with(assumption{comparison: cmp, caller: orderProof})

				bounds = append(bounds, text)

				if quoted := strconv.Quote(text); !slices.Contains(texts, quoted) {
					texts = append(texts, quoted)
				}
			}
		}
	}

	// A transitive comparison can need more than the last edge visited.
	orderProof.text = strings.Join(bounds, " && ")

	return callerSeed{
		state: st,
		because: fmt.Sprintf(
			"%s %s guarantees %s",
			everyCallerText,
			name,
			strings.Join(texts, ", "),
		),
	}, len(texts) > 0
}

func (f paramFact) seed(param *types.Var, add func(symbol, Scalar, bool, token.Pos) bool) bool {
	sym := symbolForObject(param)

	for _, field := range f.fields {
		child, ok := parameterField(sym, field.field)
		if !ok {
			continue
		}

		if !add(child, field.value, field.equal, param.Pos()) {
			return false
		}
	}

	switch {
	case f.value != nil:
		return add(sym, *f.value, true, param.Pos())
	case f.nonEmpty && copiesLength(param.Type()):
		return add(lenSymbolForBase(sym), zeroScalar, false, param.Pos())
	case f.nonNil && isPointerLike(param.Type()):
		return add(sym, nilScalar, false, param.Pos())
	default:
		return true
	}
}

func (c *callerFacts) decisionsFor(body *ast.BlockStmt, start state) decisions {
	probe := newPathWalker(c.q, c.calls, discardFinding)
	probe.cond.decisions = make(decisions)
	probe.execBlock(body.List, []state{start})

	return probe.cond.decisions
}

// Compare the same condition under two input sets. Losing a fact when
// joining test calls is insufficient: a test must force the opposite value.
func (c *callerFacts) compareTestCalls(t *callerTarget, walker *pathWalker) {
	seed, ok := c.seedState(t, t.examples.production)
	if !ok {
		return
	}

	production := c.decisionsFor(t.body, seed.state)
	maps.DeleteFunc(production, func(_ ast.Expr, outcome triState) bool {
		return outcome == triUnknown
	})

	seen := []state{seed.state}
	for _, example := range t.examples.order {
		if len(production) == 0 || len(seen) > int(c.calls.budget) {
			return
		}

		other, known := c.seedState(t, example.facts)
		if !known {
			continue
		}

		if slices.ContainsFunc(seen, other.state.same) {
			continue
		}

		seen = append(seen, other.state)

		for expr, outcome := range c.decisionsFor(t.body, other.state) {
			want := production[expr]
			if want == triUnknown || outcome == triUnknown || want == outcome {
				continue
			}

			walker.reportTestGuard(expr, t, example.name, want, outcome)
			delete(production, expr)
		}
	}
}
