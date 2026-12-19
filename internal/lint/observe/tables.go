package observe

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"go/version"
	"slices"

	"golang.org/x/tools/go/ssa"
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

// Table recognizes a direct range over a literal slice of records,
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

		table, row := recordTable(info, loop, limit)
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

func recordTable(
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

	if _, ok := row.Type().Underlying().(*types.Struct); !ok {
		return nil, nil
	}

	return literalRows(info, loop.X, limit), row
}

func tableColumn(info *types.Info, expr ast.Expr, row types.Object) *types.Selection {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok {
		return nil
	}

	id, _ := ast.Unparen(sel.X).(*ast.Ident)

	col := info.Selections[sel]
	if info.Uses[id] != row || col == nil || col.Kind() != types.FieldVal || len(col.Index()) != 1 {
		return nil
	}

	return col
}

func literalRows(info *types.Info, expr ast.Expr, limit int) *ast.CompositeLit {
	table, ok := ast.Unparen(expr).(*ast.CompositeLit)
	if !ok || len(table.Elts) > limit {
		return nil
	}
	// A fixed-size array can visit omitted zero rows.
	if a, ok := info.TypeOf(table).Underlying().(*types.Array); ok &&
		a.Len() != int64(len(table.Elts)) {
		return nil
	}

	return table
}

// Do not attribute a filtered row to a conditional call. Closures
// require a fresh range variable on every iteration.
func tablePath(info *types.Info, path []ast.Node, pos token.Pos) bool {
	for _, n := range path {
		switch x := n.(type) {
		case *ast.FuncLit:
			if !perIteration(info, pos) {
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

func perIteration(info *types.Info, pos token.Pos) bool {
	for file, v := range info.FileVersions {
		if file.Pos() <= pos && pos < file.End() {
			return version.Compare(v, "go1.22") >= 0
		}
	}

	return false
}

func testColumns(info *types.Info, call *ast.CallExpr, row types.Object) map[int]*types.Selection {
	var columns map[int]*types.Selection

	for i, expr := range call.Args {
		s := tableColumn(info, expr, row)
		if s == nil {
			continue
		}

		if columns == nil {
			columns = make(map[int]*types.Selection)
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

		sel, ok := stack[i].(*ast.SelectorExpr)
		if !ok || info.Selections[sel] == nil || info.Selections[sel].Kind() != types.FieldVal {
			stable = false
			return false
		}
		// Reject addresses, assignments, indirect field access and
		// method calls that can implicitly take the row's address.
		switch stack[i-1].(type) {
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
	columns map[int]*types.Selection,
	target func(types.Object) bool,
) [][]Input {
	sig, ok := info.TypeOf(call.Fun).Underlying().(*types.Signature)
	if !ok || sig.Variadic() || sig.Params().Len() != len(call.Args) {
		return nil
	}

	rows := make([][]Input, 0, len(table.Elts))
	for _, elt := range table.Elts {
		lit, ok := ast.Unparen(elt).(*ast.CompositeLit)
		if !ok {
			return nil
		}

		values := slices.Clone(in.Args)

		for i, col := range columns {
			param := sig.Params().At(i).Type()
			// Going through a field can box a typed nil. Only substitute
			// the field initializer when the call copies its exact type.
			if !types.Identical(col.Type(), param) ||
				!types.Identical(info.TypeOf(lit), col.Recv()) {
				continue
			}

			values[i] = cellInput(info, lit, col, target)
		}

		rows = append(rows, values)
	}

	return rows
}

func cellInput(
	info *types.Info,
	lit *ast.CompositeLit,
	col *types.Selection,
	target func(types.Object) bool,
) Input {
	if field := rowValue(lit, col); field != nil {
		return literalInput(info, ast.Unparen(field), col.Type(), target)
	}

	return zeroInput(col.Type())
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

	fn := c.branch.Parent()
	if fn != d.Function && !perIteration(d.Info, c.failure) {
		return nil
	}

	loop := d.enclosingTable(c)
	if loop == nil {
		return nil
	}

	table, row := recordTable(d.Info, loop, d.Limit)
	if table == nil || !readOnlyRow(loop.Body, d.Info, row) {
		return nil
	}

	cols := columnReads(d.Info, loop.Body, fn, row)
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

		_, call := n.(*ast.CallExpr)
		if fn != d.Function && n != fn.Syntax() || fn == d.Function && !call {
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
) map[ssa.Value]*types.Selection {
	positions := make(map[token.Pos]*types.Selection)

	for node := range ast.Preorder(body) {
		if expr, ok := node.(*ast.SelectorExpr); ok {
			if s := tableColumn(info, expr, row); s != nil {
				positions[expr.Sel.Pos()] = s
			}
		}
	}

	cols := make(map[ssa.Value]*types.Selection)

	for _, block := range fn.Blocks {
		for _, ins := range block.Instrs {
			switch op := ins.(type) {
			case *ssa.Field:
				if s := positions[op.Pos()]; s != nil {
					cols[op] = s
				}
			case *ssa.UnOp:
				if a, ok := op.X.(*ssa.FieldAddr); ok && op.Op == token.MUL &&
					positions[a.Pos()] != nil {
					cols[op] = positions[a.Pos()]
				}
			}
		}
	}

	return cols
}

func bindRows(
	info *types.Info,
	table *ast.CompositeLit,
	cols map[ssa.Value]*types.Selection,
	target func(types.Object) bool,
) []map[ssa.Value]fact {
	var rows []map[ssa.Value]fact

	for _, expr := range table.Elts {
		lit, ok := ast.Unparen(expr).(*ast.CompositeLit)
		if !ok {
			return nil
		}

		row := make(map[ssa.Value]fact, len(cols))
		for v, col := range cols {
			if !types.Identical(info.TypeOf(lit), col.Recv()) ||
				!types.Identical(v.Type(), col.Type()) {
				return nil
			}

			row[v] = fact{Input: cellInput(info, lit, col, target)}
		}

		rows = append(rows, row)
	}

	return rows
}
