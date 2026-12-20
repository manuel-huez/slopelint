package smells

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

func (m *algorithmModel) result(expr ast.Expr) string {
	value := m.expr(expr)
	if !algorithmScalar(m.info.TypeOf(expr)) && !m.facts.utc[value] {
		// Once the prefix starts, all updates must preserve the invariant
		// assumed when reading its last element on the next iteration.
		if m.prefix && m.canonical {
			return ""
		}

		m.canonical = false
	}

	return value
}

func (m *algorithmModel) supportedBinary(x *ast.BinaryExpr) bool {
	a, b := m.info.TypeOf(x.X), m.info.TypeOf(x.Y)

	return algorithmScalar(a) && algorithmScalar(b) ||
		(x.Op == token.EQL || x.Op == token.NEQ) &&
			m.facts.clock[a.Underlying()] && m.facts.clock[b.Underlying()]
}

func (m *algorithmModel) record(lit *ast.CompositeLit) string {
	t := m.info.TypeOf(lit)

	record, ok := t.Underlying().(*types.Struct)
	if !ok {
		return ""
	}

	canonical := true
	fields := make([]string, 0, len(lit.Elts))

	for i, expr := range lit.Elts {
		field := record.Field(i)
		if pair, keyed := expr.(*ast.KeyValueExpr); keyed {
			field, ok = identObject(m.info, pair.Key).(*types.Var)
			if !ok {
				return ""
			}

			expr = pair.Value
		}

		if behaviorPointerLike(field.Type()) {
			return ""
		}

		value := m.expr(expr)
		canonical = canonical && (algorithmScalar(field.Type()) || m.facts.utc[value])
		fields = append(fields, algorithmOp(field.Name(), value))
	}

	value := algorithmOp(
		"record"+strconv.Quote(types.TypeString(t, behaviorPackagePath)),
		fields...)
	if canonical {
		m.facts.markUTC(value)
	}

	return value
}

func (m *algorithmModel) helperBody(fn *ssa.Function, args []string) (*algorithmModel, []ast.Stmt) {
	f := m.facts
	if fn == nil || fn.Pkg == nil || len(args) != len(fn.Params) ||
		f.remaining == 0 || f.active[fn] {
		return nil, nil
	}

	decl, ok := fn.Syntax().(*ast.FuncDecl)

	// objectTargets contains only eligible source declarations.
	p := f.packages[fn.Pkg.Pkg]
	if !ok || p == nil || decl.Body == nil || !algorithmBounded(decl.Body.List) {
		return nil, nil
	}

	child := f.model(p.TypesInfo, m.analysis)
	for i, param := range fn.Params {
		child.values[param.Object()] = args[i]
	}

	return &child, decl.Body.List
}

// Every operation in an acyclic helper must be modeled, including local
// bindings whose results are discarded. Unknown operations stay conditional.
func (m *algorithmModel) helper(
	call *ast.CallExpr,
	fn *ssa.Function,
	args []string,
	term string,
) string {
	child, body := m.helperBody(fn, args)
	if child == nil || term == "" {
		return ""
	}

	f := m.facts
	if f.active == nil {
		f.active = make(map[*ssa.Function]bool)
	}

	f.remaining--

	f.active[fn] = true
	defer delete(f.active, fn)

	value := child.flow(body, "")
	if value == "" || len(child.calls) != 0 {
		return ""
	}

	if child.zoneRead == "" && algorithmScalar(m.info.TypeOf(call)) {
		return value
	}

	if child.canonical {
		f.markUTC(term)
	}

	if child.zoneRead != "" {
		return m.localRead(call, term)
	}

	return term
}

func algorithmEntry(body []ast.Stmt) ast.Expr {
	if len(body) == 0 {
		return nil
	}

	stmt := body[0]
	if branch, ok := stmt.(*ast.IfStmt); ok {
		stmt = branch.Init
	}

	if a, ok := stmt.(*ast.AssignStmt); ok && len(a.Rhs) == 1 {
		return ast.Unparen(a.Rhs[0])
	}

	return nil
}

// A calendar read may initialize time.Local. Keep the enclosing call intact
// and require identical arguments and execution at loop entry on both sides.
func (m *algorithmModel) localRead(call *ast.CallExpr, term string) string {
	if term == "" || m.source != nil && m.entry != call {
		return ""
	}

	m.zoneRead = term

	return term
}

