// Package sharing derives common Go helpers from typed implementations.
// Source similarity only nominates candidates. Every reported edit must
// type-check and expand back to the original operations at every site.
package sharing

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/printer"
	"go/scanner"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

const (
	inputRole    = "input"
	literalRole  = "literal"
	functionRole = "function"
	typeRole     = "type"
	constantRole = "constant"
)

// Names are compared by binding, including shadowed locals. Two uses of
// the same parameter must remain two uses of the same parameter. Receiver
// names and parameter order need not match between different callers.
type binding struct {
	role string
	name string
}

type atom struct {
	binding
	obj      types.Object
	typ      types.Type
	folded   bool
	called   bool
	from, to int
}

type pattern struct {
	fn        *ast.FuncDecl
	site      Site
	outputs   []binding
	prefix    string
	signature *types.Signature
	inputs    []*types.Var
	atoms     []atom
	body      string
	shape     string
}

type bindings struct {
	files   *token.FileSet
	file    *ast.File
	info    *types.Info
	decl    *ast.FuncDecl
	objects map[types.Object]binding
	inputs  []*types.Var
	locals  int
}

func scope(p rewrite.Package, fn *ast.FuncDecl) *bindings {
	return &bindings{
		files:   p.FSet,
		file:    p.File(fn.Pos()),
		info:    p.TypesInfo,
		decl:    fn,
		objects: make(map[types.Object]binding),
	}
}

func (b *bindings) identify(id *ast.Ident) binding {
	if id.Name == "_" {
		return binding{role: "blank"}
	}

	obj := b.info.ObjectOf(id)
	if key, ok := b.objects[obj]; ok {
		return key
	}

	if obj == nil {
		return binding{}
	}

	if obj.Parent() != nil && obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() &&
		obj.Pos() >= b.decl.Body.Pos() &&
		obj.Pos() < b.decl.Body.End() {
		key := binding{role: "local", name: strconv.Itoa(b.locals)}
		b.locals++
		b.objects[obj] = key

		return key
	}

	return packageBinding(obj)
}

func packageBinding(obj types.Object) binding {
	switch o := obj.(type) {
	case *types.PkgName:
		return binding{role: "import", name: o.Imported().Path()}
	case *types.Var:
		if o.IsField() {
			return binding{role: "field", name: o.Id()}
		}
	case *types.Func:
		if o.Signature().Recv() != nil {
			return binding{role: "method", name: o.Id()}
		}
	}

	if obj.Parent() == types.Universe {
		return binding{role: "universe", name: obj.Name()}
	}

	if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
		return binding{}
	}

	key := binding{role: "global", name: obj.Pkg().Path() + "." + obj.Name()}
	switch obj.(type) {
	case *types.Func:
		key.role = functionRole
	case *types.TypeName:
		key.role = typeRole
	case *types.Const:
		key.role = constantRole
	}

	return key
}

// Map the inputs in order of use. An unused parameter remains in the
// public signature and the original caller still evaluates it.
func (b *bindings) arguments(sig *types.Signature) {
	params := make(map[types.Object]bool)
	for v := range sig.Params().Variables() {
		params[v] = true
	}

	if recv := sig.Recv(); recv != nil {
		params[recv] = true
	}

	for node := range ast.Preorder(b.decl.Body) {
		id, ok := node.(*ast.Ident)
		if !ok {
			continue
		}

		if obj := b.info.Uses[id]; params[obj] {
			delete(params, obj)
			b.objects[obj] = binding{role: inputRole, name: strconv.Itoa(len(b.inputs))}
			b.inputs = append(b.inputs, obj.(*types.Var))
		}
	}
}

