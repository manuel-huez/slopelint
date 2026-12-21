package smells

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

const behaviorMaxLabelRunes = 40

type behaviorTokenKind uint8

const (
	behaviorTokenText behaviorTokenKind = iota
	behaviorTokenVar
	behaviorTokenPath
	behaviorTokenHole
)

// behaviorToken is one piece of a statement's encoding. Variables and paths
// become slots numbered per block, so names and the code around a block do
// not change its key; holes are values parametric_clone may vary.
type behaviorToken struct {
	kind behaviorTokenKind
	// text is the literal text, the type of a variable or path, or the
	// exact key of a hole.
	text   string
	coarse string
	label  string
	// detail tells apart holes with equal labels: a constant's value or a
	// package-qualified name.
	detail string
	obj    types.Object
	def    bool
	// path and parts describe a field chain on a local variable, such as
	// row.Symbol. A block takes it as one input unless the block assigns it;
	// then it renders as parts, the variable and its field holes.
	path  behaviorPath
	parts []behaviorToken
}

type behaviorStmtEncoder struct {
	callee                   *ast.Ident // Only a direct call can use the body in place of its identity.
	b                        behaviorPackage
	typeKeys                 *behaviorTypeEncoder
	tokens                   []behaviorToken
	pending                  strings.Builder
	shape                    strings.Builder
	encodeFieldsIndividually bool
}

func (e *behaviorStmtEncoder) add(token behaviorToken) {
	e.flush()
	e.tokens = append(e.tokens, token)
}

func (e *behaviorStmtEncoder) flush() {
	if e.pending.Len() > 0 {
		e.tokens = append(e.tokens, behaviorToken{text: e.pending.String()})
		e.pending.Reset()
	}
}

func (e *behaviorStmtEncoder) finish() []behaviorToken {
	e.flush()

	return e.tokens
}

func (e *behaviorStmtEncoder) visit(node ast.Node) bool {
	if call, ok := node.(*ast.CallExpr); ok {
		e.callee = astutil.CalleeIdent(call.Fun)
	}

	switch node := node.(type) {
	case nil:
		e.pending.WriteByte(')')
		e.shape.WriteByte(')')
	case *ast.Ident:
		e.ident(node)
	case *ast.BasicLit:
		e.literal(node)
	case *ast.SelectorExpr:
		e.selector(node)
	default:
		e.pending.WriteByte('(')

		tag := behaviorNodeTag(node)
		e.pending.WriteString(tag)
		e.shape.WriteString(tag)

		return true
	}

	return false
}

func (e *behaviorStmtEncoder) ident(id *ast.Ident) {
	obj := e.b.pkg.TypesInfo.ObjectOf(id)

	switch {
	case id.Name == "_" || obj == nil:
		e.pending.WriteString(" " + id.Name)
	case behaviorNormalizableObject(obj):
		e.add(behaviorToken{
			kind: behaviorTokenVar,
			text: e.typeKeys.typeKey(obj.Type()),
			obj:  obj,
			def:  e.b.pkg.TypesInfo.Defs[id] != nil,
		})
	default:
		e.object(obj, id == e.callee)
	}
}

func (e *behaviorStmtEncoder) object(obj types.Object, called bool) {
	key, ok := e.b.behaviorCanonicalObjectKey(obj, e.typeKeys, called)
	if !ok {
		e.pending.WriteString(" ?" + obj.Name())
		return
	}

	coarse := ""

	switch obj := obj.(type) {
	case *types.Const:
		if basic, ok := obj.Type().Underlying().(*types.Basic); !ok ||
			basic.Info()&types.IsBoolean == 0 {
			coarse = "const:" + e.typeKeys.typeKey(obj.Type())
		}
	case *types.Func:
		coarse = "func:" + e.typeKeys.typeKey(obj.Type())
	case *types.TypeName:
		if _, named := types.Unalias(obj.Type()).(*types.Named); named {
			coarse = "type:" + e.typeKeys.typeKey(obj.Type().Underlying())
		}
	case *types.Var:
		if obj.IsField() {
			key = parametricFieldPrefix + e.typeKeys.objectKey(obj)
			coarse = parametricFieldPrefix + e.typeKeys.typeKey(obj.Type())
		}
	}

	if coarse == "" {
		e.pending.WriteString(" " + key)
		return
	}

	detail := behaviorQualifiedName(obj)
	if value, ok := obj.(*types.Const); ok {
		detail = value.Val().ExactString()
	}

	e.add(behaviorToken{
		kind: behaviorTokenHole, text: key, coarse: coarse, label: obj.Name(), detail: detail,
	})
}

