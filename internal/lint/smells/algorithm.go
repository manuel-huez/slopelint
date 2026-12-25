package smells

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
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
	facts                 *algorithmFacts
	values                map[types.Object]string
	source, output, index types.Object
	prefix, canonical     bool
	entry                 ast.Expr
	zoneRead              string
	calls                 map[*ast.CallExpr]string
}

// A root can compare a whole sequence. Inlined expressions never start
// a second traversal or set the ordering requirements for their caller.
type algorithmRoot struct {
	model                            algorithmModel
	orderAssumption, ties, timeOrder bool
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

const algorithmTimePackage = "time"
const utcName = "UTC"

// Each root gets its own facts. Nested calls share the expansion budget and
// the proof that every time field in a term has canonical UTC representation.
type algorithmFacts struct {
	packages  map[*types.Package]*Package
	clock     map[types.Type]bool
	fixedUTC  bool
	utc       map[string]bool
	guards    map[string]algorithmGuard
	active    map[*ssa.Function]bool
	remaining int
}

func algorithmSources(pkgs []*Package, closedWorld bool) algorithmFacts {
	f := algorithmFacts{
		packages:  make(map[*types.Package]*Package, len(pkgs)),
		clock:     make(map[types.Type]bool),
		fixedUTC:  closedWorld,
		remaining: algorithmMaxNodes,
	}

	for _, pkg := range pkgs {
		f.packages[pkg.TypesPkg] = pkg

		for _, dep := range pkg.TypesPkg.Imports() {
			if dep.Path() == algorithmTimePackage {
				f.clock[dep.Scope().Lookup("Time").Type().Underlying()] = true
				f.fixedUTC = f.fixedUTC && !ChangesUTC(pkg.CompiledFiles, pkg.TypesInfo)
			}
		}
	}

	return f
}

// time.UTC is an exported variable, so another package can replace it or
// retain its address. In either case Date may panic or use another location.
func ChangesUTC(files []*ast.File, info *types.Info) bool {
	isUTC := func(x ast.Expr) bool {
		if ptr, ok := ast.Unparen(x).(*ast.StarExpr); ok {
			x = ptr.X
		}

		return algorithmUTC(info, x)
	}

	for _, file := range files {
		for n := range ast.Preorder(file) {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if slices.ContainsFunc(x.Lhs, isUTC) {
					return true
				}
			case *ast.RangeStmt:
				if isUTC(x.Key) || isUTC(x.Value) {
					return true
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND && isUTC(x.X) {
					return true
				}
			}
		}
	}

	return false
}

func algorithmUTC(info *types.Info, expr ast.Expr) bool {
	if sel, ok := ast.Unparen(expr).(*ast.SelectorExpr); ok {
		expr = sel.Sel
	}

	if info == nil {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		return ok && id.Name == utcName
	}

	v, ok := identObject(info, expr).(*types.Var)

	return ok && v.Pkg() != nil && v.Pkg().Path() == algorithmTimePackage && v.Name() == utcName &&
		v.Parent() == v.Pkg().Scope()
}

func (f *algorithmFacts) model(info *types.Info, analysis *behaviorSSAAnalysis) algorithmModel {
	return algorithmModel{
		algorithmSyntax: algorithmSyntax{info, analysis},
		facts:           f,
		values:          make(map[types.Object]string),
		canonical:       true,
	}
}

func (f *algorithmFacts) markUTC(value string) string {
	if value == "" {
		return ""
	}

	if f.utc == nil {
		f.utc = make(map[string]bool)
	}

	f.utc[value] = true

	return value
}

func algorithmMatches(
	pkgs []*Package,
	analysis *behaviorSSAAnalysis,
	closedWorld bool,
) []algorithmMatch {
	type signature struct {
		params, steps                  string
		helpers, orderAssumption, ties bool
	}

	var matches []algorithmMatch

	sources := algorithmSources(pkgs, closedWorld)
	first := make(map[signature]*ast.FuncDecl)

	for _, pkg := range pkgs {
		for _, fn := range analysis.candidates[pkg] {
			decl, named := fn.syntax.(*ast.FuncDecl)
			if !named || decl.Recv != nil || hasTypeParams(decl.Type) {
				continue
			}

			facts := sources
			m := algorithmRoot{model: facts.model(pkg.TypesInfo, analysis)}

			steps, evidence := m.describe(fn.fn.Signature, decl.Body.List)
			if steps == "" {
				continue
			}

			key := signature{
				fn.signature,
				m.model.callSequence(decl, steps),
				len(m.model.calls) > 0,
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

func (m *algorithmRoot) evidence(steps string) string {
	if len(m.model.calls) > 0 {
		steps += ". Shared helpers must terminate deterministically without side effects or panics"
	}

	if m.orderAssumption {
		steps += ". Requires a consistent ordering of time values"
	} else if m.timeOrder {
		steps += ". All time keys are normalized to UTC without monotonic readings"
	}

	if m.ties {
		steps += ". Requires interchangeable values for equal sort keys"
	}

	return steps
}

func (m *algorithmRoot) describe(sig *types.Signature, body []ast.Stmt) (string, string) {
	if sig.Variadic() || sig.Params().Len() == 0 || sig.Results().Len() != 1 {
		return "", ""
	}

	m.model.source = sig.Params().At(0)

	for i := 1; i < sig.Params().Len(); i++ {
		param := sig.Params().At(i)
		if !algorithmScalar(param.Type()) {
			return "", ""
		}

		m.model.values[param] = "arg" + strconv.Itoa(i)
	}

	if !algorithmBounded(body) {
		return "", ""
	}

	result := sig.Results().At(0).Type()
	if algorithmScalar(m.model.source.Type()) && algorithmScalar(result) {
		m.model.values[m.model.source] = "arg0"

		switch body[0].(type) {
		case *ast.IfStmt, *ast.SwitchStmt:
			return m.model.flow(body, ""), "Same branch conditions and returned values"
		}
	}

	if _, ok := m.model.source.Type().Underlying().(*types.Slice); !ok {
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
func (m *algorithmRoot) fold(body []ast.Stmt, result types.Type) (string, string) {
	if len(body) <= algorithmPair {
		return "", ""
	}

	initial := m.initial(body[0], result)
	if initial == "" {
		return "", ""
	}

	step := m.step(m.traversal(body[1], 0))
	if step == "" || step == algorithmStay {
		return "", ""
	}

	key := algorithmOp("fold", initial, step)
	evidence := "Equal initial states and updates preserve equal results after every input prefix"

	rest := body[algorithmPair : len(body)-1]
	if len(rest) > 0 {
		if _, slice := result.Underlying().(*types.Slice); !slice {
			return "", ""
		}

		key, evidence = m.finishSlice(rest, key)
	}

	if !m.model.returned(body[len(body)-1], m.model.output) {
		return "", ""
	}

	return key, evidence
}

func (m *algorithmRoot) finishSlice(rest []ast.Stmt, key string) (string, string) {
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

	evidence := "Same filter and ordering. The seeds agree and each step preserves the same " +
		"compacted prefix without overwriting unread elements"
	if !m.ties && !m.orderAssumption {
		evidence += ". Equal keys preserve the same output"
	}

	return algorithmOp("compact", key, step), evidence
}

func algorithmResult(result types.Type) bool {
	if slice, ok := result.Underlying().(*types.Slice); ok {
		return !behaviorPointerLike(slice.Elem())
	}

	return algorithmScalar(result)
}

func (m *algorithmRoot) initial(stmt ast.Stmt, result types.Type) string {
	if !algorithmResult(result) {
		return ""
	}

	if decl, ok := stmt.(*ast.DeclStmt); ok {
		return m.zeroInitial(decl, result)
	}

	binding, rhs := m.model.definition(stmt)
	if binding == nil || !types.Identical(binding.Type(), result) {
		return ""
	}

	m.model.output = binding
	m.model.values[binding] = algorithmState

	if algorithmScalar(result) {
		return m.model.expr(rhs)
	}

	call, ok := rhs.(*ast.CallExpr)
	if !ok || !isBuiltinCall(m.model.info, call, "make") || len(call.Args) < algorithmPair ||
		!m.model.number(call.Args[1], "0") {
		return ""
	}

	if len(call.Args) == algorithmPair {
		return "empty"
	}

	if m.model.length(call.Args[algorithmPair], m.model.source) {
		return "preallocated"
	}

	return ""
}

func (m *algorithmRoot) zeroInitial(decl *ast.DeclStmt, result types.Type) string {
	gen, ok := decl.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR || len(gen.Specs) != 1 {
		return ""
	}

	spec := gen.Specs[0].(*ast.ValueSpec)
	if len(spec.Names) != 1 || len(spec.Values) != 0 {
		return ""
	}

	obj := m.model.info.Defs[spec.Names[0]]
	if obj == nil || !types.Identical(obj.Type(), result) {
		return ""
	}

	m.model.output = obj
	m.model.values[obj] = algorithmState

	if _, ok := result.Underlying().(*types.Slice); ok {
		return nilText
	}

	if astutil.IsInteger(result) {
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

func (m *algorithmRoot) emptyGuard(stmt ast.Stmt) bool {
	guard, ok := stmt.(*ast.IfStmt)

	return ok && guard.Init == nil && guard.Else == nil && len(guard.Body.List) == 1 &&
		m.empty(guard.Cond) && m.model.returned(guard.Body.List[0], types.Universe.Lookup(nilText))
}

func (m *algorithmRoot) empty(cond ast.Expr) bool {
	test, ok := ast.Unparen(cond).(*ast.BinaryExpr)

	return ok && test.Op == token.EQL && m.model.length(test.X, m.model.output) &&
		m.model.number(test.Y, "0")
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
func (m *algorithmRoot) compact(init, loop ast.Stmt) string {
	obj, rhs := m.model.definition(init)

	slice, ok := rhs.(*ast.SliceExpr)
	if !ok || slice.Low != nil || slice.Slice3 ||
		identObject(m.model.info, slice.X) != m.model.output {
		return ""
	}

	start := 0
	if m.model.number(slice.High, "1") {
		start = 1
	} else if !m.model.number(slice.High, "0") {
		return ""
	}

	if m.model.canonical {
		m.model.facts.markUTC(algorithmItem)
		m.model.facts.markUTC(algorithmLast)
	}

	m.model.source = m.model.output
	m.model.output = obj
	m.model.values[obj] = algorithmState
	delete(m.model.values, m.model.source)

	body := m.traversal(loop, start)
	if start == 0 {
		body = m.seed(body)
		if body == nil {
			return ""
		}
	}
	// Reads of the last element are safe ONLY after proving the seed.
	m.model.prefix = true

	return m.step(body)
}

func (m *algorithmRoot) traversal(stmt ast.Stmt, start int) []ast.Stmt {
	switch loop := stmt.(type) {
	case *ast.RangeStmt:
		if m.ranged(loop, start) {
			return loop.Body.List
		}
	case *ast.ForStmt:
		if m.counted(loop, start) {
			return loop.Body.List
		}
	}

	return nil
}

func (m *algorithmRoot) step(body []ast.Stmt) string {
	if body == nil {
		return ""
	}
	// Reading calendar fields on a non-UTC input can initialize time.Local.
	// Match that operation at the same unconditional point in each iteration.
	m.model.zoneRead = ""
	m.model.entry = algorithmEntry(body)
	step := m.model.flow(body, algorithmStay)
	m.model.entry = nil

	if m.model.zoneRead != "" {
		return algorithmOp("entry", m.model.zoneRead, step)
	}

	return step
}

func (m *algorithmRoot) ranged(loop *ast.RangeStmt, start int) bool {
	if loop.Tok != token.DEFINE {
		return false
	}

	m.model.index = identObject(m.model.info, loop.Key)
	if start == 1 {
		tail, ok := ast.Unparen(loop.X).(*ast.SliceExpr)
		if !ok || identObject(m.model.info, tail.X) != m.model.source || tail.High != nil ||
			!m.model.number(tail.Low, "1") {
			return false
		}

		// The range index is relative to the suffix, not the original slice.
		m.model.index = nil
	} else if identObject(m.model.info, loop.X) != m.model.source && !m.model.length(loop.X, m.model.source) {
		return false
	}

	if loop.Value != nil {
		if item := identObject(m.model.info, loop.Value); item != nil {
			m.model.values[item] = algorithmItem
		}
	}

	return true
}

func (m *algorithmRoot) counted(loop *ast.ForStmt, start int) bool {
	index, initial := m.model.definition(loop.Init)
	if index == nil || !m.model.number(initial, strconv.Itoa(start)) {
		return false
	}

	cond, ok := loop.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.LSS || identObject(m.model.info, cond.X) != index ||
		!m.model.length(cond.Y, m.model.source) {
		return false
	}

	post, ok := loop.Post.(*ast.IncDecStmt)
	m.model.index = index

	return ok && post.Tok == token.INC && identObject(m.model.info, post.X) == index
}

// The first iteration must append exactly its input and stop. Once the
// prefix is nonempty, discard only the test of its initial length.
func (m *algorithmRoot) seed(body []ast.Stmt) []ast.Stmt {
	if len(body) == 0 {
		return nil
	}

	guard, ok := body[0].(*ast.IfStmt)
	if !ok || guard.Init != nil {
		return nil
	}

	tail := ""
	if len(body) == 1 {
		tail = algorithmStay
	}

	if m.model.flow(guard.Body.List, tail) != algorithmOp("append", algorithmItem) {
		return nil
	}

	if m.empty(guard.Cond) {
		if guard.Else == nil {
			return body[1:]
		}

		return append([]ast.Stmt{guard.Else}, body[1:]...)
	}

	cond, ok := ast.Unparen(guard.Cond).(*ast.BinaryExpr)
	if !ok || cond.Op != token.LOR || !m.empty(cond.X) {
		return nil
	}

	branch := *guard
	branch.Cond = cond.Y

	return append([]ast.Stmt{&branch}, body[1:]...)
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
			return m.result(stmt.Results[0])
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

	return m.facts.choose(m.expr(stmt.Cond), m.flow(stmt.Body.List, next), other)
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
		value := m.result(item.result)
		if item.test == nil {
			if i != len(cases)-1 {
				return ""
			}

			fallback = value
		} else {
			fallback = m.facts.choose(m.expr(item.test), value, fallback)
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

	return algorithmOp("append", m.result(call.Args[1]))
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

	return algorithmOp("set", m.expr(field), m.result(a.Rhs[0]))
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

func singleReturnResults(body *ast.BlockStmt, count int) ([]ast.Expr, bool) {
	if body == nil || len(body.List) != 1 {
		return nil, false
	}

	ret, ok := body.List[0].(*ast.ReturnStmt)
	if !ok {
		return nil, false
	}

	return ret.Results, len(ret.Results) == count
}
