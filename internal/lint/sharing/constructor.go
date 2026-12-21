package sharing

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

// A projection binds one local value to several fields of a named
// result. The order and identity of the reads are part of the key.
type projection struct {
	replacement
	owner          *rewrite.Package
	result, source *types.Named
	root           string
	copyLocal      bool
	reads          []string
	args           map[string]string
}

const minFields = 2

type fieldReads map[string]bool

func (x *index) constructors() []Match {
	pure := make(fieldReads)

	for _, b := range x.functions {
		p := x.pkgs[b.Pkg.Path()]
		if method := getter(p.TypesInfo, b.Decl); method != nil {
			pure[method.FullName()] = true
		}
	}

	groups := make(map[string]int)

	var families [][]projection

	for _, b := range x.functions {
		p := x.pkgs[b.Pkg.Path()]
		for n := range ast.Preorder(b.Decl.Body) {
			v := literal(n, p.TypesInfo)
			if v == nil {
				continue
			}

			item := x.project(b, v, pure)
			if item == nil {
				continue
			}

			k := item.source.String() + " " + item.result.String() + " " + strings.Join(
				item.reads,
				";",
			)

			i, ok := groups[k]
			if !ok {
				i = len(families)
				groups[k] = i

				families = append(families, nil)
			}

			families[i] = append(families[i], *item)
		}
	}

	var matches []Match

	for _, g := range families {
		if len(g) < minCopies {
			continue
		}

		x.stats.Pairs += len(g) - 1
		if m, ok := x.constructor(g); ok {
			matches = append(matches, m)
		}
	}

	return matches
}

// Read the method body. A matching name or return type is insufficient.
func getter(info *types.Info, fn *ast.FuncDecl) *types.Func {
	if fn.Recv == nil || len(fn.Body.List) != 1 || rewrite.Directive(fn.Doc) {
		return nil
	}

	sel, ok := returned(fn.Body.List[0]).(*ast.SelectorExpr)
	if !ok {
		return nil
	}

	id, ok := sel.X.(*ast.Ident)
	f := info.Defs[fn.Name].(*types.Func)

	sig := f.Signature()
	if !ok || sig.Params().Len() != 0 || record(sig.Recv().Type()) == nil ||
		info.Uses[id] != sig.Recv() {
		return nil
	}

	field := info.Selections[sel]
	if field == nil || field.Kind() != types.FieldVal || len(field.Index()) != 1 {
		return nil
	}

	return f
}

func returned(n ast.Stmt) ast.Expr {
	if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
		return ret.Results[0]
	}

	return nil
}

// Restrict the evaluation context too. A new call inside a larger
// expression can impose an evaluation order on previously unordered reads.
func literal(n ast.Node, info *types.Info) *ast.CompositeLit {
	var e ast.Expr

	switch s := n.(type) {
	case *ast.AssignStmt:
		if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
			return nil
		}

		switch lhs := s.Lhs[0].(type) {
		case *ast.Ident:
			e = s.Rhs[0]
		case *ast.IndexExpr:
			empty, ok := s.Rhs[0].(*ast.CompositeLit)
			if !ok || len(empty.Elts) != 0 || !local(info, lhs.X) {
				return nil
			}

			e = lhs.Index
		}
	case *ast.ReturnStmt:
		e = returned(s)
	case *ast.ValueSpec:
		if len(s.Values) == 1 {
			e = s.Values[0]
		}
	}

	v, _ := e.(*ast.CompositeLit)

	return v
}

func local(info *types.Info, v ast.Expr) bool {
	for {
		switch n := v.(type) {
		case *ast.Ident:
			obj, ok := info.Uses[n].(*types.Var)
			return ok && obj.Kind() != types.PackageVar
		case *ast.SelectorExpr:
			s := info.Selections[n]
			if s == nil || s.Kind() != types.FieldVal || len(s.Index()) != 1 {
				return false
			}

			v = n.X
		default:
			return false
		}
	}
}

func spelling(p *rewrite.Package, v ast.Expr) string {
	var buf bytes.Buffer
	if format.Node(&buf, p.FSet, v) != nil {
		return ""
	}

	return buf.String()
}

func record(t types.Type) *types.Named {
	v, ok := types.Unalias(t).(*types.Named)
	if !ok || v.TypeArgs().Len() != 0 || v.Obj().Pkg() == nil ||
		v.Obj().Parent() != v.Obj().Pkg().Scope() {
		return nil
	}

	if _, ok := v.Underlying().(*types.Struct); !ok {
		return nil
	}

	return v
}