func (e *behaviorStmtEncoder) literal(lit *ast.BasicLit) {
	value := e.b.pkg.TypesInfo.Types[lit]
	typeKey := e.typeKeys.typeKey(value.Type)

	detail := lit.Value
	key := "lit:" + lit.Value + ":" + typeKey

	if value.Value != nil {
		detail = value.Value.ExactString()
		key = "const:" + detail + ":" + typeKey
	}

	label := lit.Value
	if utf8.RuneCountInString(label) > behaviorMaxLabelRunes {
		label = string([]rune(label)[:behaviorMaxLabelRunes]) + "…"
	}

	e.add(behaviorToken{
		kind:   behaviorTokenHole,
		text:   key,
		coarse: "const:" + typeKey,
		label:  label,
		detail: detail,
	})
}

func (e *behaviorStmtEncoder) selector(sel *ast.SelectorExpr) {
	info := e.b.pkg.TypesInfo
	if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok {
		if _, isPackage := info.Uses[id].(*types.PkgName); isPackage {
			e.ident(sel.Sel)
			return
		}
	}

	selection := info.Selections[sel]
	if selection == nil {
		e.pending.WriteString("(sel")
		ast.Inspect(sel.X, e.visit)
		e.pending.WriteString(" ." + sel.Sel.Name + ")")

		return
	}

	if selection.Kind() != types.FieldVal {
		e.pending.WriteString("(method")
		called := sel.Sel == e.callee
		ast.Inspect(sel.X, e.visit)
		e.object(selection.Obj(), called)
		e.pending.WriteByte(')')

		return
	}

	if path, ok := e.b.localPath(sel); ok && !e.encodeFieldsIndividually {
		parts := &behaviorStmtEncoder{b: e.b, typeKeys: e.typeKeys, encodeFieldsIndividually: true}
		parts.selector(sel)
		e.add(behaviorToken{
			kind:  behaviorTokenPath,
			text:  e.typeKeys.typeKey(info.TypeOf(sel)),
			obj:   path.root,
			path:  path,
			parts: parts.finish(),
		})

		return
	}

	e.pending.WriteString("(field")
	ast.Inspect(sel.X, e.visit)
	e.add(behaviorToken{
		kind:   behaviorTokenHole,
		text:   behaviorFieldKey(behaviorSelectionOwner(selection), sel.Sel.Name),
		coarse: parametricFieldPrefix + e.typeKeys.typeKey(selection.Type()),
		label:  "." + sel.Sel.Name,
		detail: behaviorTypeName(behaviorSelectionOwner(selection)) + "." + sel.Sel.Name,
	})
	e.pending.WriteByte(')')
}

