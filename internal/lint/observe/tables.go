package observe

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"go/version"
	"slices"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"
)

// Callers contains only functions whose production and test references
// are all direct calls. The declaration, not the import, owns the key.
type Callers map[*types.Func]Calls

// Keep fixed inputs for the comparison with tests, even when the
// signature rule already covers them in the all-caller check.
type Calls struct {
	Sites  []Invocation
	Fixed  []int
	Shared []Shared
}

// Add supplies the guard walker only when there is a useful production
// fact. A fixed parameter already has a signature finding and its own
// branch evidence. Do not report the same check again for each operand.
func (c Callers) Add(fn *types.Func, sites []Invocation, inputs Arguments) {
	if c == nil || len(sites) == 0 {
		return
	}

	calls := Calls{Sites: sites}
	useful := false

	params := fn.Signature().Params()
	for i := range params.Len() {
		if _, fixed := inputs.Fixed(params.At(i)); fixed {
			calls.Fixed = append(calls.Fixed, i)
			continue
		}

		for _, site := range sites {
			a := site.Args[i]
			if site.Test == "" && (a.Value != nil || a.NonNil || a.IsNil()) {
				useful = true
				break
			}
		}
	}

	if useful {
		c[fn] = calls
	}
}

// Rows supply examples only. The join over all callers always sees the
// original argument, even when a test table can be read in full.
type Invocation struct {
	Args []Input
	Test string
	Rows [][]Input
}

func guaranteedNonNil(info *types.Info, arg ast.Expr, typ types.Type) bool {
	if _, ok := types.Unalias(typ).(*types.TypeParam); ok {
		return false
	}

	if types.IsInterface(typ) {
		actual := info.TypeOf(arg)
		// Boxing a typed nil produces a non-nil interface.
		return actual != nil && !types.IsInterface(actual)
	}

	if pointer, ok := arg.(*ast.UnaryExpr); ok && pointer.Op == token.AND {
		return true
	}

	if _, ok := typ.Underlying().(*types.Signature); !ok {
		return false
	}

	var id *ast.Ident

	switch x := arg.(type) {
	case *ast.FuncLit:
		return true
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	}

	_, ok := info.Uses[id].(*types.Func)

	return ok
}

// Table recognizes a direct range over a literal array or slice,
// including an enclosing loop around a t.Run closure. Keep each row
// together and never combine values from different cases.
func (in *Invocation) Table(
	info *types.Info,
	call *ast.CallExpr,
	stack []ast.Node,
	target func(types.Object) bool,
	limit int,
) {
	if len(call.Args) != len(in.Args) {
		return
	}

	for i, node := range slices.Backward(stack) {
		loop, ok := node.(*ast.RangeStmt)
		if !ok {
			continue
		}

		table, row := rangeTable(info, loop, limit)
		if table == nil {
			continue
		}

		columns := testColumns(info, call, row)
		if len(columns) == 0 || !tablePath(info, stack[i+1:], call.Pos()) ||
			!readOnlyRow(loop.Body, info, row) {
			continue
		}

		in.Rows = in.projectRows(info, call, table, columns, target)

		return
	}
}

func rangeTable(
	info *types.Info,
	loop *ast.RangeStmt,
	limit int,
) (*ast.CompositeLit, types.Object) {
	id, ok := loop.Value.(*ast.Ident)
	if !ok || id.Name == "_" || loop.Tok != token.DEFINE {
		return nil, nil
	}

	row := info.Defs[id]
	if row == nil {
		return nil, nil
	}

	switch t := row.Type().Underlying().(type) {
	case *types.Struct:
	case *types.Basic:
		if t.Info()&(types.IsString|types.IsInteger|types.IsBoolean) == 0 {
			return nil, nil
		}
	default:
		return nil, nil
	}

	return literalRows(info, loop.X, limit), row
}

// A column is either the scalar value of a row or one direct field.
type column struct {
	typ   types.Type
	field *types.Selection
}

func columnAt(info *types.Info, expr ast.Expr, row types.Object) (column, bool) {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		if _, scalar := row.Type().Underlying().(*types.Basic); scalar && info.Uses[x] == row {
			return column{typ: row.Type()}, true
		}
	case *ast.SelectorExpr:
		id, _ := ast.Unparen(x.X).(*ast.Ident)

		sel := info.Selections[x]
		if info.Uses[id] == row && sel != nil && sel.Kind() == types.FieldVal &&
			len(sel.Index()) == 1 {
			return column{typ: sel.Type(), field: sel}, true
		}
	}

	return column{}, false
}

