package flow

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

const timePackage = "time"

// A term denotes a stable value. Equal terms share an address, including
// after substituting arguments into a helper. An unsupported expression has
// no term: removing its evaluation could lose a write, a panic or a receive.
type term struct {
	termKey
	size int
	// time.Local is mutable. Its value affects the representation
	// returned by Local and Unix, but never the wall-clock ordering.
	variableLocation bool
}

type termKey struct {
	op     token.Token
	x, y   *term
	obj    types.Object
	field  string
	scalar Scalar
	wall   bool
}

type pureValues struct {
	q           *exprQuery
	bodies      []*ast.BlockStmt
	sources     Sources
	initial     map[*types.Var]ast.Expr
	written     map[*types.Var]bool
	terms       map[termKey]*term
	cache       map[ast.Expr]*term
	validations map[checkedResult]resultBinding
}

func newPureValues(q *exprQuery, files []*ast.File) *pureValues {
	p := &pureValues{
		q:           q,
		initial:     make(map[*types.Var]ast.Expr),
		written:     make(map[*types.Var]bool),
		terms:       make(map[termKey]*term),
		cache:       make(map[ast.Expr]*term),
		validations: make(map[checkedResult]resultBinding),
	}

	q.localUses = make(map[*types.Var]int)
	q.copiedLengths = make(map[string]bool)
	q.indirectWrites = p.collectWrites(files)

	return p
}

