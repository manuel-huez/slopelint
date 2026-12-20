package smells

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// algorithmMatch describes two whole functions. Conditional matches require the
// caller to check the assumptions stated in evidence before sharing code.
type algorithmMatch struct {
	left, right *ast.FuncDecl
	evidence    string
	proven      bool
}

type algorithmSyntax struct {
	info     *types.Info
	analysis *behaviorSSAAnalysis
}

type algorithmModel struct {
	algorithmSyntax
	values                        map[types.Object]string
	source, output, index         types.Object
	prefix, orderAssumption, ties bool
	calls                         map[*ast.CallExpr]string
}

const (
	algorithmItem     = "element"
	algorithmState    = "state"
	algorithmLast     = "last"
	algorithmLastPtr  = "&last"
	algorithmStay     = "unchanged"
	algorithmPair     = 2
	algorithmMaxKey   = 4096
	algorithmMaxNodes = 256
)

func algorithmMatches(pkgs []*Package, analysis *behaviorSSAAnalysis) []algorithmMatch {
	type signature struct {
		params, steps                  string
		helpers, orderAssumption, ties bool
	}

	var matches []algorithmMatch

	first := make(map[signature]*ast.FuncDecl)

	for _, pkg := range pkgs {
		for _, fn := range analysis.candidates[pkg] {
			decl, named := fn.syntax.(*ast.FuncDecl)
			if !named || decl.Recv != nil || hasTypeParams(decl.Type) {
				continue
			}

			m := algorithmModel{
				algorithmSyntax: algorithmSyntax{pkg.TypesInfo, analysis},
				values:          make(map[types.Object]string),
			}

			steps, evidence := m.describe(fn.fn.Signature, decl.Body.List)
			if steps == "" {
				continue
			}

			key := signature{
				fn.signature,
				m.callSequence(decl, steps),
				len(m.calls) > 0,
				m.orderAssumption,
				m.ties,
			}
			if key.steps == "" {
				continue
			}

			if other := first[key]; other != nil {
				matches = append(
					matches,
					algorithmMatch{
						other,
						decl,
						m.evidence(evidence),
						!key.helpers && !key.orderAssumption && !key.ties,
					},
				)
			} else {
				first[key] = decl
			}
		}
	}

	return matches
}

// Preserve the lexical order of opaque calls even when guard inversion
// or a local binding changes the order in which the AST is visited.
func (m *algorithmModel) callSequence(decl *ast.FuncDecl, steps string) string {
	if len(m.calls) == 0 {
		return steps
	}

	sequence := []string{steps}

	for node := range ast.Preorder(decl.Body) {
		if call, ok := node.(*ast.CallExpr); ok {
			if key, opaque := m.calls[call]; opaque {
				sequence = append(sequence, key)
			}
		}
	}

	return algorithmOp("calls", sequence...)
}

func (m *algorithmModel) evidence(steps string) string {
	if len(m.calls) > 0 {
		steps += ". Shared helpers must terminate deterministically without side effects or panics"
	}

	if m.orderAssumption {
		steps += ". Requires a consistent ordering of time values"
	}

	if m.ties {
		steps += ". Requires interchangeable values for equal sort keys"
	}

	return steps
}

func (m *algorithmModel) describe(sig *types.Signature, body []ast.Stmt) (string, string) {
	if sig.Variadic() || sig.Params().Len() == 0 || sig.Results().Len() != 1 {
		return "", ""
	}

	m.source = sig.Params().At(0)

	for i := 1; i < sig.Params().Len(); i++ {
		param := sig.Params().At(i)
		if !algorithmScalar(param.Type()) {
			return "", ""
		}

		m.values[param] = "arg" + strconv.Itoa(i)
	}

	if !algorithmBounded(body) {
		return "", ""
	}

	result := sig.Results().At(0).Type()
	if algorithmScalar(m.source.Type()) && algorithmScalar(result) {
		m.values[m.source] = "arg0"

		switch body[0].(type) {
		case *ast.IfStmt, *ast.SwitchStmt:
			return m.flow(body, ""), "Same branch conditions and returned values"
		}
	}

	if _, ok := m.source.Type().Underlying().(*types.Slice); !ok {
		return "", ""
	}

	return m.fold(body, result)
}