func literalRows(info *types.Info, expr ast.Expr, limit int) *ast.CompositeLit {
	table, ok := ast.Unparen(expr).(*ast.CompositeLit)
	if !ok || len(table.Elts) > limit {
		return nil
	}
	// The source rows must correspond one-to-one with the iterations.
	// Indexed elements and fixed array bounds can introduce implicit zeroes.
	switch t := info.TypeOf(table).Underlying().(type) {
	case *types.Slice:
	case *types.Array:
		if t.Len() != int64(len(table.Elts)) {
			return nil
		}
	default:
		return nil
	}

	for _, elt := range table.Elts {
		if _, keyed := elt.(*ast.KeyValueExpr); keyed {
			return nil
		}
	}

	return table
}

// Do not attribute a filtered row to a conditional call. Closures
// require a fresh range variable on every iteration.
func tablePath(info *types.Info, path []ast.Node, pos token.Pos) bool {
	for i, n := range path {
		switch x := n.(type) {
		case *ast.FuncLit:
			if !inlineCase(info, path[:i], x) {
				return false
			}
		case *ast.CaseClause, *ast.CommClause, *ast.ForStmt, *ast.RangeStmt:
			return false
		case *ast.IfStmt:
			if pos >= x.Body.Pos() {
				return false
			}
		case *ast.BinaryExpr:
			if (x.Op == token.LAND || x.Op == token.LOR) && pos >= x.Y.Pos() {
				return false
			}
		}
	}

	return true
}

// Only project rows across a standalone inline registration. Other
// statements can prevent this callback or a later row from running.
func inlineCase(info *types.Info, parents []ast.Node, lit *ast.FuncLit) bool {
	if len(parents) == 0 || !perIteration(info, lit.Pos()) {
		return false
	}

	for _, parent := range parents {
		if block, ok := parent.(*ast.BlockStmt); ok && len(block.List) != 1 {
			return false
		}
	}

	call, ok := parents[len(parents)-1].(*ast.CallExpr)
	if !ok {
		return false
	}

	return call.Fun == lit || len(call.Args) > 0 && call.Args[len(call.Args)-1] == lit &&
		testingRun(typeutil.StaticCallee(info, call))
}

func perIteration(info *types.Info, pos token.Pos) bool {
	for file, v := range info.FileVersions {
		if file.Pos() <= pos && pos < file.End() {
			return version.Compare(v, "go1.22") >= 0
		}
	}

	return false
}

func testColumns(info *types.Info, call *ast.CallExpr, row types.Object) map[int]column {
	var columns map[int]column

	for i, expr := range call.Args {
		s, ok := columnAt(info, expr, row)
		if !ok {
			continue
		}

		if columns == nil {
			columns = make(map[int]column)
		}

		columns[i] = s
	}

	return columns
}

func readOnlyRow(body *ast.BlockStmt, info *types.Info, row types.Object) bool {
	stable := true

	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if !stable {
			return false
		}

		switch n.(type) {
		case *ast.BranchStmt, *ast.ReturnStmt:
			// An exit after the call can still hide a later row.
			stable = false
			return false
		}

		id, ok := n.(*ast.Ident)
		if !ok || info.Uses[id] != row {
			return true
		}

		i := len(stack) - 1

		if _, scalar := row.Type().Underlying().(*types.Basic); !scalar {
			sel, ok := stack[i].(*ast.SelectorExpr)
			if !ok || info.Selections[sel] == nil || info.Selections[sel].Kind() != types.FieldVal {
				stable = false
				return false
			}

			i--
		}

		// Reject addresses, assignments, indirect field access and
		// method calls that can implicitly take the row's address.
		switch stack[i].(type) {
		case *ast.CallExpr, *ast.BinaryExpr, *ast.SwitchStmt, *ast.IfStmt:
		default:
			stable = false
		}

		return false
	})

	return stable
}

func (in *Invocation) projectRows(
	info *types.Info,
	call *ast.CallExpr,
	table *ast.CompositeLit,
	columns map[int]column,
	target func(types.Object) bool,
) [][]Input {
	sig, ok := info.TypeOf(call.Fun).Underlying().(*types.Signature)
	if !ok || sig.Variadic() || sig.Params().Len() != len(call.Args) {
		return nil
	}

	rows := make([][]Input, 0, len(table.Elts))
	for _, elt := range table.Elts {
		values := slices.Clone(in.Args)

		for i, col := range columns {
			param := sig.Params().At(i).Type()
			// Going through a field can box a typed nil. Only substitute
			// the field initializer when the call copies its exact type.
			if !types.Identical(col.typ, param) {
				continue
			}

			values[i] = col.input(info, elt, target)
		}

		rows = append(rows, values)
	}

	return rows
}

func (col column) input(info *types.Info, expr ast.Expr, target func(types.Object) bool) Input {
	expr = ast.Unparen(expr)
	if col.field == nil {
		return literalInput(info, expr, col.typ, target)
	}

	lit, ok := expr.(*ast.CompositeLit)
	if !ok || !types.Identical(info.TypeOf(lit), col.field.Recv()) {
		return Input{}
	}

	if field := rowValue(lit, col.field); field != nil {
		return literalInput(info, ast.Unparen(field), col.typ, target)
	}

	return zeroInput(col.typ)
}

