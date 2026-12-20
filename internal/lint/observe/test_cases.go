package observe

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// A duplicate needs the same setup, calls and checks on repeatable
// data. Matching coverage or matching return values are not sufficient.
type caseProof struct {
	info  *types.Info
	files *token.FileSet
	pos   token.Pos
	name  string
	shape *caseTerm
}

type caseKey struct {
	info  *types.Info
	shape *caseTerm
}

// RecheckTests compares the original, distinct test cases after removing
// parameters that have lost all uses in one deletion chain.
type RecheckTests func(map[*types.Var]bool) []RepeatedTest

// DuplicateTests indexes the cases once, for both current and proposed code.
func (s Scenarios) DuplicateTests(target func(types.Object) bool) ([]Gap, RecheckTests) {
	index := caseIndex{
		calls:     repeatableCalls{s.lookup, make(map[*ssa.Function]bool)},
		verified:  make(map[*caseTerm]bool),
		target:    target,
		helpers:   make(map[*types.Func]Routine),
		caseTerms: make(caseTerms),
		byParam:   make(map[*types.Var][]int),
	}

	seen := make(map[caseKey]caseProof)

	var out []Gap

	for _, d := range index.testEntries(s.decls) {
		cases := index.cases(d)

		if s.report != nil && len(cases) > 0 {
			s.report.IndexedTests++
			s.report.IndexedCases += len(cases)
		}

		for _, proof := range cases {
			key := caseKey{d.Info, proof.shape}

			first, dup := seen[key]
			if !dup {
				seen[key] = proof
				index.remember(proof)

				continue
			}

			if !index.repeatable(proof.shape) {
				if s.report != nil {
					s.report.UnverifiedMatches++
				}

				continue
			}

			pos := first.files.PositionFor(first.pos, false)
			out = append(out, Gap{
				Files: proof.files,
				Pos:   proof.pos,
				Kind:  "duplicate_test_case",
				Message: fmt.Sprintf(
					"%s repeats the same deterministic calls, inputs and failure checks as %s at %s:%d. Keep one case or check a distinct outcome",
					proof.name,
					first.name,
					filepath.Base(pos.Filename),
					pos.Line,
				),
			})
		}
	}

	return out, index.after
}

// Record each affected test once, even when it uses one argument in
// several assertions. Walk the shared expression graph, not its expansion.
func (index *caseIndex) remember(proof caseProof) {
	id := len(index.distinct)
	index.distinct = append(index.distinct, proof)
	seen := make(map[*caseTerm]bool)

	work := []*caseTerm{proof.shape}
	for len(work) != 0 {
		t := work[len(work)-1]
		work = work[:len(work)-1]

		if t == nil || seen[t] {
			continue
		}

		seen[t] = true
		work = append(work, t.left, t.right)

		if param, ok := t.object.(*types.Var); ok {
			ids := index.byParam[param]
			if len(ids) == 0 || ids[len(ids)-1] != id {
				index.byParam[param] = append(ids, id)
			}
		}
	}
}

// Erase only constant arguments. Other expressions can contain a call
// or panic even if the callee no longer reads the parameter.
func (index *caseIndex) after(unused map[*types.Var]bool) []RepeatedTest {
	affected := make(map[int]bool)

	for slot := range unused {
		for _, id := range index.byParam[slot] {
			affected[id] = true
		}
	}

	if len(affected) <= 1 {
		return nil
	}

	var matches []RepeatedTest

	seen := make(map[caseKey]caseProof)
	rewrite := make(map[*caseTerm]*caseTerm)
	terms := make(caseTerms)

	for _, id := range slices.Sorted(maps.Keys(affected)) {
		proof := index.distinct[id]
		shape := terms.without(proof.shape, unused, rewrite)
		key := caseKey{proof.info, shape}

		first, dup := seen[key]
		if !dup {
			seen[key] = proof
			continue
		}

		if index.repeatable(proof.shape) {
			matches = append(matches, RepeatedTest{
				Name:     proof.name,
				Position: proof.files.PositionFor(proof.pos, false).String(),
				SameAs:   first.name,
				Original: first.files.PositionFor(first.pos, false).String(),
			})
		}
	}

	return matches
}