// behaviorNodeTag names a node with the shape its children do not show, such
// as its operator or which optional parts it has.
//
//nolint:cyclop // One case per syntax form with such a shape.
func behaviorNodeTag(node ast.Node) string {
	switch node := node.(type) {
	case *ast.BinaryExpr:
		return "bin" + node.Op.String()
	case *ast.UnaryExpr:
		return "un" + node.Op.String()
	case *ast.AssignStmt:
		return "assign" + node.Tok.String() + strconv.Itoa(len(node.Lhs))
	case *ast.IncDecStmt:
		return "incdec" + node.Tok.String()
	case *ast.BranchStmt:
		return "branch" + node.Tok.String()
	case *ast.RangeStmt:
		return fmt.Sprintf("range%s%t%t", node.Tok, node.Key != nil, node.Value != nil)
	case *ast.ForStmt:
		return fmt.Sprintf("for%t%t%t", node.Init != nil, node.Cond != nil, node.Post != nil)
	case *ast.IfStmt:
		return fmt.Sprintf("if%t%t", node.Init != nil, node.Else != nil)
	case *ast.SwitchStmt:
		return fmt.Sprintf("switch%t%t", node.Init != nil, node.Tag != nil)
	case *ast.TypeSwitchStmt:
		return fmt.Sprintf("typeswitch%t", node.Init != nil)
	case *ast.CaseClause:
		return "case" + strconv.Itoa(len(node.List))
	case *ast.CommClause:
		return fmt.Sprintf("comm%t", node.Comm != nil)
	case *ast.SliceExpr:
		return fmt.Sprintf("slice%t%t%t", node.Low != nil, node.High != nil, node.Max != nil)
	case *ast.CompositeLit:
		return fmt.Sprintf("composite%t", node.Type != nil)
	case *ast.CallExpr:
		return fmt.Sprintf("call%t", node.Ellipsis.IsValid())
	case *ast.ChanType:
		return "chan" + strconv.Itoa(int(node.Dir))
	case *ast.ArrayType:
		return fmt.Sprintf("array%t", node.Len != nil)
	case *ast.TypeAssertExpr:
		return fmt.Sprintf("assert%t", node.Type != nil)
	case *ast.GenDecl:
		return "decl" + node.Tok.String()
	case *ast.ValueSpec:
		return fmt.Sprintf("value%d%t", len(node.Names), node.Type != nil)
	case *ast.FuncType:
		return fmt.Sprintf("functype%t", node.Results != nil)
	case *ast.Field:
		return "field" + strconv.Itoa(len(node.Names))
	default:
		return fmt.Sprintf("%T", node)
	}
}

type behaviorSlot struct {
	obj  types.Object
	path string
}

// behaviorRenderer writes statement tokens as one key. Slots are numbered
// by first use, and a slot first used without being assigned is an input.
type behaviorRenderer struct {
	out    strings.Builder
	coarse bool
	holes  *behaviorHoles
	ids    map[behaviorSlot]int
	inputs []string
	input  func(behaviorPath) bool
}

func newBehaviorRenderer(mode behaviorKeyMode, input func(behaviorPath) bool) *behaviorRenderer {
	coarse := mode == behaviorCoarseKey

	renderer := &behaviorRenderer{
		coarse: coarse,
		ids:    make(map[behaviorSlot]int),
		input:  input,
	}
	if coarse {
		renderer.holes = &behaviorHoles{index: make(map[string]int)}
	}

	return renderer
}

func (r *behaviorRenderer) tokens(tokens []behaviorToken) {
	for idx := range tokens {
		token := &tokens[idx]

		switch token.kind {
		case behaviorTokenText:
			r.out.WriteString(token.text)
		case behaviorTokenVar:
			r.slot(behaviorSlot{obj: token.obj}, token.text, token.def)
		case behaviorTokenPath:
			if !r.input(token.path) {
				r.tokens(token.parts)
				continue
			}

			r.slot(
				behaviorSlot{obj: token.obj, path: strings.Join(token.path.fields, ".")},
				token.text,
				token.def,
			)
		case behaviorTokenHole:
			if r.coarse {
				r.out.WriteString(r.holes.ref(token.text, token.label, token.detail, token.coarse))
			} else {
				r.out.WriteString(token.text)
			}

			r.out.WriteByte(0)
		}
	}
}

// end closes one statement.
func (r *behaviorRenderer) end() {
	r.out.WriteByte(';')
}

func (r *behaviorRenderer) text() string {
	return r.out.String()
}

func (r *behaviorRenderer) slot(slot behaviorSlot, typeKey string, def bool) {
	id, exists := r.ids[slot]
	if !exists {
		id = len(r.ids)
		r.ids[slot] = id
	}

	r.out.WriteString(" v" + strconv.Itoa(id))

	if exists {
		return
	}

	r.out.WriteString(":" + typeKey)

	if def {
		r.out.WriteByte('=')
		return
	}

	r.inputs = append(r.inputs, strconv.Itoa(int(slot.obj.Pos()))+"."+slot.path)
}