func rowValue(row *ast.CompositeLit, col *types.Selection) ast.Expr {
	for i, x := range row.Elts {
		if key, ok := x.(*ast.KeyValueExpr); ok {
			if id, ok := key.Key.(*ast.Ident); ok && id.Name == col.Obj().Name() {
				return key.Value
			}
		} else if i == col.Index()[0] {
			return x
		}
	}

	return nil
}

func zeroInput(typ types.Type) Input {
	if types.AssignableTo(types.Typ[types.UntypedNil], typ) {
		return Input{literal: nilLiteral}
	}

	b, ok := typ.Underlying().(*types.Basic)
	if !ok {
		return Input{}
	}

	switch {
	case b.Info()&types.IsBoolean != 0:
		return scalarInput(constant.MakeBool(false))
	case b.Info()&types.IsString != 0:
		return scalarInput(constant.MakeString(""))
	case b.Info()&types.IsInteger != 0:
		return scalarInput(constant.MakeInt64(0))
	}

	return Input{}
}

// Bind the table columns read by the test as well as those passed to
// production. Always select the input and expectation from the same
// immutable row. A nested test callback must capture a fresh row.
func (d Routine) checkRows(c predicate, target func(types.Object) bool) []map[ssa.Value]fact {
	if !d.TestOnly || d.Function.Syntax() == nil {
		return nil
	}

	loop := d.enclosingTable(c)
	if loop == nil {
		return nil
	}

	table, row := rangeTable(d.Info, loop, d.Limit)
	if table == nil || !readOnlyRow(loop.Body, d.Info, row) {
		return nil
	}

	cols := columnReads(d.Info, loop.Body, c.branch.Parent(), row, table.Lbrace)
	if len(cols) == 0 {
		return nil
	}

	return bindRows(d.Info, table, cols, target)
}

// Check the path up to a callback registration here. Replay can only
// evaluate earlier guards in the function that contains the check.
func (d Routine) enclosingTable(c predicate) *ast.RangeStmt {
	var selected *ast.RangeStmt

	fn := c.branch.Parent()

	ast.PreorderStack(d.Function.Syntax(), nil, func(n ast.Node, stack []ast.Node) bool {
		if c.failure < n.Pos() || c.failure > n.End() {
			return false
		}

		// At the body the stack contains the literal and its registration.
		_, call := n.(*ast.CallExpr)
		if fn != d.Function && (len(stack) == 0 || stack[len(stack)-1] != fn.Syntax()) ||
			fn == d.Function && !call {
			return true
		}

		for i, node := range slices.Backward(stack) {
			if loop, ok := node.(*ast.RangeStmt); ok {
				if fn == d.Function || tablePath(d.Info, stack[i+1:], n.Pos()) {
					selected = loop
				}

				break
			}
		}

		return false
	})

	return selected
}

func columnReads(
	info *types.Info,
	body *ast.BlockStmt,
	fn *ssa.Function,
	row types.Object,
	lit token.Pos,
) map[ssa.Value]column {
	positions := make(map[token.Pos]column)
	if _, scalar := row.Type().Underlying().(*types.Basic); scalar {
		positions[lit] = column{typ: row.Type()}
		positions[row.Pos()] = positions[lit]
	} else {
		for node := range ast.Preorder(body) {
			if expr, ok := node.(*ast.SelectorExpr); ok {
				if col, ok := columnAt(info, expr, row); ok {
					positions[expr.Sel.Pos()] = col
				}
			}
		}
	}

	cols := make(map[ssa.Value]column)

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			v, ok := ins.(ssa.Value)
			if !ok {
				continue
			}

			if col, ok := positions[columnPosition(v)]; ok && types.Identical(v.Type(), col.typ) {
				cols[v] = col
			}
		}
	}

	return cols
}

// SSA associates a field read with the selector, a range load with the
// composite literal and a captured scalar with the row declaration.
func columnPosition(v ssa.Value) token.Pos {
	switch op := v.(type) {
	case *ssa.Field:
		return op.Pos()
	case *ssa.Index:
		return op.X.Pos()
	case *ssa.UnOp:
		if op.Op != token.MUL {
			return token.NoPos
		}

		switch src := op.X.(type) {
		case *ssa.IndexAddr:
			return src.X.Pos()
		case *ssa.FieldAddr, *ssa.FreeVar, *ssa.Alloc:
			return src.Pos()
		}
	}

	return token.NoPos
}

func bindRows(
	info *types.Info,
	table *ast.CompositeLit,
	cols map[ssa.Value]column,
	target func(types.Object) bool,
) []map[ssa.Value]fact {
	var rows []map[ssa.Value]fact

	for _, expr := range table.Elts {
		row := make(map[ssa.Value]fact, len(cols))
		for v, col := range cols {
			row[v] = fact{Input: col.input(info, expr, target)}
		}

		rows = append(rows, row)
	}

	return rows
}