func algorithmBounded(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}

	count := 0
	for range ast.Preorder(&ast.BlockStmt{List: body}) {
		count++
		if count > algorithmMaxNodes {
			return false
		}
	}

	return true
}

// Only the first pass can consume the caller's slice. Its fresh output is
// the only storage that a following sort or prefix compaction can mutate.
func (m *algorithmModel) fold(body []ast.Stmt, result types.Type) (string, string) {
	if len(body) <= algorithmPair {
		return "", ""
	}

	initial := m.initial(body[0], result)
	if initial == "" {
		return "", ""
	}

	step := m.loop(body[1], 0)
	if step == "" || step == algorithmStay {
		return "", ""
	}

	key := algorithmOp("fold", initial, step)
	evidence := "Same initial value, traversal and per-element update"

	rest := body[algorithmPair : len(body)-1]
	if len(rest) > 0 {
		if _, slice := result.Underlying().(*types.Slice); !slice {
			return "", ""
		}

		key, evidence = m.finishSlice(rest, key)
	}

	if !m.returned(body[len(body)-1], m.output) {
		return "", ""
	}

	return key, evidence
}

func (m *algorithmModel) finishSlice(rest []ast.Stmt, key string) (string, string) {
	guarded := m.emptyGuard(rest[0])
	if guarded {
		rest = rest[1:]
		key = algorithmOp("empty-nil", key)
	}

	if len(rest) == 0 {
		return key, "Same filter, traversal and empty result"
	}

	order := m.order(rest[0])
	if order == "" {
		return "", ""
	}

	key = algorithmOp("ordered", key, order)

	rest = rest[1:]
	if len(rest) == 0 {
		return key, "Same slice construction and ordering"
	}

	if !guarded || len(rest) != algorithmPair {
		return "", ""
	}

	step := m.compact(rest[0], rest[1])

	return algorithmOp("compact", key, step), "Same filter, ordering, seed and prefix update"
}

func algorithmResult(result types.Type) bool {
	if slice, ok := result.Underlying().(*types.Slice); ok {
		return !behaviorPointerLike(slice.Elem())
	}

	return algorithmScalar(result)
}

func (m *algorithmModel) initial(stmt ast.Stmt, result types.Type) string {
	if !algorithmResult(result) {
		return ""
	}

	if decl, ok := stmt.(*ast.DeclStmt); ok {
		return m.zeroInitial(decl, result)
	}

	binding, rhs := m.definition(stmt)
	if binding == nil || !types.Identical(binding.Type(), result) {
		return ""
	}

	m.output = binding
	m.values[binding] = algorithmState

	if algorithmScalar(result) {
		return m.expr(rhs)
	}

	call, ok := rhs.(*ast.CallExpr)
	if !ok || !isBuiltinCall(m.info, call, "make") || len(call.Args) < algorithmPair ||
		!m.number(call.Args[1], "0") {
		return ""
	}

	if len(call.Args) == algorithmPair {
		return "empty"
	}

	if m.length(call.Args[algorithmPair], m.source) {
		return "preallocated"
	}

	return ""
}

func (m *algorithmModel) zeroInitial(decl *ast.DeclStmt, result types.Type) string {
	gen, ok := decl.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR || len(gen.Specs) != 1 {
		return ""
	}

	spec := gen.Specs[0].(*ast.ValueSpec)
	if len(spec.Names) != 1 || len(spec.Values) != 0 {
		return ""
	}

	obj := m.info.Defs[spec.Names[0]]
	if obj == nil || !types.Identical(obj.Type(), result) {
		return ""
	}

	m.output = obj
	m.values[obj] = algorithmState

	if _, ok := result.Underlying().(*types.Slice); ok {
		return nilText
	}

	if basic, ok := result.Underlying().(*types.Basic); ok && basic.Info()&types.IsInteger != 0 {
		return "0"
	}

	return ""
}

