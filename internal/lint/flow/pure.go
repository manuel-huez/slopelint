package flow

import (
	"go/ast"
	"go/token"
	"go/types"
)

// A term denotes a stable value. Equal terms share an address, including
// after substituting arguments into a helper. An unsupported expression has
// no term: removing its evaluation could lose a write, a panic or a receive.
type term struct {
	termKey
	id, size int
}

type termKey struct {
	op     token.Token
	x, y   *term
	obj    types.Object
	scalar Scalar
	wall   bool
}

type pureValues struct {
	q       *exprQuery
	funcs   map[*types.Func]*ast.FuncDecl
	initial map[*types.Var]ast.Expr
	written map[*types.Var]bool
	terms   map[termKey]*term
	cache   map[ast.Expr]*term
}

func newPureValues(q *exprQuery, files []*ast.File) *pureValues {
	p := &pureValues{
		q:       q,
		funcs:   make(map[*types.Func]*ast.FuncDecl),
		initial: make(map[*types.Var]ast.Expr),
		written: make(map[*types.Var]bool),
		terms:   make(map[termKey]*term),
		cache:   make(map[ast.Expr]*term),
	}

	for _, file := range files {
		for node := range ast.Preorder(file) {
			p.record(node)
		}
	}

	return p
}

// Only local values with one definition qualify. Include writes in closures
// and implicit address taking by method values, even outside a call.
func (p *pureValues) record(node ast.Node) {
	if x := p.q.addressed(node); x != nil {
		p.markWrite(x)
	}

	switch n := node.(type) {
	case *ast.FuncDecl:
		if fn, ok := p.q.info.Defs[n.Name].(*types.Func); ok && n.Body != nil {
			p.funcs[fn] = n
		}
	case *ast.AssignStmt:
		p.assignment(n.Lhs, n.Rhs)
	case *ast.ValueSpec:
		if len(n.Names) == len(n.Values) {
			for i, name := range n.Names {
				p.define(name, n.Values[i])
			}
		}
	case *ast.IncDecStmt:
		p.markWrite(n.X)
	case *ast.RangeStmt:
		if n.Tok == token.ASSIGN {
			p.markWrite(n.Key)
			p.markWrite(n.Value)
		}
	}
}

func (p *pureValues) assignment(lhs, rhs []ast.Expr) {
	for i, expr := range lhs {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		if !ok || p.q.info.Defs[id] == nil {
			p.markWrite(expr)
			continue
		}

		if len(lhs) == len(rhs) {
			p.define(id, rhs[i])
		}
	}
}

func (p *pureValues) define(id *ast.Ident, expr ast.Expr) {
	v, ok := p.q.info.Defs[id].(*types.Var)
	if ok && types.Identical(v.Type(), p.q.info.TypeOf(expr)) {
		p.initial[v] = expr
	}
}

func (p *pureValues) markWrite(expr ast.Expr) {
	for expr != nil {
		switch e := ast.Unparen(expr).(type) {
		case *ast.Ident:
			if v, ok := p.q.info.ObjectOf(e).(*types.Var); ok {
				p.written[v] = true
			}

			return
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		default:
			return
		}
	}
}

func (p *pureValues) intern(key termKey) *term {
	if t := p.terms[key]; t != nil {
		return t
	}

	t := &term{termKey: key, id: len(p.terms) + 1, size: 1}
	for _, child := range []*term{key.x, key.y} {
		if child != nil {
			t.size += min(child.size, expressionBudget)
		}
	}

	p.terms[key] = t

	return t
}

func (p *pureValues) literal(s Scalar) *term {
	return p.intern(termKey{scalar: s})
}

// Limit expansion, including repeated calls in a helper and recursive calls.
const expressionBudget = 96

type expressionBuilder struct {
	*pureValues
	remaining int
	args      map[*types.Var]*term
}

func (q *exprQuery) stableValue(expr ast.Expr) *term {
	p := q.pure
	if p == nil {
		return nil
	}

	if t, ok := p.cache[expr]; ok {
		return t
	}

	b := expressionBuilder{pureValues: p, remaining: expressionBudget}

	t := b.build(expr)
	if t != nil && t.size > expressionBudget {
		t = nil
	}

	p.cache[expr] = t

	return t
}