func (x *index) project(b *Block, v *ast.CompositeLit, pure fieldReads) *projection {
	if v.Type == nil || len(v.Elts) < minFields {
		return nil
	}

	p := x.pkgs[b.Pkg.Path()]

	result := record(p.TypesInfo.TypeOf(v))
	if result == nil {
		return nil
	}

	q := &projection{
		owner:  x.pkgs[result.Obj().Pkg().Path()],
		result: result,
		args:   make(map[string]string),
	}
	q.pkg = p

	q.Site = Site{Decl: b.Decl, Start: v.Pos(), End: v.End()}
	if q.owner == nil || q.commented() {
		return nil
	}

	for _, elt := range v.Elts {
		pair, ok := elt.(*ast.KeyValueExpr)
		if !ok || !q.field(pair, pure) {
			return nil
		}
	}

	if len(q.reads) < minFields {
		return nil
	}

	// Passing a whole value to an existing constructor must not read
	// unrelated fields through an alias.
	scope := p.TypesPkg.Scope().Innermost(v.Pos())
	_, obj := scope.LookupParent(q.root, v.Pos())
	_, escaped := b.Escaped[obj]
	q.copyLocal = obj != nil && !escaped

	return q
}

func (v replacement) commented() bool {
	file := v.pkg.File(v.Start)

	return slices.ContainsFunc(
		file.Comments,
		func(c *ast.CommentGroup) bool { return c.Pos() < v.End && c.End() > v.Start },
	)
}

func (q *projection) field(pair *ast.KeyValueExpr, pure fieldReads) bool {
	id, ok := pair.Key.(*ast.Ident)
	if !ok {
		return false
	}

	info, e := q.pkg.TypesInfo, pair.Value

	_, bound := e.(*ast.Ident)
	if info.Types[e].Value != nil || bound && local(info, e) {
		q.args[id.Name] = spelling(q.pkg, e)
		return q.args[id.Name] != ""
	}

	return q.projectField(id.Name, e, pure)
}

func (q *projection) projectField(name string, e ast.Expr, pure fieldReads) bool {
	info := q.pkg.TypesInfo

	var path string

	for {
		sel, step := pure.read(info, e)
		if sel == nil {
			return false
		}

		e = sel.X
		path = step + path

		typ := record(info.TypeOf(e))
		if typ == nil || typ.Obj().Pkg().Path() != q.owner.TypesPkg.Path() || !local(info, e) {
			continue
		}

		root := spelling(q.pkg, e)
		if root == "" || q.root != "" && q.root != root {
			return false
		}

		q.root, q.source = root, typ
		q.reads = append(q.reads, name+": value"+path+",")

		return true
	}
}

func (pure fieldReads) read(info *types.Info, e ast.Expr) (*ast.SelectorExpr, string) {
	call, called := e.(*ast.CallExpr)
	if called {
		if len(call.Args) != 0 {
			return nil, ""
		}

		e = call.Fun
	}

	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return nil, ""
	}

	s := info.Selections[sel]
	if s == nil || len(s.Index()) != 1 || record(s.Recv()) == nil {
		return nil, ""
	}

	if !called && s.Kind() == types.FieldVal {
		return sel, "." + sel.Sel.Name
	}

	if called && s.Kind() == types.MethodVal &&
		pure[s.Obj().(*types.Func).FullName()] {
		return sel, "." + sel.Sel.Name + "()"
	}

	return nil, ""
}

func argumentsFor(g []projection, f *types.Var, uses []replacement) bool {
	zero, ok := scalarZero(f.Type())
	if !ok {
		return false
	}

	for i, v := range g {
		arg := v.args[f.Name()]
		if arg == "" {
			if zero == "false" &&
				!rewrite.Visible(v.pkg.TypesPkg, v.Start, zero, types.Universe.Lookup(zero)) {
				return false
			}

			arg = zero
		}

		uses[i].arguments = append(uses[i].arguments, arg)
	}

	return true
}

