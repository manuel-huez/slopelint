package observe

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

const cobraPath = "github.com/spf13/cobra"

const receiverAndArgument = 2

// Bound literal sizes and transitive command uses independently of the size of the repo.
const commandLimit = 128

// TestCalls resolves a declaration and the complete set of direct calls
// from tests. An empty set cannot justify excluding any callbacks.
type TestCalls func(*types.Func) (*ssa.Function, []*ssa.Call)

// UnselectedHandlers separates constructing a Cobra command from invoking
// its Run or RunE closure. Only handle a fresh root with explicit, immutable
// test arguments and fresh children registered nowhere else.
func (index TestCalls) UnselectedHandlers(obj *types.Func) []*ssa.Function {
	results := obj.Signature().Results()
	if results.Len() != 1 || !commandPointer(results.At(0).Type()) {
		return nil
	}

	root, calls := index(obj)
	if len(calls) == 0 {
		return nil
	}

	d := dispatch{
		index: index, root: root,
		seen:   make(map[ssa.Value]bool),
		budget: commandLimit,
		syntax: make(map[*ssa.Function]map[token.Pos][]ast.Expr),
	}

	cmd := d.inspect(root)
	if cmd == nil || len(cmd.children) == 0 {
		return nil
	}

	for _, site := range calls {
		if !cmd.execution(&d, site) {
			return nil
		}
	}

	return d.unselected(cmd)
}

// A handler can only re-enter dispatch once it has been selected.
// Check every possible first handler before removing any callback edge.
func (d *dispatch) unselected(cmd *command) []*ssa.Function {
	var inactive []*ssa.Function

	for _, child := range cmd.children {
		if handler := cmd.unselected(d.index, child); handler != nil {
			inactive = append(inactive, handler)
		}
	}

	// Output-only tests cannot select an alias or start a second dispatch.
	if len(cmd.selected) == 0 {
		if cmd.run != nil {
			inactive = append(inactive, cmd.run)
		}

		return inactive
	}

	for _, run := range d.handlers {
		if !slices.Contains(inactive, run) && !d.callback(run) {
			return nil
		}
	}

	return inactive
}

func commandPointer(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}

	n, ok := types.Unalias(p.Elem()).(*types.Named)

	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == cobraPath &&
		n.Obj().Name() == "Command"
}

type command struct {
	name     string
	run      *ssa.Function
	children []registration
	aliases  bool
	flags    map[string]bool
	selected []string
}

type registration struct {
	site  *ssa.Call
	child *command
}

func (cmd command) unselected(index TestCalls, reg registration) *ssa.Function {
	leaf := reg.child
	if leaf.run == nil || len(cmd.selected) != 0 && (leaf.aliases || leaf.name == "") {
		return nil
	}

	_, sites := index(staticFunc(reg.site))
	if len(sites) != 1 || sites[0] != reg.site {
		return nil
	}

	for _, name := range cmd.selected {
		// Allow the library's optional prefix and case-insensitive modes.
		if strings.HasPrefix(leaf.name, name) || strings.EqualFold(leaf.name, name) {
			return nil
		}
	}

	return leaf.run
}

func singleReturn(fn *ssa.Function) ssa.Value {
	if fn == nil || len(fn.Blocks) != 1 {
		return nil
	}

	ins := fn.Blocks[0].Instrs

	exit, ok := ins[len(ins)-1].(*ssa.Return)
	if !ok || len(exit.Results) != 1 {
		return nil
	}

	return exit.Results[0]
}

func (d *dispatch) inspect(fn *ssa.Function) *command {
	addr, ok := singleReturn(fn).(*ssa.Alloc)
	if !ok || !commandPointer(addr.Type()) || d.budget <= 0 {
		return nil
	}

	d.budget--
	cmd := new(command)

	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.Return:
		case *ssa.FieldAddr:
			if !cmd.field(d, x) {
				return nil
			}
		case *ssa.Call:
			if !cmd.setup(d, addr, x) {
				return nil
			}
		default:
			return nil
		}
	}

	return cmd
}

func (cmd *command) field(d *dispatch, addr *ssa.FieldAddr) bool {
	store, ok := singleReference(addr).(*ssa.Store)
	if !ok || store.Addr != addr {
		return false
	}

	switch fieldType(addr.X.Type()).Field(addr.Field).Name() {
	case "Use":
		if cmd.name != "" {
			return false
		}

		cmd.name, _, _ = strings.Cut(stringAt(d.written(addr), 0), " ")

		return cmd.name != ""
	case "Aliases":
		cmd.aliases = true
	case "TraverseChildren":
		return false
	case "Run", "RunE":
		if cmd.run != nil {
			return false
		}

		cmd.run = ownHandler(store)
		if cmd.run != nil {
			d.handlers = append(d.handlers, cmd.run)
			return true
		}
	}

	return d.callback(store.Val)
}

func ownHandler(store *ssa.Store) *ssa.Function {
	if _, converted := store.Val.(*ssa.ChangeType); converted {
		return nil
	}

	fn := literalFunction(store.Val)
	if fn == nil || fn.Parent() == nil || fn.Parent() != store.Parent() ||
		singleReference(store.Val) != store {
		return nil
	}

	if _, ok := fn.Syntax().(*ast.FuncLit); !ok {
		return nil
	}

	return fn
}

func (cmd *command) setup(d *dispatch, addr *ssa.Alloc, call *ssa.Call) bool {
	root := addr.Parent() == d.root
	switch method(addr, call, cobraPath) {
	case "AddCommand":
		return cmd.register(d, call)
	case "PersistentFlags", "Flags":
		return !root || cmd.flagSet(d, call)
	case "SetHelpFunc":
		return len(call.Call.Args) == receiverAndArgument && d.callback(call.Call.Args[1])
	case "InitDefaultCompletionCmd", "MarkFlagsMutuallyExclusive", "MarkFlagsRequiredTogether":
		return true
	}

	return !root && d.forward(addr, call)
}

func (cmd *command) register(d *dispatch, call *ssa.Call) bool {
	if len(call.Call.Args) != receiverAndArgument {
		return false
	}

	list := arrayValues(call.Call.Args[1], call)
	for _, v := range list {
		site, ok := v.(*ssa.Call)
		if !ok || singleReference(site) == nil {
			return false
		}

		fn := d.callee(site)

		child := d.inspect(fn)
		if child == nil {
			return false
		}

		cmd.children = append(cmd.children, registration{site, child})
	}

	return len(list) > 0
}

func method(receiver ssa.Value, call *ssa.Call, pkg string) string {
	fn := staticFunc(call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != pkg || fn.Signature().Recv() == nil ||
		call.Call.Args[0] != receiver {
		return ""
	}

	return fn.Name()
}

func singleReference(v ssa.Value) ssa.Instruction {
	if refs := v.Referrers(); refs != nil && len(*refs) == 1 {
		return (*refs)[0]
	}

	return nil
}