// behaviorAccess is what one statement reads and writes. Two statements
// without a conflicting access may run in either order.
type behaviorAccess struct {
	reads  map[types.Object]struct{}
	writes map[types.Object]struct{}
	// paths are the local variables and value fields the statement assigns
	// in place, so blocks do not take them as inputs.
	paths  []behaviorPath
	memory behaviorMemory
	// barrier marks statements that must keep their place: control flow,
	// concurrency and closures.
	barrier bool
}

type behaviorPath struct {
	root   types.Object
	fields []string
}

func (a behaviorAccess) conflicts(other behaviorAccess) bool {
	return a.barrier || other.barrier || a.memory.conflicts(other.memory) ||
		behaviorWritesConflict(a.reads, a.writes, other.reads, other.writes)
}

// overlaps reports whether assigning p can change the value read through q.
func (p behaviorPath) overlaps(q behaviorPath) bool {
	if p.root != q.root {
		return false
	}

	shared := min(len(p.fields), len(q.fields))

	return slices.Equal(p.fields[:shared], q.fields[:shared])
}

type behaviorAccessWalker struct {
	b       behaviorPackage
	escaped map[types.Object]struct{}
	access  behaviorAccess
}

func (b behaviorPackage) statementAccess(
	stmt ast.Stmt,
	escaped map[types.Object]struct{},
) behaviorAccess {
	walker := behaviorAccessWalker{
		b:       b,
		escaped: escaped,
		access: behaviorAccess{
			reads:  make(map[types.Object]struct{}),
			writes: make(map[types.Object]struct{}),
		},
	}
	ast.Inspect(stmt, walker.visit)

	return walker.access
}

func (w *behaviorAccessWalker) inspect(node ast.Node) {
	if node != nil {
		ast.Inspect(node, w.visit)
	}
}

//nolint:cyclop // One case per statement or expression form that reads or writes.
func (w *behaviorAccessWalker) visit(node ast.Node) bool {
	info := w.b.pkg.TypesInfo

	switch node := node.(type) {
	case *ast.FuncLit:
		w.access.barrier = true
		w.access.memory.add(behaviorAnyMemory())

		return false
	case *ast.ReturnStmt, *ast.BranchStmt, *ast.LabeledStmt, *ast.DeferStmt, *ast.GoStmt,
		*ast.SelectStmt, *ast.SendStmt:
		w.access.barrier = true
	case *ast.UnaryExpr:
		_, literal := ast.Unparen(node.X).(*ast.CompositeLit)
		w.access.barrier = w.access.barrier || node.Op == token.ARROW ||
			node.Op == token.AND && !literal
	case *ast.AssignStmt:
		for _, lhs := range node.Lhs {
			w.target(lhs)

			if node.Tok != token.ASSIGN && node.Tok != token.DEFINE {
				w.inspect(lhs)
			}
		}

		for _, rhs := range node.Rhs {
			w.inspect(rhs)
		}

		return false
	case *ast.IncDecStmt:
		w.target(node.X)
		w.inspect(node.X)

		return false
	case *ast.RangeStmt:
		w.target(node.Key)
		w.target(node.Value)
		w.rangeOver(node.X)
		w.inspect(node.X)
		w.inspect(node.Body)

		return false
	case *ast.ValueSpec:
		for _, name := range node.Names {
			w.target(name)
		}

		for _, value := range node.Values {
			w.inspect(value)
		}

		return false
	case *ast.Ident:
		w.readIdent(node)
	case *ast.SelectorExpr:
		w.selector(node)
	case *ast.IndexExpr:
		if behaviorIndirect(info.TypeOf(node.X)) {
			w.access.memory.read(w.location(node.X))
		}
	case *ast.StarExpr:
		if info.Types[node].IsValue() {
			w.access.memory.read("")
		}
	case *ast.CallExpr:
		w.call(node)
	}

	return true
}

func (w *behaviorAccessWalker) readIdent(id *ast.Ident) {
	w.ident(w.b.pkg.TypesInfo.Uses[id], w.access.reads, w.access.memory.read)
}