func (terms caseTerms) without(
	term *caseTerm, unused map[*types.Var]bool, rewrite map[*caseTerm]*caseTerm,
) *caseTerm {
	if term == nil || rewrite[term] != nil {
		return rewrite[term]
	}

	updated := *term
	updated.left = terms.without(term.left, unused, rewrite)

	if param, ok := term.object.(*types.Var); ok && unused[param] {
		updated.right = nil
	} else {
		updated.right = terms.without(term.right, unused, rewrite)
	}

	rewrite[term] = terms.intern(updated)

	return rewrite[term]
}

// NamedTest identifies a Go test with one *testing.T parameter.
// TestMain with *testing.M and fuzz targets have different contracts.
func (d Routine) NamedTest() bool {
	return d.TestEntry && d.Function != nil && astutil.TestName(d.Function.Name(), "Test") &&
		len(d.Function.Params) == 1 && testParameter(d.Function.Signature) != nil
}

// Collect helpers before parsing tests. A helper can be declared after its caller.
func (index *caseIndex) testEntries(decls []Routine) []Routine {
	var entries []Routine

	for _, d := range decls {
		if !d.TestOnly || d.Function == nil || d.TargetDependent {
			continue
		}

		if d.NamedTest() {
			entries = append(entries, d)
		} else if obj, ok := d.Function.Object().(*types.Func); ok {
			index.helpers[obj] = d
		}
	}

	// Prefer the earlier declaration when names or labels change.
	slices.SortFunc(
		entries,
		func(a, b Routine) int { return int(a.Function.Pos()) - int(b.Function.Pos()) },
	)

	return entries
}

func testParameter(sig *types.Signature) types.Object {
	if sig == nil || sig.Params().Len() == 0 || sig.Results().Len() != 0 || sig.Recv() != nil ||
		sig.TypeParams().Len() != 0 {
		return nil
	}

	param := sig.Params().At(0)

	p, ok := types.Unalias(param.Type()).(*types.Pointer)
	if !ok {
		return nil
	}

	name, ok := types.Unalias(p.Elem()).(*types.Named)
	if !ok || name.Obj().Pkg() == nil || name.Obj().Pkg().Path() != "testing" ||
		name.Obj().Name() != "T" {
		return nil
	}

	return param
}

func (index *caseIndex) parse(d Routine, remaining *int, limit int) (testCase, *ast.FuncDecl) {
	fn, ok := d.Function.Syntax().(*ast.FuncDecl)

	param := testParameter(d.Function.Signature)
	if !ok || fn.Body == nil || param == nil {
		return testCase{}, nil
	}

	return testCase{
		index:     index,
		info:      d.Info,
		param:     param,
		remaining: remaining,
		limit:     limit,
		locals:    make(map[types.Object]*caseTerm),
	}, fn
}

func (index *caseIndex) cases(d Routine) []caseProof {
	budget := instructionBudget

	c, fn := index.parse(d, &budget, d.Limit)
	if fn == nil {
		return nil
	}

	body := c.withoutParallel(fn.Body.List)
	if len(body) == 0 {
		return nil
	}

	first := caseProof{info: d.Info, files: d.Files, pos: fn.Name.Pos(), name: fn.Name.Name}
	if loop, ok := body[0].(*ast.RangeStmt); ok && len(body) == 1 {
		return c.tableCases(first, loop)
	}

	if _, method := c.testingCall(body[0]); testingRun(method) {
		var all []caseProof

		for _, stmt := range body {
			item := first

			item.pos = stmt.Pos()
			if !c.subtest(stmt, &item) {
				return nil
			}

			all = append(all, item)
		}

		return all
	}

	if !c.checks(body) {
		return nil
	}

	first.shape = c.events

	return []caseProof{first}
}

