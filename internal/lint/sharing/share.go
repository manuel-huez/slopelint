package sharing

import (
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

type Match struct {
	Members  []*ast.FuncDecl
	Name     string
	Change   *observe.Implementation
	Repeated int
}

// Windows of one or two expressions rarely pay for a new declaration and
// a call at every site. Bound the work on boilerplate and large functions.
const (
	minBodyLines = 5
	maxNodes     = 512
	maxMembers   = 32
	maxChecks    = 32
)

// Find compares declarations from one package. The index deliberately
// ignores identifier spelling and concrete types. Neither shape nor
// successful compilation alone is grounds to report a replacement.
func Find(p rewrite.Package, decls []*ast.FuncDecl, paramLimit int, reuse rewrite.Reuse) []Match {
	groups, order := candidateGroups(p, decls)

	var results []Match

	checks := maxChecks
	for _, k := range order {
		if len(groups[k]) < 2 || checks == 0 {
			continue
		}

		candidates := describe(p, groups[k])
		for _, group := range candidates {
			if len(group) < 2 || checks == 0 {
				continue
			}

			h := helper{members: group}

			edits := h.changes(p, paramLimit)
			if len(edits) == 0 {
				continue
			}

			checks--

			if m, ok := h.check(p, edits, reuse); ok {
				results = append(results, m)
			}
		}
	}

	return results
}

func candidateGroups(
	p rewrite.Package,
	decls []*ast.FuncDecl,
) (map[string][]*ast.FuncDecl, []string) {
	groups := make(map[string][]*ast.FuncDecl)

	var order []string

	for _, fn := range decls {
		key := shape(p, fn)
		if key == "" {
			continue
		}

		if len(groups[key]) == 0 {
			order = append(order, key)
		}

		if len(groups[key]) < maxMembers {
			groups[key] = append(groups[key], fn)
		}
	}

	return groups, order
}

func (h *helper) check(p rewrite.Package, edits []rewrite.Edit, reuse rewrite.Reuse) (Match, bool) {
	const proof = "The helper and all wrappers type-check. Substituting each caller's types, values and functions reproduces its original operations and bindings."

	proposal := rewrite.Proposal{
		Packages: []rewrite.Package{p},
		Edits:    map[*types.Package][]rewrite.Edit{p.TypesPkg: edits},
		Proof:    proof,
		Validate: h.verify,
	}

	change := proposal.Verify(reuse)
	if !change.Improves() {
		return Match{}, false
	}

	change.Assumptions = append(
		change.Assumptions,
		"Calls must not depend on stack frames or caller identity.",
	)

	m := Match{Name: h.name, Change: change}
	for i, f := range h.members {
		m.Members = append(m.Members, f.fn)
		if i > 0 {
			for line := range strings.Lines(f.body) {
				if strings.TrimSpace(line) != "" {
					m.Repeated++
				}
			}

			m.Repeated -= 2
		}
	}

	return m, true
}

func shape(p rewrite.Package, fn *ast.FuncDecl) string {
	body := fn.Body
	if body == nil || fn.Name.Name == "init" || fn.Name.Name == "_" || rewrite.Directive(fn.Doc) {
		return ""
	}

	file := p.FSet.File(body.Pos())
	if file == nil || file.Line(body.End())-file.Line(body.Pos()) < minBodyLines {
		return ""
	}

	obj, ok := p.TypesInfo.Defs[fn.Name].(*types.Func)
	if !ok || !supported(obj.Signature()) {
		return ""
	}

	return operations(p.TypesInfo, body)
}

func operations(info *types.Info, body *ast.BlockStmt) string {
	var key strings.Builder

	count, statements := 0, 0
	for n := range ast.Preorder(body) {
		count++

		if _, ok := n.(ast.Stmt); ok && n != body {
			statements++
		}

		if count > maxNodes || !movable(info, n) {
			return ""
		}

		key.WriteString(reflect.TypeOf(n).Elem().Name())
		key.WriteByte(0)
	}

	if statements <= 1 {
		return ""
	}

	return key.String()
}

func supported(sig *types.Signature) bool {
	if sig.Variadic() || sig.TypeParams().Len() != 0 || sig.RecvTypeParams().Len() != 0 {
		return false
	}

	for v := range sig.Results().Variables() {
		if v.Name() != "" {
			return false
		}
	}

	return true
}

func movable(info *types.Info, n ast.Node) bool {
	switch x := n.(type) {
	case *ast.DeferStmt, *ast.GoStmt, *ast.LabeledStmt, *ast.TypeSpec, *ast.SelectStmt:
		return false
	case *ast.Ident:
		obj := info.Uses[x]
		if obj == types.Universe.Lookup("recover") {
			return false
		}

		if obj != nil && obj.Pkg() != nil {
			switch obj.Pkg().Path() {
			case "unsafe", "runtime", "runtime/debug":
				return false
			}
		}
	case *ast.CallExpr:
		if x.Ellipsis != token.NoPos {
			return false
		}
	case *ast.SelectorExpr:
		return exactReceiver(info.Selections[x])
	}

	return true
}

// A method value captures the receiver now. Dispatch through a type
// parameter must not delay a dereference, promotion or nil interface panic.
func exactReceiver(s *types.Selection) bool {
	if s == nil || s.Kind() == types.FieldVal {
		return true
	}

	fn := s.Obj().(*types.Func)

	return len(s.Index()) == 1 && !types.IsInterface(s.Recv()) &&
		types.Identical(fn.Signature().Recv().Type(), s.Recv())
}

func describe(p rewrite.Package, funcs []*ast.FuncDecl) [][]*pattern {
	type key struct {
		shape, version, fixed string
		inputs, results       int
	}

	indices := make(map[key]int)

	var groups [][]*pattern

	for _, fn := range funcs {
		file := p.File(fn.Pos())
		if file == nil {
			continue
		}

		b := scope(p, fn)
		b.arguments(p.TypesInfo.Defs[fn.Name].(*types.Func).Signature())

		m := b.describe()
		if m == nil {
			continue
		}

		k := key{
			m.shape,
			p.TypesInfo.FileVersions[file],
			m.fixedBindings(),
			len(m.inputs),
			m.signature.Results().Len(),
		}

		index, known := indices[k]
		if !known {
			index = len(groups)
			indices[k] = index

			groups = append(groups, nil)
		}

		groups[index] = append(groups[index], m)
	}

	return groups
}

// Group fixed bindings before proposing a helper. A parser held in a
// variable or with an incompatible calling convention must not hide a
// group of otherwise compatible direct functions.
func (p *pattern) fixedBindings() string {
	var key strings.Builder
	for _, a := range p.atoms {
		key.WriteString(a.role)
		key.WriteByte(0)

		switch a.role {
		case functionRole:
			if sig := callable(a.typ); sig != nil {
				key.WriteString(
					strconv.Itoa(sig.Params().Len()) + "/" + strconv.Itoa(sig.Results().Len()),
				)
			} else {
				key.WriteString(a.name)
			}
		case typeRole, constantRole, literalRole:
			if a.folded {
				key.WriteString(a.name)
			}
		default:
			key.WriteString(a.name)
		}

		key.WriteByte(0)
	}

	return key.String()
}