func (m *algorithmModel) timeCall(fn *types.Func, call *ast.CallExpr) string {
	if fn.Signature().Recv() == nil {
		return m.utcDate(call)
	}

	if !algorithmTimeMethod(fn) {
		return ""
	}

	args := m.helperArguments(fn, call)
	if len(args) == 0 {
		return ""
	}

	term := algorithmOp("time."+fn.Name(), args...)
	if algorithmTimeOrder(fn) != token.ILLEGAL {
		return term
	}

	switch fn.Name() {
	case "IsZero":
		return term
	case utcName:
		return m.facts.markUTC(term)
	case "Year", "Month", "Day":
		if !m.facts.utc[args[0]] {
			return m.localRead(call, term)
		}

		return term
	case "AddDate":
		if m.facts.fixedUTC && m.facts.utc[args[0]] {
			return m.facts.markUTC(term)
		}
	}

	return ""
}

func (m *algorithmModel) utcDate(call *ast.CallExpr) string {
	last := len(call.Args) - 1
	if !m.facts.fixedUTC || !isPackageFuncCall(m.info, call, algorithmTimePackage, "Date") ||
		!algorithmUTC(m.info, call.Args[last]) {
		return ""
	}

	args := make([]string, last)
	for i, arg := range call.Args[:last] {
		args[i] = m.expr(arg)
	}

	return m.facts.markUTC(algorithmOp("time.DateUTC", args...))
}

func algorithmScalar(typ types.Type) bool {
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && basic.Info()&(types.IsBoolean|types.IsInteger|types.IsString) != 0
}

func (m *algorithmModel) expr(expr ast.Expr) string {
	expr = ast.Unparen(expr)
	if tv := m.info.Types[expr]; tv.Value != nil && algorithmScalar(tv.Type) {
		return tv.Value.ExactString()
	}

	switch x := expr.(type) {
	case *ast.Ident:
		return m.values[m.info.ObjectOf(x)]
	case *ast.IndexExpr:
		return m.indexed(x)
	case *ast.SelectorExpr:
		return m.field(x)
	case *ast.CallExpr:
		return m.call(x)
	case *ast.CompositeLit:
		return m.record(x)
	case *ast.UnaryExpr:
		return m.unary(x)
	case *ast.BinaryExpr:
		if m.supportedBinary(x) {
			return m.binary(x)
		}
	}

	return ""
}

func (m *algorithmModel) unary(x *ast.UnaryExpr) string {
	if x.Op == token.NOT {
		return algorithmOp("!", m.expr(x.X))
	}

	if index, ok := x.X.(*ast.IndexExpr); ok && x.Op == token.AND &&
		m.indexed(index) == algorithmLast {
		return algorithmLastPtr
	}

	return ""
}

func (m *algorithmModel) indexed(x *ast.IndexExpr) string {
	base := identObject(m.info, x.X)
	if base == m.source && m.index != nil && identObject(m.info, x.Index) == m.index {
		return algorithmItem
	}

	if m.prefix && base == m.output &&
		m.expr(x.Index) == algorithmArithmetic("-", types.Typ[types.Int], "length", "1") {
		return algorithmLast
	}

	return ""
}

func (m *algorithmModel) field(x *ast.SelectorExpr) string {
	sel := m.info.Selections[x]
	if sel == nil || sel.Kind() != types.FieldVal || len(sel.Index()) != 1 {
		return ""
	}

	base := m.expr(x.X)
	if base == algorithmLastPtr {
		base = algorithmLast
	} else if sel.Indirect() {
		return ""
	}

	value := algorithmOp("."+x.Sel.Name, base)
	if m.facts.utc[base] {
		m.facts.markUTC(value)
	}

	return value
}

func (m *algorithmModel) call(call *ast.CallExpr) string {
	if m.prefix && m.length(call, m.output) {
		return "length"
	}

	if m.info.Types[call.Fun].IsType() && len(call.Args) == 1 &&
		types.Identical(
			m.info.TypeOf(call).Underlying(),
			m.info.TypeOf(call.Args[0]).Underlying(),
		) {
		return m.expr(call.Args[0])
	}

	fn, key, ok := calledFunc(m.info, call)
	if !ok || behaviorPointerLike(m.info.TypeOf(call)) {
		return ""
	}

	if fn.Pkg() != nil && fn.Pkg().Path() == algorithmTimePackage {
		return m.timeCall(fn, call)
	}

	return m.userCall(fn, key, call)
}