func (b *expressionBuilder) build(expr ast.Expr) *term {
	b.remaining--
	if b.remaining < 0 {
		return nil
	}

	expr = ast.Unparen(expr)
	if s, ok := b.q.scalarOf(expr); ok {
		return b.literal(s)
	}

	switch e := expr.(type) {
	case *ast.Ident:
		return b.variable(e)
	case *ast.SelectorExpr:
		return b.fieldValue(b.build(e.X), e)
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			return b.negate(b.build(e.X))
		}
	case *ast.BinaryExpr:
		return b.binary(e)
	case *ast.CallExpr:
		return b.call(e)
	case *ast.CompositeLit:
		if len(e.Elts) == 0 && isTime(b.q.info.TypeOf(e)) {
			return b.zeroTime()
		}
	}

	return nil
}

func (b *expressionBuilder) variable(id *ast.Ident) *term {
	v, ok := b.q.info.ObjectOf(id).(*types.Var)
	if !ok || v.IsField() || v.Pkg() == nil || v.Parent() == v.Pkg().Scope() || b.written[v] {
		return nil
	}

	if b.args != nil {
		return b.args[v]
	}

	// Reading a local is safe even if computing its initial value was not.
	if initial := b.initial[v]; initial != nil {
		if t := b.build(initial); t != nil {
			return t
		}
	}

	return b.intern(termKey{op: token.IDENT, obj: v})
}

func (p *pureValues) fieldValue(x *term, e *ast.SelectorExpr) *term {
	sel := p.q.info.Selections[e]
	if x == nil || sel == nil || sel.Kind() != types.FieldVal || sel.Indirect() ||
		len(sel.Index()) != 1 {
		return nil
	}

	return p.intern(termKey{op: token.PERIOD, obj: sel.Obj(), x: x})
}

func (p *pureValues) negate(x *term) *term {
	if x == nil {
		return nil
	}

	if x.op == token.NOT {
		return x.x
	}

	return p.intern(termKey{op: token.NOT, x: x})
}

func (b *expressionBuilder) binary(expr *ast.BinaryExpr) *term {
	comparison := comparisons[expr.Op] != 0
	if !comparison && expr.Op != token.LAND && expr.Op != token.LOR {
		return nil
	}

	x, y := b.build(expr.X), b.build(expr.Y)
	if x == nil || y == nil {
		return nil
	}

	if comparison && x.scalar != nilScalar && y.scalar != nilScalar &&
		(!orderedBasic(b.q.info.TypeOf(expr.X)) || !orderedBasic(b.q.info.TypeOf(expr.Y))) {
		return nil
	}

	return b.intern(termKey{op: expr.Op, x: x, y: y})
}

func orderedBasic(t types.Type) bool {
	if t == nil { // The blank identifier has no type.
		return false
	}

	basic, ok := t.Underlying().(*types.Basic)

	return ok && basic.Info()&(types.IsInteger|types.IsString) != 0
}

func (b *expressionBuilder) call(call *ast.CallExpr) *term {
	if b.q.info.Types[call.Fun].IsType() {
		return b.conversion(call)
	}

	if calledBuiltin(b.q.info, call) == "len" {
		return b.length(call.Args[0])
	}

	fn, _, ok := b.q.calledFunc(call)
	if !ok || fn.Pkg() == nil || fn.Signature().Variadic() {
		return nil
	}

	if fn.Pkg().Path() == "time" {
		return b.timeCall(fn, call)
	}

	decl := b.funcs[fn]
	if decl == nil || fn.Signature().Results().Len() != 1 || !supportedResult(fn.Signature()) {
		return nil
	}

	params := b.arguments(fn.Signature(), call)
	if params == nil {
		return nil
	}

	outer := b.args
	b.args = params
	result := b.returns(decl.Body.List)
	b.args = outer

	return result
}

func supportedResult(sig *types.Signature) bool {
	t := sig.Results().At(0).Type()

	return isBoolType(t) || orderedBasic(t) || isTime(t)
}

func (b *expressionBuilder) conversion(call *ast.CallExpr) *term {
	if len(call.Args) != 1 {
		return nil
	}

	// A conversion between integer types with the same representation
	// changes neither the value nor its order.
	src, ok := b.q.info.TypeOf(call.Args[0]).Underlying().(*types.Basic)
	if !ok || src.Info()&types.IsInteger == 0 || src != b.q.info.TypeOf(call).Underlying() {
		return nil
	}

	return b.build(call.Args[0])
}

func (b *expressionBuilder) length(arg ast.Expr) *term {
	// A copy of a slice has its own length. A map or channel does not.
	switch typ := b.q.info.TypeOf(arg).Underlying().(type) {
	case *types.Slice:
	case *types.Basic:
		if typ.Info()&types.IsString == 0 {
			return nil
		}
	default:
		return nil
	}

	x := b.build(arg)
	if x == nil {
		return nil
	}

	return b.intern(termKey{op: token.FUNC, obj: types.Universe.Lookup("len"), x: x})
}

