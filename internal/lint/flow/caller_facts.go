package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const everyCallerText = "every caller of"

// paramFact is what one argument guarantees for its parameter.
type paramFact struct {
	nonNil   bool
	nonEmpty bool
	value    *Scalar
	fields   []fieldFact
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

	return out
}

// callerTarget is a private function whose callers are all known: it is never
// used as a value and cannot implement an interface. facts is the meet of
// what its calls so far guarantee for each parameter.
type callerTarget struct {
	obj   *types.Func
	decl  *ast.FuncDecl
	facts []paramFact
	seen  bool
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

// callerFacts proves facts that every caller of a private function
// guarantees for its parameters. Calls the path walk visits use its state;
// calls it skips, such as ones in conditions, use their syntax only.
type callerFacts struct {
	q        *exprQuery
	sites    map[*ast.CallExpr]*callerTarget
	observed map[*ast.CallExpr]struct{}
}

func collectCallerTargets(pkg *Package, q *exprQuery) *callerFacts {
	targets := make(map[*types.Func]*callerTarget)
	ifaceMethods := interfaceMethodNames(pkg.Files)

	for _, file := range pkg.Files {
		if isTestFile(pkg.FSet, file) {
			continue
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !privateCallee(fn, ifaceMethods) {
				continue
			}

			if obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok &&
				obj.Signature().Params().Len() > 0 {
				targets[obj] = &callerTarget{obj: obj, decl: fn}
			}
		}
	}

	return &callerFacts{
		q:        q,
		sites:    callSites(pkg, targets),
		observed: make(map[*ast.CallExpr]struct{}),
	}
}

// privateCallee reports a function only this package's code calls: private,
// not init or main, and not a method an interface may call.
func privateCallee(fn *ast.FuncDecl, ifaceMethods map[string]struct{}) bool {
	name := fn.Name.Name
	if fn.Body == nil || ast.IsExported(name) || name == "init" || name == "main" {
		return false
	}

	_, iface := ifaceMethods[name]

	return !iface || fn.Recv == nil
}

// interfaceMethodNames returns the methods of the package's interfaces. A
// private method can only implement an interface of its own package.
func interfaceMethodNames(files []*ast.File) map[string]struct{} {
	out := make(map[string]struct{})

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if iface, ok := n.(*ast.InterfaceType); ok {
				for _, method := range iface.Methods.List {
					for _, name := range method.Names {
						out[name.Name] = struct{}{}
					}
				}
			}

			return true
		})
	}

	return out
}

func fixedParams(fn *types.Func) int {
	count := fn.Signature().Params().Len()
	if fn.Signature().Variadic() {
		count--
	}

	return count
}

// callSites maps every call of each target to it. Targets used as values,
// called in ways whose arguments do not line up with parameters, or with no
// production caller are left out.
func callSites(
	pkg *Package,
	targets map[*types.Func]*callerTarget,
) map[*ast.CallExpr]*callerTarget {
	calls, production := targetCalls(pkg, targets)
	out := make(map[*ast.CallExpr]*callerTarget)

	for obj, target := range targets {
		for _, call := range calls[obj] {
			if production[obj] {
				out[call] = target
			}
		}
	}

	return out
}

// targetCalls returns each target's calls and whether production code makes
// one. It deletes targets used in any other way.
func targetCalls(
	pkg *Package,
	targets map[*types.Func]*callerTarget,
) (map[*types.Func][]*ast.CallExpr, map[*types.Func]bool) {
	callees := calleeCalls(pkg.Files)
	calls := make(map[*types.Func][]*ast.CallExpr)
	production := make(map[*types.Func]bool)

	for _, file := range pkg.Files {
		test := isTestFile(pkg.FSet, file)

		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}

			obj, ok := pkg.TypesInfo.Uses[id].(*types.Func)
			if !ok || targets[obj.Origin()] == nil {
				return true
			}

			obj = obj.Origin()

			call := callees[id]
			if !argumentsMatch(pkg.TypesInfo, call, obj) {
				delete(targets, obj)
				return true
			}

			calls[obj] = append(calls[obj], call)
			production[obj] = production[obj] || !test

			return true
		})
	}

	return calls, production
}

