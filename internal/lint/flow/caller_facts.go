package flow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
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
}

func (f paramFact) meet(other paramFact) paramFact {
	out := paramFact{nonNil: f.nonNil && other.nonNil, nonEmpty: f.nonEmpty && other.nonEmpty}
	if f.value != nil && other.value != nil && *f.value == *other.value {
		out.value = f.value
	}

	return out
}

// callerTarget is a private function whose callers are all known: it is never
// used as a value and cannot implement an interface. facts is the meet of
// what its calls so far guarantee for each fixed parameter.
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

			if obj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func); ok && fixedParams(obj) > 0 {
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
			if !ok || targets[obj] == nil {
				return true
			}

			call := callees[id]
			if call == nil || call.Ellipsis.IsValid() || len(call.Args) < fixedParams(obj) ||
				isMethodExpr(pkg.TypesInfo, call.Fun) {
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
	useState := argsHaveNoEffects(c.q, call.Args)

	facts := make([]paramFact, fixedParams(target.obj))
	for index := range facts {
		facts[index] = exprFact(c.q, call.Args[index])
		if useState {
			facts[index] = c.stateFact(st, call.Args[index], facts[index])
		}
	}

	target.meet(facts)
}

// argsHaveNoEffects reports arguments that cannot change state while they
// run, so the state before the call holds for each of them.
func argsHaveNoEffects(q *exprQuery, args []ast.Expr) bool {
	clean := true

	for _, arg := range args {
		ast.Inspect(arg, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if tv, ok := q.info.Types[n.Fun]; !ok || (!tv.IsType() && !tv.IsBuiltin()) {
					clean = false
				}
			case *ast.UnaryExpr:
				if n.Op == token.AND || n.Op == token.ARROW {
					if _, lit := ast.Unparen(n.X).(*ast.CompositeLit); !lit {
						clean = false
					}
				}
			}

			return clean
		})
	}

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
		id, ok := ast.Unparen(expr.Fun).(*ast.Ident)
		if !ok {
			return out
		}

		if _, builtin := q.info.Uses[id].(*types.Builtin); builtin {
			out.nonNil = id.Name == "new" || id.Name == "make"
		}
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

		facts := make([]paramFact, fixedParams(target.obj))
		for index := range facts {
			facts[index] = exprFact(c.q, call.Args[index])
		}

		target.meet(facts)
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

	for index, fact := range target.facts {
		param := target.obj.Signature().Params().At(index)
		sym := symbolForObject(param)
		op, value := "!=", nilScalar

		switch {
		case fact.value != nil:
			op, value = "==", *fact.value
		case fact.nonEmpty:
			sym, value = lenSymbolForBase(sym), zeroScalar
		case !fact.nonNil || !isPointerLike(param.Type()):
			continue
		}

		why := evidence{pos: param.Pos(), text: relationText(sym, op, value), callers: name}

		var ok bool
		if op == "==" {
			st, ok = setExact(st, sym, value, why)
		} else {
			st, ok = addNot(st, sym, value, why)
		}

		if !ok {
			return callerSeed{}, false
		}

		texts = append(texts, strconv.Quote(why.text))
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
