package smells

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
)

// detachedContextCheck reports new root contexts, from context.Background or
// context.TODO, where a caller's context is already available. Work under such
// a context ignores the caller's cancellation and deadline. It checks only the
// function itself and its direct callers in the package, so Cobra commands
// that read cmd.Context() stay quiet.
type detachedContextCheck struct {
	ruleEnv
}

type detachedRoot struct {
	pos  token.Pos
	call string
}

type detachedContextScan struct {
	detachedContextCheck

	orphanRoots    map[*types.Func][]detachedRoot
	contextCallers map[*types.Func]string
}

func (c detachedContextCheck) check() {
	scan := detachedContextScan{
		detachedContextCheck: c,
		orphanRoots:          make(map[*types.Func][]detachedRoot),
		contextCallers:       make(map[*types.Func]string),
	}

	c.forEachHandwrittenProductionFunc(func(fn *ast.FuncDecl) {
		if fn.Body == nil || fn.Recv == nil && (fn.Name.Name == "main" || fn.Name.Name == "init") {
			return
		}

		ast.PreorderStack(fn.Body, []ast.Node{fn}, func(node ast.Node, stack []ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				scan.visitCall(fn, call, c.contextSource(stack))
			}

			return true
		})
	})

	scan.reportOrphanRoots()
}

func (s detachedContextScan) visitCall(fn *ast.FuncDecl, call *ast.CallExpr, source string) {
	if root, ok := s.rootContextCall(call); ok {
		obj, _ := funcDeclObject(s.pkg.TypesInfo, fn)

		switch {
		case source != "":
			s.report(call.Pos(), "detached_context", fmt.Sprintf(
				"%q calls %s but already has a context (%s); derive from it",
				fn.Name.Name, root, source,
			))
		case obj != nil && !obj.Exported():
			root := detachedRoot{pos: call.Pos(), call: root}
			s.orphanRoots[obj] = append(s.orphanRoots[obj], root)
		}

		return
	}

	if source == "" {
		return
	}

	callee, _, ok := calledFunc(s.pkg.TypesInfo, call)
	if !ok || callee.Pkg() != s.pkg.TypesPkg {
		return
	}

	if _, seen := s.contextCallers[callee.Origin()]; !seen {
		s.contextCallers[callee.Origin()] = fn.Name.Name
	}
}

func (s detachedContextScan) reportOrphanRoots() {
	callees := slices.SortedFunc(maps.Keys(s.orphanRoots), func(a, b *types.Func) int {
		return cmp.Compare(a.Pos(), b.Pos())
	})

	for _, callee := range callees {
		caller, ok := s.contextCallers[callee]
		if !ok {
			continue
		}

		for _, root := range s.orphanRoots[callee] {
			s.report(root.pos, "detached_context", fmt.Sprintf(
				"%q calls %s but its caller %q has a context; take it as a parameter",
				callee.Name(), root.call, caller,
			))
		}
	}
}

// contextSource names the context that the innermost enclosing functions
// receive: a context.Context parameter, or a *cobra.Command or *http.Request
// that carries one. Function literals see the parameters of their enclosing
// functions too.
func (c detachedContextCheck) contextSource(stack []ast.Node) string {
	for _, node := range slices.Backward(stack) {
		var params *ast.FieldList

		switch node := node.(type) {
		case *ast.FuncDecl:
			params = node.Type.Params
		case *ast.FuncLit:
			params = node.Type.Params
		default:
			continue
		}

		if source := c.paramContextSource(params); source != "" {
			return source
		}
	}

	return ""
}

func (c detachedContextCheck) paramContextSource(params *ast.FieldList) string {
	if params == nil {
		return ""
	}

	for _, field := range params.List {
		typ := c.pkg.TypesInfo.TypeOf(field.Type)

		for _, name := range field.Names {
			if name.Name == "_" {
				continue
			}

			switch {
			case namedTypeIs(typ, "context", "Context"):
				return name.Name
			case pointerToNamedTypeIs(typ, "github.com/spf13/cobra", "Command"),
				pointerToNamedTypeIs(typ, "net/http", "Request"):
				return name.Name + ".Context()"
			}
		}
	}

	return ""
}

func (c detachedContextCheck) rootContextCall(call *ast.CallExpr) (string, bool) {
	callee, _, ok := calledFunc(c.pkg.TypesInfo, call)
	if !ok || callee.Pkg() == nil || callee.Pkg().Path() != "context" {
		return "", false
	}

	switch callee.Name() {
	case "Background", "TODO":
		return "context." + callee.Name() + "()", true
	default:
		return "", false
	}
}

func namedTypeIs(typ types.Type, pkgPath string, name string) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return false
	}

	obj := named.Obj()

	return obj.Pkg() != nil && obj.Pkg().Path() == pkgPath && obj.Name() == name
}

func pointerToNamedTypeIs(typ types.Type, pkgPath string, name string) bool {
	ptr, ok := types.Unalias(typ).(*types.Pointer)

	return ok && namedTypeIs(ptr.Elem(), pkgPath, name)
}