func (c testCase) withoutParallel(body []ast.Stmt) []ast.Stmt {
	if len(body) > 0 {
		if _, method := c.testingCall(body[0]); method != nil && method.Name() == "Parallel" {
			return body[1:]
		}
	}

	return body
}

func (c testCase) subtest(stmt ast.Stmt, item *caseProof) bool {
	call, method := c.testingCall(stmt)
	if !testingRun(method) || len(call.Args) != 2 {
		return false
	}

	label := c.expression(call.Args[0])

	fn, ok := call.Args[1].(*ast.FuncLit)
	if !ok || label == nil || label.literal == "" ||
		c.row != nil && !perIteration(c.info, stmt.Pos()) {
		return false
	}

	sig, _ := c.info.TypeOf(fn).(*types.Signature)
	c.param = testParameter(sig)

	c.locals = maps.Clone(c.locals)
	if c.param == nil || !c.checks(c.withoutParallel(fn.Body.List)) {
		return false
	}

	item.shape = c.events
	item.name += "/" + label.literal

	return true
}

func (c testCase) tableCases(first caseProof, loop *ast.RangeStmt) []caseProof {
	id, ok := loop.Value.(*ast.Ident)

	key, _ := loop.Key.(*ast.Ident)
	if !ok || key == nil || key.Name != "_" || id.Name == "_" || loop.Tok != token.DEFINE {
		return nil
	}

	table := literalRows(c.info, loop.X, instructionBudget)

	c.row = c.info.Defs[id]
	if table == nil || c.row == nil {
		return nil
	}

	var all []caseProof

	for row, elt := range table.rows {
		item := first
		item.name += fmt.Sprintf(" row %d", row+1)

		item.pos = elt.Pos()
		if !c.rowProof(elt, loop.Body.List, &item) {
			return nil
		}

		all = append(all, item)
	}

	return all
}

// Check every field, including unused fields, for setup effects.
func (c *testCase) literalRecord(row *ast.CompositeLit) bool {
	if _, record := c.row.Type().Underlying().(*types.Struct); !record ||
		!types.Identical(c.info.TypeOf(row), c.row.Type()) {
		return false
	}

	for _, cell := range row.Elts {
		if pair, keyed := cell.(*ast.KeyValueExpr); keyed {
			cell = pair.Value
		}

		if c.info.Types[cell].Value == nil {
			return false
		}
	}

	c.literal = row

	return true
}

func (c testCase) rowProof(elt ast.Expr, body []ast.Stmt, item *caseProof) bool {
	c.locals = make(map[types.Object]*caseTerm)
	if row, ok := elt.(*ast.CompositeLit); ok {
		if !c.literalRecord(row) {
			return false
		}
	} else {
		v := c.scalar(literalInput(c.info, elt, c.row.Type(), c.index.target), c.row.Type())
		if v == nil {
			return false
		}

		c.locals[c.row] = v
	}

	if len(body) == 1 && c.subtest(body[0], item) {
		return true
	}

	if !c.checks(body) {
		return false
	}

	item.shape = c.events

	return true
}

func (c *testCase) checks(stmts []ast.Stmt) bool {
	for _, stmt := range stmts {
		*c.remaining--
		if *c.remaining < 0 || !c.statement(stmt) {
			return false
		}
	}

	return c.asserted
}

func (c *testCase) statement(stmt ast.Stmt) bool {
	switch x := stmt.(type) {
	case *ast.AssignStmt:
		return c.bind(x)
	case *ast.IfStmt:
		return c.assertion(x)
	case *ast.ExprStmt:
		call, method := c.testingCall(stmt)
		if method != nil {
			return method.Name() == "Helper"
		}

		return call != nil && c.helper(call)
	}

	return false
}