func argumentsMatch(info *types.Info, call *ast.CallExpr, fn *types.Func) bool {
	if call == nil || call.Ellipsis.IsValid() || len(call.Args) < fixedParams(fn) ||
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

func calleeCalls(files []*ast.File) map[*ast.Ident]*ast.CallExpr {
	out := make(map[*ast.Ident]*ast.CallExpr)

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id := calleeIdent(call.Fun); id != nil {
					out[id] = call
				}
			}

			return true
		})
	}

	return out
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
	useState := st != nil && inputsHaveNoEffects(c.q, call)
	fixed := fixedParams(target.obj)
	facts := make([]paramFact, target.obj.Signature().Params().Len())

	for index := range fixed {
		arg := call.Args[index]

		param := target.obj.Signature().Params().At(index)
		if !c.q.preservesValue(param.Type(), arg) {
			continue
		}

		facts[index] = exprFact(c.q, arg)
		if useState {
			facts[index] = c.stateFact(*st, arg, facts[index])
		}
	}

	// Go passes a nil slice when no variadic arguments are supplied.
	if len(facts) > fixed && len(call.Args) == fixed {
		facts[fixed].value = &nilScalar
	}

	target.meet(facts)
}

// A call that computes the receiver or an argument can change another
// argument before it is read. In that case use only facts from syntax.
func inputsHaveNoEffects(q *exprQuery, call *ast.CallExpr) bool {
	clean := true

	ast.Inspect(call, func(n ast.Node) bool {
		if !clean {
			return false
		}

		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if n != call {
				tv := q.info.Types[n.Fun]
				clean = tv.IsType() || (tv.IsBuiltin() && !isMutatingBuiltinCall(q.info, n))
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND || n.Op == token.ARROW {
				_, clean = ast.Unparen(n.X).(*ast.CompositeLit)
			}
		}

		return clean
	})

	return clean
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
		builtin := calledBuiltin(q.info, expr)
		out.nonNil = builtin == "new" || builtin == "make"
	}

	return out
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

	if _, ok := sym.typ.Underlying().(*types.Struct); ok && len(st.order) != 0 {
		out.fields = st.order.fieldFacts(c.q.stableValue(arg))
	}

	return out
}

type fieldFact struct {
	field *types.Var
	value Scalar
	equal bool
}

// A direct field of an unmodified struct is copied along with the argument.
// The same is not true of a field reached through a pointer.
func (a assumptions) fieldFacts(base *term) []fieldFact {
	var out []fieldFact

	for _, f := range a {
		if f.set != same && f.set != less|more {
			continue
		}

		x, y := f.x, f.y
		if x.scalar.Kind != ScalarInvalid && y != nil {
			x, y = y, x
		}

		if x.op != token.PERIOD || x.x != base {
			continue
		}

		value := Scalar{Kind: ScalarBool, Text: boolTrueText}
		if y != nil {
			value = y.scalar
		}

		if value.Kind != ScalarInvalid {
			out = append(
				out,
				fieldFact{field: x.obj.(*types.Var), value: value, equal: f.set == same},
			)
		}
	}

	return out
}

var (
	nilScalar  = Scalar{Kind: ScalarNil, Text: nilText}
	zeroScalar = Scalar{Kind: ScalarInt, Text: zeroIntText}
)

// callerSeed is a target's start state from the facts its callers guarantee.
type callerSeed struct {
	decl    *ast.FuncDecl
	state   state
	because string
}

func (c *callerFacts) seeds() []callerSeed {
	targets := make(map[*callerTarget]struct{})

	for call, target := range c.sites {
		targets[target] = struct{}{}

		if _, ok := c.observed[call]; ok {
			continue
		}

		c.record(target, call, nil)
	}

	out := make([]callerSeed, 0, len(targets))

	for target := range targets {
		if seed, ok := seedState(target); ok {
			out = append(out, seed)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].decl.Pos() < out[j].decl.Pos() })

	return out
}

func seedState(target *callerTarget) (callerSeed, bool) {
	st := newState()
	name := target.obj.Name()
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
		param := target.obj.Signature().Params().At(index)
		if !fact.seed(param, add) {
			return callerSeed{}, false
		}
	}

	return callerSeed{
		decl:  target.decl,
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
		child := sym.child(field.field.Name(), field.field.Type())
		if !add(child, field.value, field.equal, param.Pos()) {
			return false
		}
	}

	switch {
	case f.value != nil:
		return add(sym, *f.value, true, param.Pos())
	case f.nonEmpty:
		return add(lenSymbolForBase(sym), zeroScalar, false, param.Pos())
	case f.nonNil && isPointerLike(param.Type()):
		return add(sym, nilScalar, false, param.Pos())
	default:
		return true
	}
}