func (m *algorithmModel) userCall(fn *types.Func, key string, call *ast.CallExpr) string {
	if !m.knownHelper(fn, key) {
		return ""
	}

	args := m.helperArguments(fn, call)
	if args == nil || slices.Contains(args, "") {
		return ""
	}

	term := algorithmOp("call"+strconv.Quote(key), args...)
	if value := m.helper(call, m.analysis.objectTargets[key], args, term); value != "" {
		return value
	}

	if m.calls == nil {
		m.calls = make(map[*ast.CallExpr]string)
	}

	m.calls[call] = term

	return m.calls[call]
}

func (m *algorithmModel) helperArguments(fn *types.Func, call *ast.CallExpr) []string {
	args := make([]string, 0, len(call.Args)+1)

	if recv := fn.Signature().Recv(); recv != nil {
		x, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !m.directMethod(x) {
			return nil
		}

		args = append(args, m.expr(x.X))
	}

	for _, arg := range call.Args {
		if behaviorPointerLike(m.info.TypeOf(arg)) {
			return nil
		}

		args = append(args, m.expr(arg))
	}

	return args
}

// Unknown callees and visible side effects exclude even a conditional
// match. Other helpers still need a separate check of every operation.
func (m algorithmSyntax) knownHelper(fn *types.Func, key string) bool {
	const effects = behaviorEffectWrite | behaviorEffectDefer | behaviorEffectPanic | behaviorEffectConcurrent

	summary, known := m.analysis.objectSummary[key]
	if !known || summary.effects&effects != 0 || m.analysis.objectMemory[key].anyWrite {
		return false
	}

	sig := fn.Signature()

	// Boxing a constant preserves its dynamic type. The scalar key
	// represents its value only, so it cannot model an interface call.
	for param := range sig.Params().Variables() {
		if types.IsInterface(param.Type()) {
			return false
		}
	}

	return !sig.Variadic() && sig.TypeParams().Len() == 0 && sig.RecvTypeParams().Len() == 0 &&
		(sig.Recv() == nil || !behaviorPointerLike(sig.Recv().Type()))
}

func (m algorithmSyntax) directMethod(x *ast.SelectorExpr) bool {
	sel := m.info.Selections[x]

	return sel != nil && sel.Kind() == types.MethodVal && !sel.Indirect() && len(sel.Index()) == 1
}

// Preserve intermediate integer widths. Two otherwise identical local
// calculations can overflow at different points.
func algorithmArithmetic(op string, typ types.Type, x, y string) string {
	// A string concatenation may allocate or fail. Substitution cannot
	// duplicate or discard that allocation.
	if !algorithmInteger(typ) {
		return ""
	}

	return algorithmOp(op+types.TypeString(typ.Underlying(), behaviorPackagePath), x, y)
}