// Only local values with one definition qualify. Include writes in closures
// and implicit address taking by method values, even outside a call.
func (p *pureValues) record(node ast.Node) {
	switch n := node.(type) {
	case *ast.Ident:
		p.recordLocal(n)
	case *ast.SwitchStmt:
		// The tag occurs once in the syntax but is compared again for
		// each case. Keep its value between comparisons.
		p.recordLocal(ast.Unparen(n.Tag))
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

func (p *pureValues) recordLocal(expr ast.Expr) {
	id, _ := expr.(*ast.Ident)
	if v, ok := p.q.info.Uses[id].(*types.Var); ok && v.Kind() == types.LocalVar {
		p.q.localUses[v]++
	}

	if v, ok := p.q.info.Defs[id].(*types.Var); ok && !v.IsField() && copiesLength(v.Type()) {
		p.q.copiedLengths[lenSymbolForBase(symbolForObject(v)).key] = true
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

// Return the storage root even when a promoted field has more than one
// spelling and cannot be tracked as a distinct symbol.
func (p *pureValues) markWrite(expr ast.Expr) *types.Var {
	for expr != nil {
		switch e := ast.Unparen(expr).(type) {
		case *ast.Ident:
			v, _ := p.q.info.ObjectOf(e).(*types.Var)
			if v != nil {
				p.written[v] = true
			}

			return v
		case *ast.SelectorExpr:
			// Writing through a pointer changes its target, not the
			// pointer value. Such fields never qualify as stable terms.
			if sel := p.q.info.Selections[e]; sel != nil && sel.Indirect() {
				return nil
			}

			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		default:
			return nil
		}
	}

	return nil
}

func (p *pureValues) intern(key termKey) *term {
	if t := p.terms[key]; t != nil {
		return t
	}

	t := &term{termKey: key, size: 1}
	for _, child := range []*term{key.x, key.y} {
		if child != nil {
			t.size += min(child.size, expressionBudget)
			t.variableLocation = t.variableLocation || child.variableLocation
		}
	}

	if fn, ok := key.obj.(*types.Func); ok && key.wall {
		t.variableLocation = fn.Name() != "UTC"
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
	q         *exprQuery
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

	b := expressionBuilder{pureValues: p, q: q, remaining: expressionBudget}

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
		return b.fieldValue(b.build(e.X), b.q.info.Selections[e])
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			return b.negate(b.build(e.X))
		}
	case *ast.BinaryExpr:
		return b.binary(e)
	case *ast.CallExpr:
		return b.call(e)
	case *ast.CompositeLit:
		return b.structValue(e)
	}

	return nil
}

func (b *expressionBuilder) variable(id *ast.Ident) *term {
	v, ok := b.q.info.ObjectOf(id).(*types.Var)
	if !ok || v.IsField() || v.Pkg() == nil || v.Parent() == v.Pkg().Scope() {
		return nil
	}

	if b.args != nil {
		return b.args[v]
	}

	if b.written[v] {
		return nil
	}

	// Reading a local is safe even if computing its initial value was not.
	if initial := b.initial[v]; initial != nil {
		if t := b.build(initial); t != nil {
			return t
		}
	}

	return b.intern(termKey{op: token.IDENT, obj: v})
}

// Keep field values, including their conditional definitions, when a
// helper constructs a struct. All initializers must be safe to evaluate.
func (b *expressionBuilder) structValue(lit *ast.CompositeLit) *term {
	typ := b.q.info.TypeOf(lit)

	fields, ok := typ.Underlying().(*types.Struct)
	if !ok || len(lit.Elts) > b.remaining {
		return nil
	}

	if isTime(typ) && len(lit.Elts) == 0 {
		return b.zeroTime()
	}

	out := b.intern(termKey{op: token.LBRACE})

	for index, item := range lit.Elts {
		field := fields.Field(index)

		if kv, ok := item.(*ast.KeyValueExpr); ok {
			id, _ := kv.Key.(*ast.Ident)
			field, _ = b.q.info.Uses[id].(*types.Var)
			item = kv.Value
		}

		if field == nil || !b.q.preservesValue(field.Type(), item) {
			return nil
		}

		val := b.build(item)
		if val == nil {
			return nil
		}

		out = b.intern(termKey{op: token.LBRACE, field: field.Name(), x: val, y: out})
	}

	return out
}

func (p *pureValues) fieldValue(x *term, sel *types.Selection) *term {
	if x == nil || sel == nil || sel.Kind() != types.FieldVal || sel.Indirect() ||
		len(sel.Index()) != 1 {
		return nil
	}

	return p.field(x, sel.Obj().Name(), sel.Type())
}

func (p *pureValues) field(x *term, name string, typ types.Type) *term {
	if x.op == token.LBRACE {
		for f := x; f.x != nil; f = f.y {
			if f.field == name {
				return f.x
			}
		}

		if s, ok := zeroScalarOfType(typ); ok {
			return p.literal(s)
		}

		return nil
	}

	if x.op == token.IF {
		if x.size > expressionBudget {
			return nil
		}

		yes, no := p.field(x.y.x, name, typ), p.field(x.y.y, name, typ)
		if yes == nil || no == nil {
			return nil
		}

		return p.choice(x.x, yes, no)
	}

	// Different packages can hold different copies of the field object.
	return p.intern(termKey{op: token.PERIOD, field: name, x: x})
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
		return b.structZeroTest(expr, x, y)
	}

	return b.intern(termKey{op: expr.Op, x: x, y: y})
}

// Go equality against a zero struct is safe even if a field is an
// interface: the zero value's dynamic type is nil. Keep it distinct from
// time.Time.Equal and IsZero, which compare instants, not representations.
func (b *expressionBuilder) structZeroTest(expr *ast.BinaryExpr, x, y *term) *term {
	t := b.q.info.TypeOf(expr.X)
	if _, ok := t.Underlying().(*types.Struct); !ok ||
		!types.Identical(t, b.q.info.TypeOf(expr.Y)) {
		return nil
	}

	if x.zeroStruct() {
		x, y = y, x
	}

	if !y.zeroStruct() || x.variableLocation {
		return nil
	}

	test := b.intern(termKey{op: token.FUNC, field: zeroStructTest, x: x})
	if x.zeroStruct() {
		test = b.literal(Scalar{Kind: ScalarBool, Text: boolTrueText})
	}

	if expr.Op == token.NEQ {
		return b.negate(test)
	}

	return test
}

const zeroStructTest = "zero struct"

func (t *term) zeroStruct() bool {
	return t.op == token.STRUCT || (t.op == token.LBRACE && t.x == nil)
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

	switch name := astutil.BuiltinName(b.q.info, call); name {
	case "len":
		return b.lengthValue(b.build(call.Args[0]), b.q.info.TypeOf(call.Args[0]))
	case "min", "max":
		return b.extreme(name, call)
	}

	fn, key, ok := b.q.implementationCall(call)
	if !ok || fn.Signature().Variadic() {
		return nil
	}

	if fn.Pkg().Path() == timePackage {
		return b.timeCall(fn, call)
	}

	body, ok := b.sources[key]
	if !ok || !supportedResult(fn.Signature()) || !supportedResult(body.fn.Signature()) {
		return nil
	}

	outer, context := b.args, b.q
	if !b.enter(call, fn.Signature(), body) {
		return nil
	}

	result := b.returns(body.decl.Body.List)
	b.args, b.q = outer, context

	return result
}

func supportedResult(sig *types.Signature) bool {
	if sig.Results().Len() != 1 {
		return false
	}

	t := sig.Results().At(0).Type()

	_, isStruct := t.Underlying().(*types.Struct)

	return isBoolType(t) || orderedBasic(t) || isStruct
}

func (b *expressionBuilder) conversion(call *ast.CallExpr) *term {
	if len(call.Args) != 1 {
		return nil
	}

	// Same-representation conversions preserve the value, including all
	// bits of time.Time when a named wrapper converts to or from it.
	src, dst := b.q.info.TypeOf(call.Args[0]), b.q.info.TypeOf(call)
	if !types.Identical(src.Underlying(), dst.Underlying()) {
		return nil
	}

	if !orderedBasic(src) && !isTime(src) && !isTime(dst) {
		return nil
	}

	return b.build(call.Args[0])
}

func (b *expressionBuilder) extreme(name string, call *ast.CallExpr) *term {
	if len(call.Args) != 2 || !orderedBasic(b.q.info.TypeOf(call)) {
		return nil
	}

	x, y := b.build(call.Args[0]), b.build(call.Args[1])
	if x == nil || y == nil {
		return nil
	}

	op := token.LSS
	if name == "max" {
		op = token.GTR
	}

	return b.choice(b.intern(termKey{op: op, x: x, y: y}), x, y)
}

// A slice or string copies its length. A map or channel can change
// through an alias, even when passed as a literal.
func copiesLength(t types.Type) bool {
	switch typ := t.Underlying().(type) {
	case *types.Slice:
		return true
	case *types.Basic:
		return typ.Info()&types.IsString != 0
	default:
		return false
	}
}

func (p *pureValues) lengthValue(x *term, typ types.Type) *term {
	if x == nil || !copiesLength(typ) {
		return nil
	}

	return p.intern(termKey{op: token.FUNC, obj: types.Universe.Lookup("len"), x: x})
}

func (b *expressionBuilder) receiver(call *ast.CallExpr) *term {
	fun, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}

	sel := b.q.info.Selections[fun]
	if sel == nil || sel.Kind() != types.MethodVal || sel.Indirect() {
		return nil
	}

	// A promoted value method receives the embedded field. Follow the
	// concrete selection path, never a pointer or interface dispatch.
	x, typ := b.build(fun.X), sel.Recv()
	for _, index := range sel.Index()[:len(sel.Index())-1] {
		fields, ok := typ.Underlying().(*types.Struct)
		if !ok || x == nil {
			return nil
		}

		field := fields.Field(index)
		typ = field.Type()
		x = b.field(x, field.Name(), typ)
	}

	return x
}

// Bind caller expressions to the declarations in the source package.
// Imported signatures can come from a different type-checking session.
func (b *expressionBuilder) enter(
	call *ast.CallExpr,
	sig *types.Signature,
	body functionBody,
) bool {
	if len(call.Args) != sig.Params().Len() || len(call.Args) > b.remaining {
		return false
	}

	source := body.fn.Signature()

	args := make(map[*types.Var]*term, len(call.Args)+1)
	if recv := sig.Recv(); recv != nil {
		x := b.receiver(call)
		if x == nil || isPointerLike(recv.Type()) {
			return false
		}

		args[source.Recv()] = x
	}

	for i, arg := range call.Args {
		param := sig.Params().At(i)
		if !types.Identical(b.q.info.TypeOf(arg), param.Type()) {
			return false
		}

		x := b.build(arg)
		if x == nil {
			return false
		}

		args[source.Params().At(i)] = x
	}

	b.args = args
	b.q = &exprQuery{info: body.info, targets: body.targets}

	return true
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
	case *ast.AssignStmt:
		if b.bind(s, nil) {
			return b.returns(stmts[1:])
		}
	case *ast.IfStmt:
		return b.branch(s, stmts[1:])
	}

	return nil
}