// ident records a use of obj: in locals for a local variable, and through
// touch for an escaped local, which any memory may hold, or a package
// variable. It reports whether obj is a local variable.
func (w *behaviorAccessWalker) ident(
	obj types.Object,
	locals map[types.Object]struct{},
	touch func(string),
) bool {
	if behaviorNormalizableObject(obj) {
		locals[obj] = struct{}{}

		if _, ok := w.escaped[obj]; ok {
			touch("")
		}

		return true
	}

	if variable, ok := obj.(*types.Var); ok && !variable.IsField() {
		touch(behaviorGlobalKey(obj))
	}

	return false
}

func (w *behaviorAccessWalker) selector(sel *ast.SelectorExpr) {
	selection := w.b.pkg.TypesInfo.Selections[sel]
	if selection == nil {
		return
	}

	switch selection.Kind() {
	case types.FieldVal:
		w.access.memory.read(behaviorFieldKey(behaviorSelectionOwner(selection), sel.Sel.Name))
	case types.MethodVal:
		signature, _ := selection.Obj().Type().(*types.Signature)
		if signature == nil || signature.Recv() == nil {
			return
		}

		_, pointerRecv := signature.Recv().Type().Underlying().(*types.Pointer)
		if pointerRecv && !behaviorIndirect(w.b.pkg.TypesInfo.TypeOf(sel.X)) {
			w.target(sel.X)
		}
	case types.MethodExpr:
	}
}

// target records an assignment to expr and the reads its operands need.
func (w *behaviorAccessWalker) target(expr ast.Expr) {
	info := w.b.pkg.TypesInfo

	switch expr := ast.Unparen(expr).(type) {
	case nil:
	case *ast.Ident:
		w.assignIdent(expr)
	case *ast.SelectorExpr:
		w.targetSelector(expr)
	case *ast.IndexExpr:
		if behaviorIndirect(info.TypeOf(expr.X)) {
			w.access.memory.write(w.location(expr.X))
			w.inspect(expr.X)
		} else {
			w.target(expr.X)
		}

		w.inspect(expr.Index)
	case *ast.StarExpr:
		w.access.memory.write("")
		w.inspect(expr.X)
	default:
		w.inspect(expr)
	}
}

func (w *behaviorAccessWalker) targetSelector(expr *ast.SelectorExpr) {
	info := w.b.pkg.TypesInfo
	if obj, ok := info.ObjectOf(expr.Sel).(*types.Var); ok && !obj.IsField() {
		w.access.memory.write(behaviorGlobalKey(obj))
		return
	}

	if selection := info.Selections[expr]; selection != nil {
		owner := behaviorSelectionOwner(selection)
		w.access.memory.write(behaviorFieldKey(owner, expr.Sel.Name))
	}

	if path, ok := w.b.localPath(expr); ok {
		w.access.paths = append(w.access.paths, path)
		if w.b.valuePath(expr) {
			w.access.writes[path.root] = struct{}{}
		}
	}

	w.inspect(expr.X)
}

func (w *behaviorAccessWalker) assignIdent(id *ast.Ident) {
	obj := w.b.pkg.TypesInfo.ObjectOf(id)
	if id.Name == "_" || obj == nil {
		return
	}

	if w.ident(obj, w.access.writes, w.access.memory.write) {
		w.access.paths = append(w.access.paths, behaviorPath{root: obj})
	}
}

func (w *behaviorAccessWalker) call(call *ast.CallExpr) {
	info := w.b.pkg.TypesInfo
	if info.Types[call.Fun].IsType() {
		for _, arg := range call.Args {
			w.readThrough(arg)
		}

		return
	}

	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if builtin, ok := info.ObjectOf(id).(*types.Builtin); ok {
			w.builtin(builtin.Name(), call)
			return
		}
	}

	fn, key, ok := calledFunc(info, call)
	if !ok {
		w.access.memory.add(behaviorAnyMemory())
		return
	}

	args := call.Args
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && info.Selections[sel] != nil {
		args = append([]ast.Expr{sel.X}, args...)
	}

	if memory, ok := w.b.memory[key]; ok {
		w.boundCall(memory, fn, call, args)
		return
	}

	w.externalCall(fn, args)
}