func (b *bindings) describe() *pattern {
	obj := b.info.Defs[b.decl.Name].(*types.Func)
	p := &pattern{
		fn:        b.decl,
		inputs:    b.inputs,
		signature: obj.Signature(),
		site:      Site{Decl: b.decl},
	}

	var words []string

	var (
		constantEnd, skipUntil token.Pos
		callee                 ast.Expr
	)

	for n := range ast.Preorder(b.decl.Body) {
		x, ok := n.(ast.Expr)
		if !ok || x.Pos() < skipUntil {
			continue
		}

		if call, ok := x.(*ast.CallExpr); ok {
			callee = call.Fun
		}

		a, word := b.atom(x)
		if word != "" {
			if a.role == "" {
				return nil
			}

			a.typ = b.info.TypeOf(x)
			a.folded = x.Pos() < constantEnd
			a.called = x == callee
			p.atoms = append(p.atoms, a)
			words = append(words, word)
			skipUntil = x.End()
		} else if b.info.Types[x].Value != nil {
			// Lifting part of a constant expression can change its type
			// or lose precision when evaluated at run time.
			constantEnd = max(constantEnd, x.End())
		}
	}

	text := b.text()
	if len(text) == 0 || !p.layout(text, words) {
		return nil
	}

	return p
}

// A package qualifier has no run-time evaluation. A method or field
// selection does, so it remains separate from its receiver.
func (b *bindings) atom(x ast.Expr) (atom, string) {
	switch v := x.(type) {
	case *ast.Ident:
		return atom{binding: b.identify(v), obj: b.info.ObjectOf(v)}, v.Name
	case *ast.BasicLit:
		return atom{role: literalRole, name: v.Value}, v.Value
	case *ast.SelectorExpr:
		if id, ok := v.X.(*ast.Ident); ok {
			if _, pkg := b.info.Uses[id].(*types.PkgName); pkg {
				return atom{
					binding: b.identify(v.Sel),
					obj:     b.info.ObjectOf(v.Sel),
				}, id.Name + "." + v.Sel.Name
			}
		}
	}

	return atom{}, ""
}

func (b *bindings) text() []byte {
	body := b.decl.Body

	var comments []*ast.CommentGroup

	for _, c := range b.file.Comments {
		if c.Pos() > body.Pos() && c.End() < body.End() {
			for _, comment := range c.List {
				if strings.HasPrefix(comment.Text, "//go:") ||
					strings.HasPrefix(comment.Text, "//line ") ||
					strings.HasPrefix(comment.Text, "/*line ") {
					return nil
				}
			}

			comments = append(comments, c)
		}
	}

	var buf bytes.Buffer
	if format.Node(&buf, b.files, &printer.CommentedNode{Node: body, Comments: comments}) != nil {
		return nil
	}

	return buf.Bytes()
}

// Preserve every operator, delimiter and control token, including ellipses.
// Only literals and identifiers can be abstracted. Check each printed word
// against the typed tree before using the printer's byte offsets.
func (p *pattern) layout(text []byte, words []string) bool {
	files := token.NewFileSet()
	f := files.AddFile("", -1, len(text))

	var lex scanner.Scanner
	lex.Init(f, text, nil, scanner.ScanComments)

	var shape strings.Builder

	i := 0

	for {
		pos, tok, word := lex.Scan()
		if tok == token.EOF {
			break
		}

		if tok == token.COMMENT {
			shape.WriteByte(byte(token.COMMENT))
			shape.WriteString(strconv.Quote(word))

			continue
		}

		if tok.IsLiteral() {
			if i >= len(words) || !matches(&lex, word, words[i]) {
				return false
			}

			a := &p.atoms[i]
			a.from = f.Offset(pos)

			a.to = a.from + len(words[i])
			if a.to > len(text) || string(text[a.from:a.to]) != words[i] {
				return false
			}

			tok = token.IDENT
			i++
		}

		shape.WriteByte(byte(tok))
	}

	p.shape = shape.String()
	p.body = string(text)

	return lex.ErrorCount == 0 && i == len(p.atoms)
}

func matches(lex *scanner.Scanner, word, want string) bool {
	if word == want {
		return true
	}

	if !strings.HasPrefix(want, word+".") {
		return false
	}

	_, dot, _ := lex.Scan()
	_, member, name := lex.Scan()

	return dot == token.PERIOD && member == token.IDENT && word+"."+name == want
}