func (m algorithmSyntax) definition(stmt ast.Stmt) (types.Object, ast.Expr) {
	a, ok := stmt.(*ast.AssignStmt)
	if !ok || a.Tok != token.DEFINE || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return nil, nil
	}

	return identObject(m.info, a.Lhs[0]), ast.Unparen(a.Rhs[0])
}

func (m algorithmSyntax) returned(stmt ast.Stmt, obj types.Object) bool {
	ret, ok := stmt.(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && identObject(m.info, ret.Results[0]) == obj
}

func (m *algorithmModel) emptyGuard(stmt ast.Stmt) bool {
	guard, ok := stmt.(*ast.IfStmt)

	return ok && guard.Init == nil && guard.Else == nil && len(guard.Body.List) == 1 &&
		m.empty(guard.Cond) && m.returned(guard.Body.List[0], types.Universe.Lookup(nilText))
}

func (m *algorithmModel) empty(cond ast.Expr) bool {
	test, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	return ok && test.Op == token.EQL && m.length(test.X, m.output) && m.number(test.Y, "0")
}

func (m algorithmSyntax) length(expr ast.Expr, obj types.Object) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)

	return ok && isBuiltinCall(m.info, call, "len") && len(call.Args) == 1 &&
		identObject(m.info, call.Args[0]) == obj
}

func (m algorithmSyntax) number(expr ast.Expr, want string) bool {
	value := m.info.Types[expr].Value
	return value != nil && value.ExactString() == want
}

// The keys are terms with distinct operation names. Bound expanded aliases as
// well as syntax size, and propagate any unsupported operand to its root.
func algorithmOp(op string, operands ...string) string {
	n := len(op)
	for _, arg := range operands {
		n += len(arg)
		if arg == "" || n > algorithmMaxKey {
			return ""
		}
	}

	return op + "(" + strings.Join(operands, ",") + ")"
}

// A prefix of length one and an empty prefix followed by an unconditional
// first append have the same seed. Every later step writes only the last
// element or appends once, so it cannot overwrite an unread element.
func (m *algorithmModel) compact(init, loop ast.Stmt) string {
	obj, rhs := m.definition(init)

	slice, ok := rhs.(*ast.SliceExpr)
	if !ok || slice.Low != nil || slice.Slice3 || identObject(m.info, slice.X) != m.output {
		return ""
	}

	start := 0
	if m.number(slice.High, "1") {
		start = 1
	} else if !m.number(slice.High, "0") {
		return ""
	}

	m.prefix = true
	m.source = m.output
	m.output = obj
	m.values[obj] = algorithmState
	delete(m.values, m.source)

	return m.loop(loop, start)
}

func (m *algorithmModel) loop(stmt ast.Stmt, start int) string {
	var body []ast.Stmt

	switch loop := stmt.(type) {
	case *ast.RangeStmt:
		if start != 0 || !m.ranged(loop) {
			return ""
		}

		body = loop.Body.List
	case *ast.ForStmt:
		if !m.counted(loop, start) {
			return ""
		}

		body = loop.Body.List
	default:
		return ""
	}

	if m.prefix && start == 0 {
		if len(body) == 0 || !m.seed(body[0]) {
			return ""
		}

		body = body[1:]
	}

	return m.flow(body, algorithmStay)
}

func (m *algorithmModel) ranged(loop *ast.RangeStmt) bool {
	if loop.Tok != token.DEFINE || (identObject(m.info, loop.X) != m.source &&
		!m.length(loop.X, m.source)) {
		return false
	}

	m.index = identObject(m.info, loop.Key)
	if loop.Value != nil {
		if item := identObject(m.info, loop.Value); item != nil {
			m.values[item] = algorithmItem
		}
	}

	return true
}