func (w *behaviorAccessWalker) externalCall(fn *types.Func, args []ast.Expr) {
	// Locks order the statements around them.
	if pkg := fn.Pkg(); pkg != nil && (pkg.Path() == "sync" || pkg.Path() == "sync/atomic") {
		w.access.barrier = true
	}

	if !behaviorPureExternal(fn) {
		w.access.memory.add(behaviorAnyMemory())
		return
	}

	for _, arg := range args {
		if behaviorPointerLike(w.b.pkg.TypesInfo.TypeOf(arg)) {
			location := w.location(arg)
			w.access.memory.read(location)
			w.access.memory.write(location)
		}
	}
}

// boundCall records the memory of a call to a function with a body, with
// its parameters bound to the arguments, receiver first. Variadic arguments
// go into a new slice the caller cannot see.
func (w *behaviorAccessWalker) boundCall(
	memory behaviorMemory,
	fn *types.Func,
	call *ast.CallExpr,
	args []ast.Expr,
) {
	signature, _ := fn.Type().(*types.Signature)
	variadic := -1

	if signature != nil && signature.Variadic() && !call.Ellipsis.IsValid() {
		variadic = len(args) - len(call.Args) + signature.Params().Len() - 1
	}

	w.access.memory.add(behaviorBind(memory, func(index int) (string, bool) {
		if index >= len(args) || index == variadic {
			return "", false
		}

		return w.location(args[index]), true
	}))
}

func (w *behaviorAccessWalker) builtin(name string, call *ast.CallExpr) {
	memory, known := behaviorBuiltinMemory(name, len(call.Args), func(index int) (string, bool) {
		arg := call.Args[index]
		if w.b.pkg.TypesInfo.Types[arg].IsType() ||
			!behaviorPointerLike(w.b.pkg.TypesInfo.TypeOf(arg)) {
			return "", false
		}

		return w.location(arg), true
	})
	w.access.memory.add(memory)
	w.access.barrier = w.access.barrier || !known
}

// rangeOver records what a range loop reads through x. Receiving from a
// channel or calling an iterator, which a type parameter may also be, may
// touch any memory.
func (w *behaviorAccessWalker) rangeOver(x ast.Expr) {
	switch w.b.pkg.TypesInfo.TypeOf(x).Underlying().(type) {
	case *types.Chan, *types.Signature, *types.Interface:
		w.access.barrier = true
		w.access.memory.add(behaviorAnyMemory())
	default:
		w.readThrough(x)
	}
}

func (w *behaviorAccessWalker) readThrough(expr ast.Expr) {
	if behaviorPointerLike(w.b.pkg.TypesInfo.TypeOf(expr)) {
		w.access.memory.read(w.location(expr))
	}
}

// location names the memory expr points into: a field, a package variable,
// or "" for any memory.
func (w *behaviorAccessWalker) location(expr ast.Expr) string {
	info := w.b.pkg.TypesInfo

	switch expr := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		if obj, ok := info.ObjectOf(expr.Sel).(*types.Var); ok && !obj.IsField() {
			return behaviorGlobalKey(obj)
		}

		if selection := info.Selections[expr]; selection != nil &&
			selection.Kind() == types.FieldVal {
			return behaviorFieldKey(behaviorSelectionOwner(selection), expr.Sel.Name)
		}
	case *ast.Ident:
		if obj, ok := info.Uses[expr].(*types.Var); ok && !behaviorNormalizableObject(obj) {
			return behaviorGlobalKey(obj)
		}
	case *ast.IndexExpr:
		return w.location(expr.X)
	case *ast.SliceExpr:
		return w.location(expr.X)
	}

	return ""
}

// behaviorIndirect reports whether indexing a value of typ reaches shared
// memory rather than a copy.
func behaviorIndirect(typ types.Type) bool {
	if typ == nil {
		return false
	}

	switch typ.Underlying().(type) {
	case *types.Map, *types.Slice, *types.Pointer:
		return true
	default:
		return false
	}
}

// behaviorSelectionOwner returns the struct type that declares a selected
// field, following embedded fields.
func behaviorSelectionOwner(selection *types.Selection) types.Type {
	owner := selection.Recv()

	indexes := selection.Index()
	for _, index := range indexes[:len(indexes)-1] {
		if ptr, ok := owner.Underlying().(*types.Pointer); ok {
			owner = ptr.Elem()
		}

		fields, ok := owner.Underlying().(*types.Struct)
		if !ok {
			return owner
		}

		owner = fields.Field(index).Type()
	}

	return owner
}