func (c *testCase) helper(call *ast.CallExpr) bool {
	d, ok := c.index.helpers[typeutil.StaticCallee(c.info, call)]
	if !ok || c.limit <= 1 || len(call.Args) != len(d.Function.Params) {
		return false
	}

	nested, fn := c.index.parse(d, c.remaining, c.limit-1)
	if fn == nil {
		return false
	}

	id, _ := call.Args[0].(*ast.Ident)
	if c.info.Uses[id] != c.param {
		return false
	}

	for i, expr := range call.Args[1:] {
		param := d.Function.Params[i+1].Object()
		if _, scalar := param.Type().Underlying().(*types.Basic); !scalar {
			return false
		}

		value := c.expression(expr)
		if value == nil {
			return false
		}

		nested.locals[param] = value
	}

	nested.events = c.events
	if !nested.checks(fn.Body.List) {
		return false
	}

	c.events, c.asserted = nested.events, true

	return true
}

// A case key is a sequence of typed operations, not paths or line
// numbers. Interning the operands makes equality exact and prevents
// the key from expanding exponentially through reused local variables.
type caseTerm struct {
	op          token.Token
	typ         types.Type
	object      types.Object
	literal     string
	left, right *caseTerm
	depends     bool
	slot        int
}

type caseIndex struct {
	caseTerms
	distinct []caseProof
	byParam  map[*types.Var][]int
	calls    repeatableCalls
	target   func(types.Object) bool
	helpers  map[*types.Func]Routine
	verified map[*caseTerm]bool
}

type caseTerms map[caseTerm]*caseTerm

func (terms caseTerms) intern(term caseTerm) *caseTerm {
	if found := terms[term]; found != nil {
		return found
	}

	terms[term] = &term

	return &term
}

type testCase struct {
	index     *caseIndex
	info      *types.Info
	param     types.Object
	row       types.Object
	literal   *ast.CompositeLit
	locals    map[types.Object]*caseTerm
	events    *caseTerm
	asserted  bool
	remaining *int
	limit     int
}

func (c *testCase) scalar(v Input, typ types.Type) *caseTerm {
	if v.Value == nil {
		return nil
	}

	return c.index.intern(caseTerm{literal: v.literal, typ: types.Default(types.Unalias(typ))})
}

func (c *testCase) expression(expr ast.Expr) *caseTerm {
	*c.remaining--
	if *c.remaining < 0 {
		return nil
	}

	e := ast.Unparen(expr)

	tv := c.info.Types[e]
	if tv.IsNil() {
		return c.index.intern(caseTerm{literal: nilLiteral, typ: tv.Type})
	}

	if tv.Value != nil {
		return c.scalar(literalInput(c.info, e, tv.Type, c.index.target), tv.Type)
	}

	switch x := e.(type) {
	case *ast.Ident:
		return c.locals[c.info.Uses[x]]
	case *ast.SelectorExpr:
		if c.literal != nil {
			if col, ok := columnAt(c.info, x, c.row); ok {
				return c.scalar(col.input(c.info, c.literal, c.index.target), col.typ)
			}
		}
	case *ast.CallExpr:
		return c.productionCall(x)
	case *ast.UnaryExpr:
		return c.unary(x)
	case *ast.BinaryExpr:
		return c.binary(x)
	}

	return nil
}

func (c *testCase) unary(x *ast.UnaryExpr) *caseTerm {
	if !slices.Contains([]token.Token{token.NOT, token.SUB, token.XOR, token.ADD}, x.Op) {
		return nil
	}

	v := c.expression(x.X)
	if v == nil {
		return nil
	}

	return c.index.intern(caseTerm{op: x.Op, left: v, depends: v.depends})
}

func (c *testCase) binary(x *ast.BinaryExpr) *caseTerm {
	if canPanic(x.Op) {
		return nil
	}

	left := c.expression(x.X)
	before := c.events

	right := c.expression(x.Y)
	if left == nil || right == nil {
		return nil
	}
	// Record exactly which calls the left operand controls. A call
	// made unconditionally in setup must not match a conditional one.
	if before != c.events && (x.Op == token.LAND || x.Op == token.LOR) {
		conditional := c.index.intern(caseTerm{op: x.Op, left: left, right: c.events})
		c.events = c.index.intern(caseTerm{op: token.SEMICOLON, left: before, right: conditional})
	}

	return c.index.intern(
		caseTerm{op: x.Op, left: left, right: right, depends: left.depends || right.depends},
	)
}