func (m *algorithmModel) counted(loop *ast.ForStmt, start int) bool {
	index, initial := m.definition(loop.Init)
	if index == nil || !m.number(initial, strconv.Itoa(start)) {
		return false
	}

	cond, ok := loop.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.LSS || identObject(m.info, cond.X) != index ||
		!m.length(cond.Y, m.source) {
		return false
	}

	post, ok := loop.Post.(*ast.IncDecStmt)
	m.index = index

	return ok && post.Tok == token.INC && identObject(m.info, post.X) == index
}

func (m *algorithmModel) seed(stmt ast.Stmt) bool {
	guard, ok := stmt.(*ast.IfStmt)
	if !ok || guard.Init != nil || guard.Else != nil || !m.empty(guard.Cond) {
		return false
	}

	body := guard.Body.List

	return len(body) == algorithmPair && algorithmContinue(body[1]) &&
		m.update(body[0]) == algorithmOp("append", algorithmItem)
}

func algorithmContinue(stmt ast.Stmt) bool {
	branch, ok := stmt.(*ast.BranchStmt)
	return ok && branch.Tok == token.CONTINUE && branch.Label == nil
}

// Fold the continuation into both branches. An update ends an iteration.
// This lets an early continue and an else branch share the same decision tree.
func (m *algorithmModel) flow(body []ast.Stmt, tail string) string {
	if len(body) == 0 {
		return tail
	}

	first, rest := body[0], body[1:]
	switch stmt := first.(type) {
	case *ast.IfStmt:
		return m.branch(stmt, rest, tail)
	case *ast.SwitchStmt:
		if m.output == nil {
			return m.returnCases(algorithmCases(body))
		}

		return ""
	case *ast.BlockStmt:
		return m.flow(stmt.List, m.flow(rest, tail))
	case *ast.ReturnStmt:
		if m.output == nil && len(stmt.Results) == 1 {
			return algorithmOp("return", m.expr(stmt.Results[0]))
		}

		return ""
	case *ast.AssignStmt:
		if stmt.Tok == token.DEFINE || m.rebindItem(stmt, tail) {
			return m.bind(stmt, rest, tail)
		}
	}

	return m.terminal(first, rest, tail)
}

func (m *algorithmModel) branch(stmt *ast.IfStmt, rest []ast.Stmt, tail string) string {
	if stmt.Init != nil {
		branch := *stmt
		branch.Init = nil

		return m.bind(stmt.Init, append([]ast.Stmt{&branch}, rest...), tail)
	}

	next := m.flow(rest, tail)

	other := next
	if stmt.Else != nil {
		other = m.flow([]ast.Stmt{stmt.Else}, next)
	}

	return algorithmIf(m.expr(stmt.Cond), m.flow(stmt.Body.List, next), other)
}

type algorithmCase struct {
	test, result ast.Expr
}

func algorithmCases(body []ast.Stmt) []algorithmCase {
	var cases []algorithmCase

	for _, stmt := range body {
		switch branch := stmt.(type) {
		case *ast.IfStmt:
			ret, ok := singleReturnResults(branch.Body, 1)
			if !ok || branch.Else != nil || branch.Init != nil {
				return nil
			}

			cases = append(cases, algorithmCase{branch.Cond, ret[0]})
		case *ast.SwitchStmt:
			if len(body) != 1 {
				return nil
			}

			return algorithmSwitch(branch)
		case *ast.ReturnStmt:
			if len(branch.Results) != 1 {
				return nil
			}

			return append(cases, algorithmCase{nil, branch.Results[0]})
		default:
			return nil
		}
	}

	return nil
}

func algorithmSwitch(branch *ast.SwitchStmt) []algorithmCase {
	if branch.Init != nil || branch.Tag != nil {
		return nil
	}

	var cases []algorithmCase

	for _, stmt := range branch.Body.List {
		clause := stmt.(*ast.CaseClause)

		ret, ok := singleReturnResults(&ast.BlockStmt{List: clause.Body}, 1)
		if !ok || len(clause.List) > 1 {
			return nil
		}

		entry := algorithmCase{result: ret[0]}
		if len(clause.List) == 1 {
			entry.test = clause.List[0]
		}

		cases = append(cases, entry)
	}

	return cases
}