func (b *expressionBuilder) receiver(call *ast.CallExpr) *term {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}

	s := b.q.info.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal || s.Indirect() || len(s.Index()) != 1 {
		return nil
	}

	return b.build(sel.X)
}

func (b *expressionBuilder) arguments(
	sig *types.Signature,
	call *ast.CallExpr,
) map[*types.Var]*term {
	if len(call.Args) != sig.Params().Len() || len(call.Args) > b.remaining {
		return nil
	}

	args := make(map[*types.Var]*term, len(call.Args)+1)
	if recv := sig.Recv(); recv != nil {
		x := b.receiver(call)
		if x == nil || isPointerLike(recv.Type()) {
			return nil
		}

		args[recv] = x
	}

	for i, arg := range call.Args {
		param := sig.Params().At(i)
		if !types.Identical(b.q.info.TypeOf(arg), param.Type()) {
			return nil
		}

		x := b.build(arg)
		if x == nil {
			return nil
		}

		args[param] = x
	}

	return args
}

// Keep the alternatives of a pure helper separate. For example, a false
// result can mean that an early guard fired OR that the last test failed.
// The exported contracts keep only facts common to both paths.
func (b *expressionBuilder) returns(stmts []ast.Stmt) *term {
	if len(stmts) == 0 || b.remaining <= 0 {
		return nil
	}

	switch s := stmts[0].(type) {
	case *ast.ReturnStmt:
		if len(stmts) == 1 && len(s.Results) == 1 {
			return b.build(s.Results[0])
		}
	case *ast.IfStmt:
		if s.Init != nil || s.Else != nil {
			return nil
		}

		test := b.build(s.Cond)
		if test == nil {
			return nil
		}

		yes, no := b.returns(s.Body.List), b.returns(stmts[1:])
		if yes == nil || no == nil {
			return nil
		}

		return b.choice(test, yes, no)
	}

	return nil
}

func (p *pureValues) choice(test, yes, no *term) *term {
	if yes.scalar.Kind == ScalarBool {
		if yes.scalar.Text == boolTrueText {
			return p.intern(termKey{op: token.LOR, x: test, y: no})
		}

		return p.intern(termKey{op: token.LAND, x: p.negate(test), y: no})
	}

	// Other results remain opaque. Identical inputs produce the same value.
	pair := p.intern(termKey{op: token.COMMA, x: yes, y: no})

	return p.intern(termKey{op: token.IF, x: test, y: pair, wall: yes.wall && no.wall})
}

func isTime(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)

	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" &&
		named.Obj().Name() == "Time"
}

func (p *pureValues) zeroTime() *term {
	return p.intern(termKey{op: token.STRUCT, wall: true})
}

func (b *expressionBuilder) timeCall(fn *types.Func, call *ast.CallExpr) *term {
	recv := fn.Signature().Recv()
	if recv == nil {
		return b.unixTime(fn, call)
	}

	if !isTime(recv.Type()) {
		return nil
	}

	x := b.receiver(call)
	if x == nil {
		return nil
	}

	switch fn.Name() {
	case "UTC", "Local":
		return b.intern(termKey{op: token.FUNC, obj: fn, x: x, wall: true})
	case "IsZero":
		return b.intern(termKey{op: token.EQL, x: x, y: b.zeroTime()})
	case "Before", "After", "Equal":
		return b.timeComparison(fn.Name(), x, b.build(call.Args[0]))
	}

	return nil
}

func (b *expressionBuilder) unixTime(fn *types.Func, call *ast.CallExpr) *term {
	switch fn.Name() {
	case "Unix", "UnixMilli", "UnixMicro":
	default:
		return nil
	}

	if len(call.Args) != fn.Signature().Params().Len() {
		return nil
	}

	var args *term

	for _, arg := range call.Args {
		x := b.build(arg)
		if x == nil {
			return nil
		}

		args = b.intern(termKey{op: token.COMMA, x: args, y: x})
	}

	return b.intern(termKey{op: token.FUNC, obj: fn, x: args, wall: true})
}

func (p *pureValues) timeComparison(name string, x, y *term) *term {
	// Go uses the monotonic readings if both times have one. Mixing that
	// order with wall-clock edges would make transitivity unsound.
	if y == nil || (!x.wall && !y.wall) {
		return nil
	}

	op := token.LSS

	switch name {
	case "After":
		x, y = y, x
	case "Equal":
		op = token.EQL
	}

	return p.intern(termKey{op: op, x: x, y: y})
}