// Even calls with equal results must target the same function.
func (c *testCase) productionCall(call *ast.CallExpr) *caseTerm {
	obj := typeutil.Callee(c.info, call)
	fn, _ := obj.(*types.Func)
	// A string query can observe a production result. By itself it
	// does not make an assertion a check on the program.
	_, query := stringFunction(fn)
	if obj == types.Universe.Lookup("len") {
		query = c.info.TypeOf(call.Args[0]).Underlying() == types.Typ[types.String]
	}

	var params *types.Tuple

	depends := !query
	if depends {
		if fn == nil || fn.Signature().Recv() != nil || fn.Signature().TypeParams().Len() != 0 {
			return nil
		}

		body := c.index.calls.lookup.Stable(fn)
		if body == nil {
			return nil
		}

		params = body.Signature.Params()
	}

	var args *caseTerm

	for i, arg := range call.Args {
		v := c.expression(arg)
		if v == nil {
			return nil
		}

		depends = depends || v.depends

		argument := caseTerm{op: token.COMMA, left: args, right: v}
		if i < params.Len() && v.literal != "" {
			argument.object = params.At(i)
		}

		args = c.index.intern(argument)
	}

	// Identify the invocation by its place in the sequence. Two calls
	// with identical inputs can return distinct errors.
	c.events = c.index.intern(
		caseTerm{op: token.LPAREN, object: obj, left: c.events, right: args, depends: depends},
	)

	return c.events
}

func (c *testCase) testingCall(stmt ast.Stmt) (*ast.CallExpr, *types.Func) {
	expression, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, nil
	}

	call, ok := expression.X.(*ast.CallExpr)
	if !ok {
		return nil, nil
	}

	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return call, nil
	}

	id, ok := sel.X.(*ast.Ident)
	if !ok || c.info.Uses[id] != c.param {
		return call, nil
	}

	fn := typeutil.StaticCallee(c.info, call)
	if !testingMethod(fn) {
		return call, nil
	}

	return call, fn
}

func (c *testCase) bind(stmt ast.Stmt) bool {
	a, ok := stmt.(*ast.AssignStmt)
	if !ok || a.Tok != token.DEFINE {
		return false
	}

	values := c.assignmentValues(a)
	if len(values) != len(a.Lhs) {
		return false
	}

	for i, lhs := range a.Lhs {
		id, _ := lhs.(*ast.Ident)

		v := c.info.Defs[id]
		if v == nil && (id == nil || id.Name != "_") {
			return false
		}

		if v != nil {
			c.locals[v] = values[i]
		}
	}

	return true
}

// A multiple return is one call. Keep the result positions distinct,
// even when two slots have the same type or one is discarded.
func (c *testCase) assignmentValues(a *ast.AssignStmt) []*caseTerm {
	values := make([]*caseTerm, len(a.Lhs))
	if len(a.Lhs) == len(a.Rhs) {
		for i, expr := range a.Rhs {
			values[i] = c.expression(expr)
			if values[i] == nil {
				return nil
			}
		}

		return values
	}

	if len(a.Rhs) != 1 {
		return nil
	}

	tuple := c.expression(a.Rhs[0])
	if tuple == nil || tuple.op != token.LPAREN {
		return nil
	}

	for i := range values {
		values[i] = c.index.intern(
			caseTerm{op: token.LBRACK, left: tuple, slot: i, depends: tuple.depends},
		)
	}

	return values
}