func algorithmInteger(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func (m *algorithmModel) binary(expr *ast.BinaryExpr) string {
	x, y := m.expr(expr.X), m.expr(expr.Y)
	op := expr.Op.String()

	switch op {
	case "/", "%":
		// Substitution can discard a computed value. Never discard a possible panic.
		rhs := m.info.Types[expr.Y].Value
		if rhs == nil || constant.Sign(rhs) == 0 {
			return ""
		}

		fallthrough
	case "+", "-", "*", "&", "|", "^", "&^":
		return algorithmArithmetic(op, m.info.TypeOf(expr), x, y)
	case "&&", "||":
		return m.facts.guard(op, x, y)
	case "<", "==":
		return algorithmOp(op, x, y)
	case ">":
		return algorithmOp("<", y, x)
	case "!=":
		return algorithmOp("!", algorithmOp("==", x, y))
	case "<=":
		return algorithmOp("!", algorithmOp("<", y, x))
	case ">=":
		return algorithmOp("!", algorithmOp("<", x, y))
	default:
		return ""
	}
}

type algorithmGuard struct {
	and         bool
	left, right string
}

func (f *algorithmFacts) guard(op, left, right string) string {
	key := algorithmOp(op, left, right)
	if key == "" {
		return ""
	}

	if f.guards == nil {
		f.guards = make(map[string]algorithmGuard)
	}

	f.guards[key] = algorithmGuard{op == "&&", left, right}

	return key
}

// Keep short-circuit evaluation order through local bindings and helper calls.
// Adjacent guards can then share a transition with one compound condition.
func (f *algorithmFacts) choose(test, yes, no string) string {
	for strings.HasPrefix(test, "!(") {
		test = test[2 : len(test)-1]
		yes, no = no, yes
	}

	if g, ok := f.guards[test]; ok {
		right := f.choose(g.right, yes, no)
		if g.and {
			return f.choose(g.left, right, no)
		}

		return f.choose(g.left, yes, right)
	}

	return algorithmOp("if", test, yes, no)
}

type algorithmComparator struct {
	algorithmSyntax
	output      types.Object
	timeOrder   bool
	left, right types.Object
	byIndex     bool
}

type algorithmComparison struct {
	path string
	op   token.Token
}

func (m *algorithmRoot) order(stmt ast.Stmt) string {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return ""
	}

	call, ok := expr.X.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 || identObject(m.model.info, call.Args[0]) != m.model.output {
		return ""
	}

	elem := m.model.output.Type().Underlying().(*types.Slice).Elem()
	if algorithmScalar(elem) && m.model.naturalOrder(call) {
		m.ties = !indistinguishableScalar(elem)
		return algorithmOp("sort", "+")
	}

	c := algorithmComparator{algorithmSyntax: m.model.algorithmSyntax, output: m.model.output}
	keys, stable := c.orderKeys(call)
	m.timeOrder = c.timeOrder
	m.orderAssumption = c.timeOrder && !m.model.canonical

	if len(keys) == 0 {
		return ""
	}

	unique := algorithmUniqueKeys(elem, keys, c.timeOrder && m.model.canonical)
	if stable && !unique {
		return algorithmOp("stable", keys...)
	}

	m.ties = !unique

	return algorithmOp("sort", keys...)
}

func (m algorithmSyntax) naturalOrder(call *ast.CallExpr) bool {
	return isPackageFuncCall(m.info, call, "slices", "Sort") ||
		isPackageFuncCall(m.info, call, "sort", "Ints") ||
		isPackageFuncCall(m.info, call, "sort", "Strings")
}

func (c *algorithmComparator) orderKeys(call *ast.CallExpr) ([]string, bool) {
	if len(call.Args) != algorithmPair {
		return nil, false
	}

	stable := false

	switch {
	case isPackageFuncCall(c.info, call, "sort", "SliceStable"):
		stable, c.byIndex = true, true
	case isPackageFuncCall(c.info, call, "sort", "Slice"):
		c.byIndex = true
	case isPackageFuncCall(c.info, call, "slices", "SortStableFunc"):
		stable = true
	case isPackageFuncCall(c.info, call, "slices", "SortFunc"):
	default:
		return nil, false
	}

	if !c.byIndex && c.naturalComparator(call.Args[1]) {
		return []string{"+"}, stable
	}

	choices := algorithmCases(c.body(call.Args[1]))
	if c.byIndex {
		return c.less(choices), stable
	}

	return c.threeWay(choices), stable
}

func (c *algorithmComparator) naturalComparator(expr ast.Expr) bool {
	if indexed, ok := expr.(*ast.IndexExpr); ok {
		expr = indexed.X
	}

	fn := funcObject(c.info, expr)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "cmp" || fn.Name() != "Compare" {
		return false
	}

	return algorithmScalar(c.output.Type().Underlying().(*types.Slice).Elem())
}

func (c *algorithmComparator) body(arg ast.Expr) []ast.Stmt {
	if lit, ok := arg.(*ast.FuncLit); ok {
		sig := c.info.TypeOf(lit).(*types.Signature)
		c.left, c.right = sig.Params().At(0), sig.Params().At(1)

		return lit.Body.List
	}

	fn := funcObject(c.info, arg)
	if fn == nil || fn.Signature().Recv() != nil {
		return nil
	}

	target := c.analysis.objectTargets[FuncObjectKey(fn)]
	if target == nil {
		return nil
	}

	decl, ok := target.Syntax().(*ast.FuncDecl)
	if !ok || c.info.Defs[decl.Name] != fn || !algorithmBounded(decl.Body.List) {
		return nil
	}

	sig := target.Signature
	c.left, c.right = sig.Params().At(0), sig.Params().At(1)

	return decl.Body.List
}