func (b *expressionBuilder) branch(s *ast.IfStmt, tail []ast.Stmt) *term {
	if s.Init != nil || s.Else != nil || len(s.Body.List) != 1 {
		return nil
	}

	test := b.build(s.Cond)
	if test == nil {
		return nil
	}

	if assign, ok := s.Body.List[0].(*ast.AssignStmt); ok {
		if assign.Tok != token.ASSIGN || !b.bind(assign, test) {
			return nil
		}

		return b.returns(tail)
	}

	yes, no := b.returns(s.Body.List), b.returns(tail)
	if yes == nil || no == nil {
		return nil
	}

	return b.choice(test, yes, no)
}

// Only assignments to a local initialized here, or to a by-value parameter,
// can be substituted without changing storage visible outside the call.
func (b *expressionBuilder) bind(s *ast.AssignStmt, test *term) bool {
	if (s.Tok != token.DEFINE && s.Tok != token.ASSIGN) || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
		return false
	}

	id, ok := ast.Unparen(s.Lhs[0]).(*ast.Ident)
	if !ok {
		return false
	}

	v, ok := b.q.info.ObjectOf(id).(*types.Var)
	if !ok || !b.q.preservesValue(v.Type(), s.Rhs[0]) {
		return false
	}

	old := b.args[v]
	if s.Tok == token.ASSIGN && old == nil {
		return false
	}

	val := b.build(s.Rhs[0])
	if val == nil {
		return false
	}

	if test != nil {
		val = b.choice(test, val, old)
	}

	b.args[v] = val

	return true
}

func (p *pureValues) choice(test, yes, no *term) *term {
	if yes == no {
		return yes
	}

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

	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == timePackage &&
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
	if y == nil {
		return nil
	}

	x, y = p.clockPair(x, y)
	op := token.LSS

	switch name {
	case "After":
		x, y = y, x
	case "Equal":
		op = token.EQL
	}

	return p.intern(termKey{op: op, x: x, y: y})
}

// When both operands might carry monotonic readings, keep the order local
// to this pair. Reversing the comparison is safe. Chaining through a third
// time could switch from monotonic to wall time.
func (p *pureValues) clockPair(x, y *term) (*term, *term) {
	if x.wall || y.wall {
		return x, y
	}

	return p.intern(termKey{op: token.FUNC, field: clockReading, x: x, y: y}),
		p.intern(termKey{op: token.FUNC, field: clockReading, x: y, y: x})
}

const clockReading = "time reading"