func (c *testCase) assertion(stmt *ast.IfStmt) bool {
	if stmt.Else != nil || len(stmt.Body.List) != 1 || stmt.Init != nil && !c.bind(stmt.Init) {
		return false
	}

	call, fn := c.testingCall(stmt.Body.List[0])
	if !failureMethod(fn) {
		return false
	}

	condition := c.expression(stmt.Cond)
	if condition == nil || !condition.depends {
		return false
	}
	// User-defined formatters can run code. A diagnostic may read plain
	// scalars, nil and errors whose construction we verify on a match.
	before := c.events
	for _, arg := range call.Args {
		if !plainDiagnostic(c.info.TypeOf(arg)) || c.expression(arg) == nil || before != c.events {
			return false
		}
	}

	c.events = c.index.intern(caseTerm{op: token.IF, object: fn, left: before, right: condition})
	c.asserted = true

	return true
}

// Check the call chain only for a matching pair. The two cases have
// the same interned terms, including any calls made during setup.
func (index *caseIndex) repeatable(t *caseTerm) bool {
	if t == nil {
		return true
	}

	if ok, seen := index.verified[t]; seen {
		return ok
	}

	ok := index.repeatable(t.left) && index.repeatable(t.right)
	if fn, isFunc := t.object.(*types.Func); ok && isFunc && t.op == token.LPAREN {
		if _, query := stringFunction(fn); !query {
			ok = index.calls.accepts(fn)
		}
	}

	index.verified[t] = ok

	return ok
}

func plainDiagnostic(t types.Type) bool {
	_, basic := types.Unalias(t).(*types.Basic)
	return basic || isBuiltinError(t)
}

func isBuiltinError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

// For a duplicate test the same call must always observe the same
// state. Require the whole direct call chain to operate only on copied
// scalars, without reads of global or aliased memory. Unknown is a veto.
type repeatableCalls struct {
	lookup  Lookup
	checked map[*ssa.Function]bool
}

func (calls repeatableCalls) accepts(obj *types.Func) bool {
	if obj == nil {
		return false
	}

	fn := calls.lookup.Stable(obj)
	if fn == nil || len(fn.Blocks) == 0 || fn.Recover != nil {
		return false
	}

	if known, ok := calls.checked[fn]; ok {
		return known
	}
	// One answer per function. Recursion encounters the provisional
	// false result and prevents the entire cycle from qualifying.
	calls.checked[fn] = false
	pure := calls.body(fn)
	calls.checked[fn] = pure

	return pure
}

func (calls repeatableCalls) body(fn *ssa.Function) bool {
	if !scalarSignature(fn.Signature) {
		return false
	}

	for _, b := range fn.Blocks {
		// Even a pure call can prevent later checks from running.
		for _, next := range b.Succs {
			if next.Index <= b.Index {
				return false
			}
		}

		for _, ins := range b.Instrs {
			if !calls.repeatable(ins) {
				return false
			}
		}
	}

	return true
}

func scalarSignature(sig *types.Signature) bool {
	if sig.Results().Len() == 0 || sig.Recv() != nil || sig.Variadic() ||
		sig.TypeParams().Len() != 0 {
		return false
	}

	for _, tuple := range []*types.Tuple{sig.Params(), sig.Results()} {
		for v := range tuple.Variables() {
			if tuple == sig.Results() && isBuiltinError(v.Type()) {
				continue
			}

			b, ok := v.Type().Underlying().(*types.Basic)
			if !ok || b.Info()&(types.IsBoolean|types.IsInteger|types.IsString) == 0 {
				return false
			}
		}
	}

	return true
}

func (calls repeatableCalls) repeatable(ins ssa.Instruction) bool {
	if totalOperation(ins) != nil {
		return true
	}

	switch op := ins.(type) {
	case *ssa.If, *ssa.Return, *ssa.Jump, *ssa.DebugRef:
		return true
	case *ssa.Call:
		fn := staticFunc(op)
		// errors.New always creates a distinct error from a string.
		// An arbitrary formatter can run user code.
		return ErrorConstructor(fn) && fn.Pkg().Path() == "errors" || calls.accepts(fn)
	case *ssa.Extract:
		_, ok := op.Tuple.(*ssa.Call)
		return ok
	}

	return false
}