func (m *algorithmModel) returnCases(cases []algorithmCase) string {
	fallback := ""

	for i, item := range slices.Backward(cases) {
		value := algorithmOp("return", m.expr(item.result))
		if item.test == nil {
			if i != len(cases)-1 {
				return ""
			}

			fallback = value
		} else {
			fallback = algorithmIf(m.expr(item.test), value, fallback)
		}
	}

	return fallback
}

func (m *algorithmModel) terminal(first ast.Stmt, rest []ast.Stmt, tail string) string {
	if m.output == nil {
		return ""
	}

	if algorithmContinue(first) {
		return algorithmStay
	}

	if (len(rest) == 0 && tail == algorithmStay) || (len(rest) == 1 && algorithmContinue(rest[0])) {
		return m.update(first)
	}

	return ""
}

func (m *algorithmModel) rebindItem(a *ast.AssignStmt, tail string) bool {
	return a.Tok == token.ASSIGN && len(a.Lhs) == 1 && tail == algorithmStay &&
		m.values[identObject(m.info, a.Lhs[0])] == algorithmItem
}

func (m *algorithmModel) bind(stmt ast.Stmt, rest []ast.Stmt, tail string) string {
	a, ok := stmt.(*ast.AssignStmt)
	if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 ||
		(a.Tok != token.DEFINE && !m.rebindItem(a, tail)) {
		return ""
	}

	obj := identObject(m.info, a.Lhs[0])
	if obj == nil {
		return ""
	}

	previous := m.values[obj]

	value := m.expr(a.Rhs[0])
	if value == "" {
		return ""
	}

	m.values[obj] = value
	next := m.flow(rest, tail)
	m.values[obj] = previous

	return next
}

func (m *algorithmModel) update(stmt ast.Stmt) string {
	if inc, ok := stmt.(*ast.IncDecStmt); ok && identObject(m.info, inc.X) == m.output {
		if inc.Tok == token.INC {
			return algorithmArithmetic("+", m.output.Type(), algorithmState, "1")
		}

		return algorithmArithmetic("-", m.output.Type(), algorithmState, "1")
	}

	a, ok := stmt.(*ast.AssignStmt)
	if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return ""
	}

	lhs, rhs := a.Lhs[0], ast.Unparen(a.Rhs[0])
	if identObject(m.info, lhs) != m.output {
		return m.fieldUpdate(a)
	}

	if algorithmScalar(m.output.Type()) {
		return m.accumulate(a.Tok, rhs)
	}

	if a.Tok != token.ASSIGN {
		return ""
	}

	return m.appendValue(rhs)
}

func (m *algorithmModel) appendValue(rhs ast.Expr) string {
	call, ok := rhs.(*ast.CallExpr)
	if !ok || !isBuiltinCall(m.info, call, "append") ||
		call.Ellipsis.IsValid() || len(call.Args) != algorithmPair || identObject(m.info, call.Args[0]) != m.output {
		return ""
	}

	return algorithmOp("append", m.expr(call.Args[1]))
}

func (m *algorithmModel) fieldUpdate(a *ast.AssignStmt) string {
	field, ok := a.Lhs[0].(*ast.SelectorExpr)
	if !ok || !m.prefix || a.Tok != token.ASSIGN || behaviorPointerLike(m.info.TypeOf(field)) {
		return ""
	}

	index, ok := field.X.(*ast.IndexExpr)
	if m.values[identObject(m.info, field.X)] != algorithmLastPtr &&
		(!ok || m.indexed(index) != algorithmLast) {
		return ""
	}

	return algorithmOp("set", m.expr(field), m.expr(a.Rhs[0]))
}

func (m *algorithmModel) accumulate(op token.Token, value ast.Expr) string {
	switch op.String() {
	case "=":
		return m.expr(value)
	case "+=", "-=", "*=", "&=", "|=", "^=", "&^=":
		return algorithmArithmetic(
			strings.TrimSuffix(op.String(), "="),
			m.output.Type(),
			algorithmState,
			m.expr(value),
		)
	default:
		return ""
	}
}