// For an unstable sort, equal keys can be reordered. Equality on *all*
// fields makes the tied values indistinguishable. A time comparison covers
// the complete field only after proving UTC representation and no monotonic
// readings on every path that reaches the sort.
func algorithmUniqueKeys(elem types.Type, keys []string, canonicalTime bool) bool {
	if indistinguishableScalar(elem) ||
		canonicalTime && (slices.Contains(keys, "+") || slices.Contains(keys, "-")) {
		return true
	}

	obj, ok := elem.Underlying().(*types.Struct)
	if !ok {
		return false
	}

	for field := range obj.Fields() {
		name := "." + field.Name()
		if !indistinguishableScalar(field.Type()) &&
			(algorithmScalar(field.Type()) || !canonicalTime) ||
			(!slices.Contains(keys, "+"+name) && !slices.Contains(keys, "-"+name)) {
			return false
		}
	}

	return true
}

// Two equal strings can have distinct backing storage. A stable sort
// must preserve their order even when their bytes compare equal.
func indistinguishableScalar(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsInteger|types.IsBoolean) != 0
}

func (c *algorithmComparator) less(choices []algorithmCase) []string {
	var keys []string

	for i, entry := range choices {
		rel := c.relation(entry.result)

		key := rel.key()
		if key == "" {
			return nil
		}

		if entry.test == nil {
			if i != len(choices)-1 {
				return nil
			}

			return append(keys, key)
		}

		test := c.relation(entry.test)
		if test.op == token.EQL && i == len(choices)-algorithmPair && choices[i+1].test == nil {
			primary := c.relation(choices[i+1].result)
			if primary.path == test.path && primary.key() != "" {
				return append(keys, primary.key(), key)
			}
		}

		if test.op != token.NEQ || test.path != rel.path {
			return nil
		}

		keys = append(keys, key)
	}

	return nil
}

// A three-way order must test both directions of the same key with opposite
// signs. Missing a direction would treat some unequal elements as ties.
func (c *algorithmComparator) threeWay(choices []algorithmCase) []string {
	var keys []string

	for len(choices) >= algorithmPair {
		key := c.oppositeKeys(choices[0], choices[1])
		if key == "" {
			return nil
		}

		keys = append(keys, key)
		choices = choices[algorithmPair:]
	}

	if len(choices) != 1 || choices[0].test != nil {
		return nil
	}

	tail := choices[0].result
	if c.number(tail, "0") {
		return keys
	}

	if call, ok := tail.(*ast.CallExpr); ok && len(call.Args) == algorithmPair &&
		isPackageFuncCall(c.info, call, "cmp", "Compare") &&
		algorithmScalar(c.info.TypeOf(call.Args[0])) {
		key := c.pair(call.Args[0], call.Args[1], token.LSS).key()
		if key != "" {
			return append(keys, key)
		}
	}

	return nil
}

func (c *algorithmComparator) oppositeKeys(left, right algorithmCase) string {
	if left.test == nil || right.test == nil {
		return ""
	}

	a, b := c.relation(left.test), c.relation(right.test)
	if a.key() == "" || b.key() == "" || a.path != b.path || a.op == b.op {
		return ""
	}

	switch {
	case c.number(left.result, "-1") && c.number(right.result, "1"):
		return a.key()
	case c.number(left.result, "1") && c.number(right.result, "-1"):
		return b.key()
	default:
		return ""
	}
}

func (rel algorithmComparison) key() string {
	switch rel.op.String() {
	case "<":
		return "+" + rel.path
	case ">":
		return "-" + rel.path
	default:
		return ""
	}
}

func (c *algorithmComparator) relation(expr ast.Expr) algorithmComparison {
	switch test := ast.Unparen(expr).(type) {
	case *ast.BinaryExpr:
		if algorithmScalar(c.info.TypeOf(test.X)) {
			return c.pair(test.X, test.Y, test.Op)
		}
	case *ast.CallExpr:
		if x, ok := test.Fun.(*ast.SelectorExpr); ok && len(test.Args) == 1 {
			fn, _, ok := calledFunc(c.info, test)
			if ok && c.directMethod(x) {
				return c.pair(x.X, test.Args[0], c.orderMethod(fn))
			}
		}
	}

	return algorithmComparison{}
}

func (c *algorithmComparator) pair(x, y ast.Expr, op token.Token) algorithmComparison {
	a, left := c.projection(x)

	b, right := c.projection(y)
	if a == nil || b == nil || left != right || a == b {
		return algorithmComparison{}
	}

	if a == c.right {
		switch op.String() {
		case "<":
			op = token.GTR
		case ">":
			op = token.LSS
		}
	}

	return algorithmComparison{left, op}
}

