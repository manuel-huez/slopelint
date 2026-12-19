package observe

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

// Cobra's Find selects the first non-flag argument. A value flag
// consumes the next argument even when its value is unknown.
func (cmd *command) flagSet(d *dispatch, set *ssa.Call) bool {
	if cmd.flags == nil {
		cmd.flags = make(map[string]bool)
	}

	for _, ref := range *set.Referrers() {
		call, ok := ref.(*ssa.Call)
		if !ok || len(call.Call.Args) < 3 {
			return false
		}

		args := d.written(call)

		name := stringAt(args, len(args)-len(call.Call.Args)+receiverAndArgument)
		if _, duplicate := cmd.flags[name]; duplicate || name == "" {
			return false
		}

		switch strings.TrimSuffix(method(set, call, "github.com/spf13/pflag"), "P") {
		case "BoolVar":
			cmd.flags[name] = false
		case "StringVar", "DurationVar", "IntVar", "Int64Var":
			cmd.flags[name] = true
		default:
			return false
		}
	}

	return true
}

func (cmd *command) execution(d *dispatch, root *ssa.Call) bool {
	var (
		set, run  *ssa.Call
		forwarded bool
	)

	for _, ref := range *root.Referrers() {
		call, ok := ref.(*ssa.Call)
		if !ok {
			return false
		}

		switch method(root, call, cobraPath) {
		case "SetArgs":
			if set != nil {
				return false
			}

			set = call
		case "Execute", "ExecuteContext":
			if run != nil {
				return false
			}

			run = call
		case "SetOut", "SetErr", "SetIn", "SetContext", "OutOrStdout", "ErrOrStderr":
		default:
			forwarded = true

			if !d.forward(root, call) {
				return false
			}
		}
	}

	// A test may only borrow the root for output.
	if forwarded {
		return run == nil
	}

	return cmd.selectedBy(d, root, set, run)
}

func (cmd *command) selectedBy(d *dispatch, root, set, run *ssa.Call) bool {
	if run == nil {
		return true
	}
	// Require a fresh instance at each execution.
	if root.Block() != run.Block() {
		return false
	}

	if set == nil || len(set.Call.Args) != receiverAndArgument || !instructionBefore(set, run) {
		return false
	}

	return cmd.arguments(d, set.Call.Args[1], set)
}

func (cmd *command) arguments(d *dispatch, args ssa.Value, set *ssa.Call) bool {
	param, ok := args.(*ssa.Parameter)
	if !ok {
		return cmd.selectChild(d, args, set)
	}

	if singleReference(param) != set {
		return false
	}

	fn := param.Parent()

	obj, _ := fn.Object().(*types.Func)
	if obj == nil {
		return false
	}

	body, calls := d.index(obj)
	if body != fn || len(calls) == 0 {
		return false
	}

	slot := slices.Index(fn.Params, param)
	if slot < 0 {
		return false
	}

	for _, call := range calls {
		if len(call.Call.Args) != len(fn.Params) ||
			!cmd.selectChild(d, call.Call.Args[slot], call) {
			return false
		}
	}

	return true
}

func (d *dispatch) argumentPrefix(args ssa.Value, user *ssa.Call) []ast.Expr {
	// An appended tail cannot change the already selected command.
	if x, ok := args.(*ssa.Call); ok && singleReference(x) == user {
		if builtin, ok := x.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "append" {
			args, user = x.Call.Args[0], x
		}
	}

	n := len(arrayValues(args, user))
	if n == 0 {
		return nil
	}

	view := args.(*ssa.Slice)
	if view.Pos().IsValid() {
		words := d.written(view)
		if len(words) == n && !slices.ContainsFunc(words, func(e ast.Expr) bool {
			_, keyed := e.(*ast.KeyValueExpr)
			return keyed
		}) {
			return words
		}

		return nil
	}

	words := d.written(user)
	if len(words) < n {
		return nil
	}

	return words[len(words)-n:]
}

func (cmd *command) selectChild(d *dispatch, args ssa.Value, user *ssa.Call) bool {
	words := d.argumentPrefix(args, user)
	for i := 0; i < len(words); i++ {
		word := stringAt(words, i)
		if word == "" {
			return false
		}

		if !strings.HasPrefix(word, "-") {
			cmd.selected = append(cmd.selected, word)
			return true
		}

		name, long := strings.CutPrefix(word, "--")
		if !long || name == "" {
			return false
		}

		if !strings.Contains(name, "=") {
			takesValue, known := cmd.flags[name]
			if !known {
				return false
			}

			if takesValue {
				i++
			}
		}
	}

	return false
}

// Both AddCommand and variadic test helpers receive freshly built arrays.
// Reject reslicing, edits and aliases, including edits after SetArgs.
func singleUseSlice(v ssa.Value, user *ssa.Call) *ssa.Slice {
	view, ok := v.(*ssa.Slice)
	if !ok || view.Low != nil || view.High != nil || view.Max != nil ||
		singleReference(view) != user {
		return nil
	}

	return view
}

func arrayValues(v ssa.Value, user *ssa.Call) []ssa.Value {
	view := singleUseSlice(v, user)
	if view == nil {
		return nil
	}

	array, ok := view.X.(*ssa.Alloc)
	if !ok {
		return nil
	}

	t, ok := array.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Array)
	if !ok || t.Len() > commandLimit || t.Len() != int64(len(*array.Referrers())-1) {
		return nil
	}

	values := make([]ssa.Value, t.Len())

	for _, ref := range *array.Referrers() {
		if ref == view {
			continue
		}

		i, value := arrayElement(ref, view)
		if i < 0 || i >= t.Len() || values[i] != nil {
			return nil
		}

		values[i] = value
	}

	return values
}

func arrayElement(ref ssa.Instruction, view *ssa.Slice) (int64, ssa.Value) {
	addr, ok := ref.(*ssa.IndexAddr)
	if !ok {
		return -1, nil
	}

	k, ok := addr.Index.(*ssa.Const)
	if !ok {
		return -1, nil
	}

	i, ok := constant.Int64Val(k.Value)
	if !ok {
		return -1, nil
	}

	store, ok := singleReference(addr).(*ssa.Store)
	if !ok || store.Addr != addr || !instructionBefore(store, view) {
		return -1, nil
	}

	return i, store.Val
}

// SSA folds platform constants such as runtime.GOOS into strings. Use
// only literal syntax at the exact field, argument or element being read.
func (d *dispatch) written(ins ssa.Instruction) []ast.Expr {
	fn := ins.Parent()
	if d.syntax[fn] == nil {
		values := make(map[token.Pos][]ast.Expr)

		d.syntax[fn] = values
		if fn.Syntax() == nil {
			return nil
		}

		for n := range ast.Preorder(fn.Syntax()) {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				values[x.Colon] = []ast.Expr{x.Value}
			case *ast.CallExpr:
				values[x.Lparen] = x.Args
			case *ast.CompositeLit:
				values[x.Lbrace] = x.Elts
			}
		}
	}

	return d.syntax[fn][ins.Pos()]
}

func stringAt(exprs []ast.Expr, i int) string {
	if i < 0 || i >= len(exprs) {
		return ""
	}

	lit, ok := ast.Unparen(exprs[i]).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}

	s, _ := strconv.Unquote(lit.Value)

	return s
}