// localPath returns the local variable and fields a selector chain reads,
// such as row and [Symbol] for row.Symbol.
func (b behaviorPackage) localPath(sel *ast.SelectorExpr) (behaviorPath, bool) {
	var fields []string

	expr := ast.Expr(sel)
	for {
		current, ok := ast.Unparen(expr).(*ast.SelectorExpr)
		if !ok {
			break
		}

		selection := b.pkg.TypesInfo.Selections[current]
		if selection == nil || selection.Kind() != types.FieldVal {
			return behaviorPath{}, false
		}

		fields = append(fields, current.Sel.Name)
		expr = current.X
	}

	root, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return behaviorPath{}, false
	}

	obj := b.pkg.TypesInfo.Uses[root]
	if _, isVar := obj.(*types.Var); !isVar || !behaviorNormalizableObject(obj) {
		return behaviorPath{}, false
	}

	slices.Reverse(fields)

	return behaviorPath{root: obj, fields: fields}, true
}

// valuePath reports whether a field chain stays inside its root variable, so
// assigning the field changes the variable.
func (b behaviorPackage) valuePath(sel *ast.SelectorExpr) bool {
	for expr := ast.Expr(sel); ; {
		current, ok := ast.Unparen(expr).(*ast.SelectorExpr)
		if !ok {
			return true
		}

		if selection := b.pkg.TypesInfo.Selections[current]; selection == nil ||
			selection.Indirect() || behaviorIndirect(b.pkg.TypesInfo.TypeOf(current.X)) {
			return false
		}

		expr = current.X
	}
}

// Taking a method value or calling a pointer method can implicitly take
// the address of an addressable receiver, even before a matched section.
func implicitAddress(info *types.Info, sel *ast.SelectorExpr) types.Object {
	s := info.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal {
		return nil
	}

	if _, ok := s.Obj().(*types.Func).Signature().Recv().Type().(*types.Pointer); !ok {
		return nil
	}

	root := behaviorAddressedVar(info, sel.X)
	if root == nil {
		return nil
	}
	// Taking a field's address through a pointer does not expose
	// the storage of the local holding that pointer.
	if _, ptr := root.Type().Underlying().(*types.Pointer); ptr {
		return nil
	}

	return root
}

// behaviorEscapedVars returns local variables whose address is taken or
// that a closure captures. Memory writes may change them.
func behaviorEscapedVars(info *types.Info, decl *ast.FuncDecl) map[types.Object]struct{} {
	escaped := make(map[types.Object]struct{})

	ast.Inspect(decl.Body, func(node ast.Node) bool {
		var addr types.Object

		switch node := node.(type) {
		case *ast.SelectorExpr:
			addr = implicitAddress(info, node)
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				addr = behaviorAddressedVar(info, node.X)
			}
		case *ast.SliceExpr:
			if _, array := info.TypeOf(node.X).Underlying().(*types.Array); array {
				addr = behaviorAddressedVar(info, node.X)
			}
		case *ast.FuncLit:
			ast.Inspect(node.Body, func(inner ast.Node) bool {
				id, ok := inner.(*ast.Ident)
				if !ok {
					return true
				}

				obj := info.Uses[id]
				if behaviorNormalizableObject(obj) &&
					(obj.Pos() < node.Pos() || obj.Pos() >= node.End()) {
					escaped[obj] = struct{}{}
				}

				return true
			})
		}

		if addr != nil {
			escaped[addr] = struct{}{}
		}

		return true
	})

	return escaped
}

// behaviorAddressedVar returns the local variable whose storage &expr points
// into, such as x for &x.items[0].
func behaviorAddressedVar(info *types.Info, expr ast.Expr) types.Object {
	for {
		switch current := ast.Unparen(expr).(type) {
		case *ast.Ident:
			if obj := info.Uses[current]; behaviorNormalizableObject(obj) {
				return obj
			}

			return nil
		case *ast.SelectorExpr:
			expr = current.X
		case *ast.IndexExpr:
			expr = current.X
		default:
			return nil
		}
	}
}