func (x *index) constructor(g []projection) (Match, bool) {
	q := g[0]

	typ := q.owner.TypesPkg.Scope().Lookup(q.result.Obj().Name())
	if typ == nil || q.owner.Excluded[typ] || len(g) > maxMembers {
		return Match{}, false
	}

	params := []string{"value *" + q.source.Obj().Name()}

	uses := make([]replacement, len(g))
	for i, v := range g {
		uses[i] = v.replacement
		uses[i].result = v.result
		uses[i].arguments = []string{v.root}
	}

	fields := slices.Clone(q.reads)
	for f := range q.result.Underlying().(*types.Struct).Fields() {
		if !slices.ContainsFunc(g, func(v projection) bool { return v.args[f.Name()] != "" }) {
			continue
		}

		if len(params) >= x.ParamLimit || !argumentsFor(g, f, uses) {
			return Match{}, false
		}

		name := "field" + f.Name()
		params = append(
			params,
			name+" "+types.TypeString(f.Type(), types.RelativeTo(q.result.Obj().Pkg())),
		)
		fields = append(fields, f.Name()+": "+name+",")
	}

	dst := destination{pkg: q.owner, file: q.owner.File(typ.Pos()), name: "new" + typ.Name()}
	dst.declaration = "(" + strings.Join(
		params,
		", ",
	) + ") " + typ.Name() + " {\nreturn " + typ.Name() + "{\n" + strings.Join(
		fields,
		"\n",
	) + "\n}\n}"

	return x.placeConstructor(g, uses, dst)
}

// A fixed-value constructor can appear before the parameterized one.
// Check all candidates before deciding that none can serve this family.
func (x *index) placeConstructor(
	g []projection,
	uses []replacement,
	dst destination,
) (Match, bool) {
	const proof = "The same named fields read the same local value through direct fields or single-field getters. Only bound scalars, constants and omitted zero values differ."

	existing := false

	for i, v := range g {
		if !v.directConstructor() {
			continue
		}

		existing = true

		if !v.bindConstructor(g, uses, i) {
			continue
		}

		fn := v.Decl
		owner := destination{pkg: v.owner, existing: fn, name: fn.Name.Name}

		return x.replace(owner, slices.Delete(uses, i, i+1), proof)
	}

	if existing {
		return Match{}, false
	}

	// Avoid copying unrelated fields when introducing a helper.
	for i := range uses {
		uses[i].arguments[0] = "&" + g[i].root
	}

	return x.replace(dst, uses, proof)
}

func (q projection) directConstructor() bool {
	body := q.Decl.Body.List
	if q.pkg != q.owner || q.Decl.Recv != nil || len(body) != 1 {
		return false
	}

	e := returned(body[0])

	return e != nil && e.Pos() == q.Start
}

// Use the constructor's own argument order. Each parameter must supply
// exactly one role in the literal, including the record being read.
func (q projection) bindConstructor(g []projection, uses []replacement, owner int) bool {
	fn := q.Decl
	sig := q.pkg.TypesInfo.Defs[fn.Name].(*types.Func).Signature()

	roles := uses[owner].arguments
	if rewrite.Directive(fn.Doc) || !supported(sig) ||
		len(q.args)+1 != len(roles) ||
		slices.ContainsFunc(g, func(v projection) bool { return !v.copyLocal }) {
		return false
	}

	for f := range q.source.Underlying().(*types.Struct).Fields() {
		if !canPass(f.Type()) {
			return false
		}
	}

	order := parameterOrder(sig, roles)
	if order == nil {
		return false
	}

	for i := range uses {
		args := make([]string, len(order))
		for j, pos := range order {
			args[j] = uses[i].arguments[pos]
		}

		uses[i].arguments = args
	}

	return true
}

func parameterOrder(sig *types.Signature, roles []string) []int {
	if sig.Params().Len() != len(roles) {
		return nil
	}

	byName := make(map[string]int, len(roles))
	for i, name := range roles {
		byName[name] = i
	}

	order := make([]int, len(roles))
	for i := range order {
		pos, ok := byName[sig.Params().At(i).Name()]
		if !ok {
			return nil
		}

		order[i] = pos
	}

	return order
}

func scalarZero(t types.Type) (string, bool) {
	a, ok := t.Underlying().(*types.Basic)
	if !ok {
		return "", false
	}

	switch {
	case a.Info()&types.IsString != 0:
		return `""`, true
	case a.Info()&types.IsBoolean != 0:
		return "false", true
	case a.Info()&types.IsNumeric != 0:
		return "0", true
	}

	return "", false
}