// Only projections of the two arguments are admissible. In particular a
// sort.Slice closure must index the exact slice supplied to the sort.
func (c *algorithmComparator) projection(expr ast.Expr) (types.Object, string) {
	path := ""

	for {
		field, ok := expr.(*ast.SelectorExpr)
		if !ok {
			break
		}

		sel := c.info.Selections[field]
		if sel == nil || sel.Kind() != types.FieldVal || sel.Indirect() || len(sel.Index()) != 1 {
			return nil, ""
		}

		path = "." + field.Sel.Name + path
		expr = field.X
	}

	if c.byIndex {
		index, ok := expr.(*ast.IndexExpr)
		if !ok || identObject(c.info, index.X) != c.output {
			return nil, ""
		}

		expr = index.Index
	}

	obj := identObject(c.info, expr)
	if obj == c.left || obj == c.right {
		return obj, path
	}

	return nil, ""
}

// Resolve value wrappers by their SSA operands. A method name on a user
// type is no evidence that it implements a comparison.
func (c *algorithmComparator) orderMethod(fn *types.Func) token.Token {
	if order := algorithmTimeOrder(fn); order != token.ILLEGAL {
		c.timeOrder = true

		return order
	}

	target := c.analysis.objectTargets[FuncObjectKey(fn)]
	if target == nil || len(target.Params) != algorithmPair {
		return token.ILLEGAL
	}

	switch op := algorithmReturn(target).(type) {
	case *ssa.BinOp:
		if len(target.Blocks[0].Instrs) == algorithmPair && op.X == target.Params[0] &&
			op.Y == target.Params[1] &&
			algorithmScalar(op.X.Type()) {
			return op.Op
		}
	case *ssa.Call:
		if !c.projectedPair(target, op) {
			return token.ILLEGAL
		}

		callee, _ := op.Call.StaticCallee().Object().(*types.Func)
		c.timeOrder = true

		return algorithmTimeOrder(callee)
	}

	return token.ILLEGAL
}

func algorithmReturn(fn *ssa.Function) ssa.Value {
	if len(fn.Blocks) != 1 {
		return nil
	}

	body := fn.Blocks[0].Instrs

	ret, ok := body[len(body)-1].(*ssa.Return)
	if !ok || len(ret.Results) != 1 {
		return nil
	}

	return ret.Results[0]
}

func algorithmTimeMethod(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != algorithmTimePackage ||
		fn.Signature().Recv() == nil {
		return false
	}

	recv, ok := types.Unalias(fn.Signature().Recv().Type()).(*types.Named)

	return ok && recv.Obj().Name() == "Time"
}

func algorithmTimeOrder(fn *types.Func) token.Token {
	if !algorithmTimeMethod(fn) {
		return token.ILLEGAL
	}

	switch fn.Name() {
	case "Before":
		return token.LSS
	case "After":
		return token.GTR
	case "Equal":
		return token.EQL
	default:
		return token.ILLEGAL
	}
}

// A named type may expose its underlying time.Time with a conversion or a
// one-line method. Require the exact same projection on both operands.
func (c *algorithmComparator) projectedPair(target *ssa.Function, op *ssa.Call) bool {
	body := target.Blocks[0].Instrs
	if len(body) != len(target.Params)+algorithmPair || op.Call.StaticCallee() == nil ||
		len(op.Call.Args) != algorithmPair {
		return false
	}

	for i, arg := range op.Call.Args {
		if !c.projectedArgument(arg, target.Params[i]) {
			return false
		}
	}

	return true
}

func (c *algorithmComparator) projectedArgument(arg ssa.Value, param *ssa.Parameter) bool {
	if cast, ok := arg.(*ssa.ChangeType); ok {
		return cast.X == param
	}

	call, ok := arg.(*ssa.Call)
	if !ok || len(call.Call.Args) != 1 || call.Call.Args[0] != param {
		return false
	}

	target := c.analysis.aliases[call.Call.StaticCallee()]
	if target == nil {
		return false
	}

	cast, ok := algorithmReturn(target).(*ssa.ChangeType)

	return ok && len(target.Blocks[0].Instrs) == algorithmPair && cast.X == target.Params[0]
}
