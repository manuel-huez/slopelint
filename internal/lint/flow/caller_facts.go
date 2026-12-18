package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	smellcheck "github.com/manuel-huez/slopelint/internal/lint/smells"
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

	out.bounds = commonBounds(f.bounds, other.bounds)

	return out
}

// A target is a private function or a callback parameter used exclusively
// in direct calls. Every use, including test code, must be accounted for.
type callerTarget struct {
	name     string
	sig      *types.Signature
	body     *ast.BlockStmt
	callback callbackID
	calls    []*ast.CallExpr
	facts    []paramFact
	seen     bool
}

func (t *callerTarget) meet(facts []paramFact) {
	if !t.seen {
		t.facts, t.seen = facts, true
		return
	}

	for index := range t.facts {
		t.facts[index] = t.facts[index].meet(facts[index])
	}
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
	budget    stateBudget
	sites     map[*ast.CallExpr]*callerTarget
	observed  map[*ast.CallExpr]struct{}
	providers map[callbackID]*callerTarget
	literals  []callbackLiteral
	targets   map[*ast.BlockStmt]*callerTarget
	before    map[*ast.BlockStmt][]*ast.BlockStmt
}

func collectCallerTargets(pkg *Package, calls *callFacts) *callerFacts {
	targets := make(map[types.Object]*callerTarget)

	for _, file := range pkg.Files {
		if isTestFile(pkg.FSet, file) {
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
			if privateCallee(obj) {
				targets[obj] = &callerTarget{name: obj.Name(), sig: sig, body: fn.Body}
			}

			collectCallbackParams(targets, obj, fn.Body)
		}
	}

	c := &callerFacts{
		pureValues: calls.q.pure,
		budget:     calls.budget,
		sites:      make(map[*ast.CallExpr]*callerTarget),
		observed:   make(map[*ast.CallExpr]struct{}),
		providers:  make(map[callbackID]*callerTarget),
		targets:    make(map[*ast.BlockStmt]*callerTarget),
		before:     make(map[*ast.BlockStmt][]*ast.BlockStmt),
	}
	c.indexUses(pkg, targets)

	return c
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
		test := isTestFile(pkg.FSet, file)
		ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
			switch n := node.(type) {
			case *ast.InterfaceType:
				recordInterfaceMethods(ifaceMethods, n)
			case *ast.CallExpr:
				c.collectLiterals(n)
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
				production[target] = production[target] || !test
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
	var call *ast.CallExpr

	for _, node := range slices.Backward(stack) {
		switch n := node.(type) {
		case *ast.CallExpr:
			if call == nil {
				if calleeIdent(n.Fun) != id {
					return nil, nil
				}

				call = n
			}
		case *ast.FuncDecl:
			return call, n.Body
		case *ast.FuncLit:
			return call, n.Body
		}
	}

	return call, nil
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

func (c *callerFacts) collectLiterals(call *ast.CallExpr) {
	for index, arg := range call.Args {
		lit, ok := ast.Unparen(arg).(*ast.FuncLit)
		if !ok {
			continue
		}

		fn, key, ok := c.q.calledFunc(call)
		if !ok || !argumentsMatch(c.q.info, call, fn.Signature()) || fn != fn.Origin() {
			continue
		}

		c.literals = append(c.literals, callbackLiteral{callbackID{key, index}, lit, fn.Name()})
	}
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

func isTestFile(fset *token.FileSet, file *ast.File) bool {
	return strings.HasSuffix(fset.Position(file.Pos()).Filename, "_test.go")
}

func (c *callerFacts) observe(st state, call *ast.CallExpr) {
	target := c.sites[call]
	if target == nil {
		return
	}

	c.observed[call] = struct{}{}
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
	fixed := fixedParams(sig)

	facts := make([]paramFact, sig.Params().Len())
	for index := range fixed {
		facts[index] = c.argumentFact(st, sig.Params().At(index), call.Args[index])
	}

	if st != nil {
		c.relateArguments(*st, call.Args[:fixed], sig, facts)
	}

	// Go passes a nil slice when no variadic arguments are supplied.
	if sig.Variadic() && len(call.Args) == fixed {
		facts[fixed].value = &nilScalar
	}

	if recv := sig.Recv(); recv != nil {
		facts = append(facts, c.receiverFact(st, recv, call))
	}

	target.meet(facts)
}

func (c *callerFacts) receiverFact(
	st *state,
	recv *types.Var,
	call *ast.CallExpr,
) paramFact {
	arg, s := c.q.directReceiver(call)
	if s == nil {
		return paramFact{}
	}

	// A pointer receiver can be nil. An implicit & on a value cannot.
	if ptr, ok := recv.Type().(*types.Pointer); ok && types.Identical(ptr.Elem(), s.Recv()) {
		return paramFact{nonNil: true}
	}

	return c.argumentFact(st, recv, arg)
}

func (c *callerFacts) argumentFact(
	st *state,
	param *types.Var,
	arg ast.Expr,
) paramFact {
	if !c.q.preservesValue(param.Type(), arg) {
		return paramFact{}
	}

	fact := exprFact(c.q, arg)
	if st == nil {
		return fact
	}

	// Only unaliased local values survive sibling argument effects.
	// In particular, a call can change a captured or global variable
	// without mentioning it at the call site.
	if c.q.stableValue(arg) == nil {
		return fact
	}

	return c.stateFact(*st, arg, fact)
}

// exprFact is what the syntax of expr alone proves about its value.
func exprFact(q *exprQuery, expr ast.Expr) paramFact {
	expr = ast.Unparen(expr)
	out := paramFact{}

	if value, ok := q.scalarOf(expr); ok {
		out.value = &value
		out.nonNil = value.Kind != ScalarNil

		return out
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
	builtin := calledBuiltin(q.info, call)
	if builtin == "new" || builtin == "make" {
		return true
	}

	fn, ok := q.info.ObjectOf(calleeIdent(call.Fun)).(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}

	return (fn.Pkg().Path() == "errors" && fn.Name() == "New") ||
		(fn.Pkg().Path() == "fmt" && fn.Name() == "Errorf")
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

	if _, ok := f.not[nilScalar.key()]; ok {
		out.nonNil = true
	}

	if _, ok := st.facts[lenSymbolForBase(sym).key].not[zeroScalar.key()]; ok {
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

// Each caller precedes its callees. Unknown closures and cycle back edges
// contribute only their argument syntax. Each body is walked once for facts.
func (c *callerFacts) walk(
	bodies []*ast.BlockStmt,
	imported Callbacks,
	visit func(*ast.BlockStmt, *callerTarget),
) Callbacks {
	ready := make(map[*ast.BlockStmt]bool, len(bodies))
	for _, body := range bodies {
		ready[body] = true
	}

	for _, binding := range c.literals {
		body := binding.lit.Body
		if c.bindLiteral(binding, imported) && !hasUnsupportedJumps(body) {
			bodies = append(bodies, body)
			ready[body] = true
		}
	}

	var walk func(*ast.BlockStmt)

	walk = func(body *ast.BlockStmt) {
		if !ready[body] {
			return
		}

		delete(ready, body)

		for _, caller := range c.before[body] {
			walk(caller)
		}

		visit(body, c.targets[body])
	}

	for _, body := range bodies {
		walk(body)
	}

	exported := make(Callbacks)

	for id, provider := range c.providers {
		c.complete(provider)
		exported[id] = provider.facts
	}

	return exported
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
	for _, call := range target.calls {
		if _, ok := c.observed[call]; !ok {
			c.record(target, call, nil)
		}
	}

	// Several callbacks may share one provider. Syntax on unobserved
	// edges is conservative even if a recursive edge is visited later.
	target.calls = nil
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

	return c.seedState(target)
}

func (c *callerFacts) seedState(target *callerTarget) (callerSeed, bool) {
	st := newState()
	name := target.name
	texts := make([]string, 0, len(target.facts))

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

	for index, fact := range target.facts {
		param := target.sig.Recv()
		if index < target.sig.Params().Len() {
			param = target.sig.Params().At(index)
		}

		if !fact.seed(param, add) {
			return callerSeed{}, false
		}

		for _, bound := range fact.bounds {
			if cmp, text, ok := c.bindBound(target.sig, index, bound); ok {
				st.order = st.order.with(assumption{comparison: cmp})

				texts = append(texts, strconv.Quote(text))
			}
		}
	}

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
		obj, index, indirect := types.LookupFieldOrMethod(
			param.Type(),
			false,
			param.Pkg(),
			field.field,
		)
		if _, field := obj.(*types.Var); !field || indirect || len(index) != 1 {
			continue
		}

		child := sym.child(field.field, obj.Type())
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
