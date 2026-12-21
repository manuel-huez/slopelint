package sharing

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

type Match struct {
	Members  []Site
	Action   string
	priority int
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

func (h *helper) check(p rewrite.Package, edits []rewrite.Edit) (Match, bool) {
	const proof = "The helper and all callers type-check. Substituting each caller's types, values and functions reproduces its original operations and bindings."

	proposal := rewrite.Proposal{
		Packages: []rewrite.Package{p},
		Edits:    map[*types.Package][]rewrite.Edit{p.TypesPkg: edits},
		Proof:    proof,
		Validate: h.verify,
	}

	change := proposal.Verify(h.search.Reuse)
	if change == nil {
		return Match{}, false
	}

	change.Assumptions = append(
		change.Assumptions,
		"Calls must not depend on stack frames or caller identity.",
	)

	m := Match{
		priority: extraction,
		Action:   "Share the repeated operations with",
		Name:     h.name,
		Change:   change,
	}
	for i, f := range h.members {
		m.Members = append(m.Members, f.site)
		if i > 0 || f.site.Start.IsValid() {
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

func eligible(p rewrite.Package, fn *ast.FuncDecl) bool {
	body := fn.Body
	if fn.Name.Name == "init" || fn.Name.Name == "_" || rewrite.Directive(fn.Doc) {
		return false
	}

	file := p.FSet.File(body.Pos())
	if file == nil || file.Line(body.End())-file.Line(body.Pos()) < minBodyLines {
		return false
	}

	if !supported(p.TypesInfo.Defs[fn.Name].(*types.Func).Signature()) {
		return false
	}

	count, statements := 0, 0
	for n := range ast.Preorder(body) {
		count++

		if _, ok := n.(ast.Stmt); ok && n != body {
			statements++
		}

		if count > maxNodes || !movable(p.TypesInfo, n) {
			return false
		}
	}

	return statements > 1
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

func groupPatterns(p rewrite.Package, patterns []*pattern) [][]*pattern {
	type key struct {
		shape, version, fixed string
		inputs, results       int
		outputs               string
	}

	indices := make(map[key]int)

	var groups [][]*pattern

	for _, m := range patterns {
		k := key{
			m.shape,
			p.TypesInfo.FileVersions[p.File(m.fn.Pos())],
			m.fixedBindings(),
			len(m.inputs),
			m.signature.Results().Len(),
			m.outputKey(),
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

func (p *pattern) outputKey() string {
	var key strings.Builder
	for _, out := range p.outputs {
		key.WriteString(out.role + out.name + "/")
	}

	return key.String()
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
