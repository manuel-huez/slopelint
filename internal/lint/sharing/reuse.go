package sharing

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// Only the return of a local is removed from the candidate body.
// All other statements must match, including their order.
type template struct {
	window
	uses    []replacement
	pattern *section
}

func (x *index) templates() (map[fingerprint][]*template, []*template) {
	owners := map[fingerprint][]*template{}

	var ordered []*template

	for _, b := range x.functions {
		if b.Decl.Recv != nil || b.Decl.Name.Name == "init" || b.Decl.Name.Name == "_" {
			continue
		}

		stmts := b.Statements
		if ret, ok := stmts[len(stmts)-1].Node.(*ast.ReturnStmt); ok {
			if len(ret.Results) != 1 {
				continue
			}

			if _, ok = ret.Results[0].(*ast.Ident); !ok {
				continue
			}

			stmts = stmts[:len(stmts)-1]
		}

		if len(stmts) == 0 || len(stmts) > maxStatements {
			continue
		}

		t := &template{block: b, stmts: stmts}
		k, _ := t.fingerprint()
		owners[k] = append(owners[k], t)
		ordered = append(ordered, t)
	}

	return owners, ordered
}

func (x *index) reuseBodies(ordered []*template) []Match {
	var found []Match

	for _, t := range ordered {
		if len(t.uses) == 0 || len(t.uses) > maxMembers {
			continue
		}

		dst := destination{
			pkg:      x.pkgs[t.block.Pkg.Path()],
			name:     t.block.Decl.Name.Name,
			existing: t.block.Decl,
		}

		const proof = "The existing function has the same statements, input bindings and result. Direct forwarding calls preserve the arguments in order."

		m, ok := x.replace(dst, t.uses, proof)
		if ok {
			found = append(found, m)
		}
	}

	return found
}

func (x *index) match(t *template, w window) {
	if w.block.Decl == t.block.Decl || len(t.uses) > maxMembers {
		return
	}

	x.stats.Pairs++
	if t.pattern == nil {
		t.pattern = x.section(t.block, t.stmts)
		if t.pattern == nil {
			return
		}
	}

	owner := t.pattern
	if !owner.returns(t.block) || !owner.available(x.pkgs[w.block.Pkg.Path()]) {
		return
	}

	use := x.section(w.block, w.stmts)
	if use == nil || !slices.Equal(use.pattern.outputs, owner.pattern.outputs) ||
		use.pattern.shape != owner.pattern.shape {
		return
	}

	if !slices.EqualFunc(use.pattern.atoms, owner.pattern.atoms, x.sameOperation) {
		return
	}

	if !use.bind(owner) {
		return
	}

	t.uses = append(t.uses, use.replacement)
}

func (s *section) returns(b *Block) bool {
	sig := s.pattern.signature
	if s.writes || sig.Variadic() || sig.Params().Len() != len(s.pattern.inputs) ||
		sig.Results().Len() != len(s.outputs) {
		return false
	}

	if len(s.outputs) == 0 {
		return true
	}

	ret, ok := b.Statements[len(b.Statements)-1].Node.(*ast.ReturnStmt)
	if !ok || len(s.outputs) != 1 {
		return false
	}

	out := sig.Results().At(0)

	return out.Name() == "" && types.Identical(out.Type(), s.outputs[0].Type()) &&
		s.pkg.TypesInfo.Uses[ret.Results[0].(*ast.Ident)] == s.outputs[0]
}

func (s *section) available(p *rewrite.Package) bool {
	return p == s.pkg || p.Imports(s.pkg.TypesPkg.Path())
}

func (s *section) bind(owner *section) bool {
	sig := owner.pattern.signature
	if s.writes || len(s.pattern.inputs) != len(owner.pattern.inputs) ||
		len(s.outputs) > 0 && !sameType(s.outputs[0].Type(), owner.outputs[0].Type()) {
		return false
	}

	if len(s.outputs) > 0 {
		s.result = s.outputs[0].Type()
	}

	for v := range sig.Params().Variables() {
		i := slices.Index(owner.pattern.inputs, v)
		if i < 0 {
			return false
		}

		actual := s.pattern.inputs[i]
		if sig.TypeParams().Len() == 0 && !sameType(v.Type(), actual.Type()) {
			return false
		}

		s.arguments = append(s.arguments, actual.Name())
	}

	return true
}

// Independent Go package loads do not share named type objects.
func sameType(a, b types.Type) bool {
	return types.Identical(a, b) || types.TypeString(a, nil) == types.TypeString(b, nil)
}

func (x *index) sameOperation(a, b atom) bool {
	if a.binding == b.binding {
		return true
	}

	if a.role != functionRole || b.role != functionRole || !a.called || !b.called ||
		!types.Identical(a.typ, b.typ) {
		return false
	}

	return x.delegate(a) == b.name || x.delegate(b) == a.name
}

func (x *index) delegate(a atom) string {
	if name, ok := x.delegates[a.name]; ok {
		return name
	}

	fn := a.obj.(*types.Func)
	path := fn.Pkg().Path()

	p := x.source(path)

	var name string

	if p != nil {
		if decl := function(*p, fn.Name()); decl != nil {
			if target := x.Forward(p.TypesInfo, decl); target != nil {
				name = packageBinding(target).name
			}
		}
	}

	x.delegates[a.name] = name

	return name
}

func (x *index) source(path string) *rewrite.Package {
	if p := x.pkgs[path]; p != nil {
		return p
	}

	p, loaded := x.dependencies[path]
	if !loaded && x.Dependency != nil {
		p = x.Dependency(path)
		x.dependencies[path] = p
	}

	return p
}

// Look up the declaration in the package that owns the source. Imported
// objects can have different file sets and position numbers.
func function(p rewrite.Package, name string) *ast.FuncDecl {
	obj, ok := p.TypesPkg.Scope().Lookup(name).(*types.Func)
	if !ok || p.Excluded[obj] {
		return nil
	}

	file := p.File(obj.Pos())
	if file == nil || ast.IsGenerated(file) {
		return nil
	}

	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if ok && fn.Name.Pos() == obj.Pos() && !rewrite.Directive(fn.Doc) {
			return fn
		}
	}

	return nil
}
