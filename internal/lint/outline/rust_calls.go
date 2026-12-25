package outline

import (
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// RustFunction is one Rust function as all its callers see it.
type RustFunction struct {
	Name string
	Pos  Pos
	// Public is set for plain pub, which code outside the crate can use.
	Public bool
	// Method marks a function of an impl block, Self one that takes self.
	Method bool
	Self   bool
	// Fixed marks a function that its uses alone cannot judge: test code, a
	// trait's method, or one that an attribute can call or export.
	Fixed  bool
	Params []RustParam
	// Result is the type a caller gets after it handles None and Err. It is
	// empty when there is none or a type alias can hide it.
	Result string
	// Constant is the only value the function returns after other work.
	Constant   string
	Conditions []RustCondition
}

// RustParam is one parameter after self.
type RustParam struct {
	Name string
	Bool bool
	Pos  Pos
}

// RustCall is one call by name.
type RustCall struct {
	Name string
	Pos  Pos
	// Args are the arguments, empty where one is not a constant.
	Args []string
	// Known holds what the caller proves about each argument, by its index
	// or RustSelf, with $ in place of the argument.
	Known map[int]map[string]bool
	// Dropped marks a call whose caller ignores the result.
	Dropped bool
	Test    bool
}

const (
	rsSignatureNode = "function_signature_item"
	rsUseNode       = "use_declaration"
	rsSelfParam     = "self_parameter"
	rsPublic        = "pub"
	rsSelfType      = "Self"
	rsExpect        = "expect"
	rsExprNode      = "expression_statement"
	rsTryNode       = "try_expression"
)

var rsConstant = regexp.MustCompile(`^&?(-?\d[\w.]*|true|false|None|b?"[^"]*"|b?'[^']+'|` +
	`(\w+::)+[A-Z]\w*|[A-Z]\w+|\[\]|vec!\[\]|(String|Vec|PathBuf|\w*(Map|Set))::new\(\)|(\w+::)*[A-Z]\w*::default\(\))$`)

var (
	// A unit struct has one value, so a function that returns it is not
	// a constant result.
	rsConstantResult = regexp.MustCompile(
		`^(-?\d[\w.]*|true|false|None|"[^"]*"|(\w+::)*[A-Z]\w*::[A-Z]\w*)$`,
	)
	rsWrapped = regexp.MustCompile(`(?s)^(?:Ok|Some)\((.*)\)$`)
)

// rsNoResult matches the type of a result that callers can rightly ignore,
// as a builder's or a generic one, and of an alias such as fmt::Result.
var rsNoResult = regexp.MustCompile(`^(\(\)|!|[A-Z]|&mut .*|.*Result)$`)

func (r *rustWalker) declare(fn *ts.Node, attributes []*ts.Node) {
	kind := fn.Type(r.grammar)
	if kind != rsFunctionNode && kind != rsSignatureNode {
		return
	}

	name := r.field(fn, nameField)
	owner := fn.Parent().Parent()
	function := RustFunction{
		Name:   strings.TrimPrefix(r.text(name), "r#"),
		Pos:    r.pos(name),
		Public: r.text(fn.NamedChild(0)) == rsPublic,
		Method: owner != nil && owner.Type(r.grammar) == rsImplNode,
		Fixed: kind == rsSignatureNode || r.inTest || rsSerdeNames[r.text(name)] ||
			r.usedElsewhere(owner, attributes),
	}

	if !function.Fixed {
		r.signature(fn, &function)
	}

	r.followFacts(fn, &function)
	r.fieldWork(fn, &function)
	r.functionWords(fn, &function)

	r.walker.file.Functions = append(r.walker.file.Functions, function)
}

// usedElsewhere reports whether a trait or an attribute can call or export
// a function of owner.
func (r *rustWalker) usedElsewhere(owner *ts.Node, attributes []*ts.Node) bool {
	if owner != nil {
		if owner.Type(r.grammar) == rsTraitNode || r.field(owner, "trait") != nil {
			return true
		}

		// Attributes of an impl block, such as #[pymethods], can export it.
		before := owner.PrevSibling()
		if owner.Type(r.grammar) == rsImplNode && before != nil &&
			before.Type(r.grammar) == rsAttributeNode {
			attributes = append(attributes, before)
		}
	}

	return slices.ContainsFunc(attributes, func(attribute *ts.Node) bool {
		return !rsPlainAttributes[r.attributeName(attribute)]
	})
}

func (r *rustWalker) signature(fn *ts.Node, function *RustFunction) {
	for _, param := range r.statements(r.field(fn, "parameters")) {
		switch param.Type(r.grammar) {
		case rsSelfParam:
			function.Self = true
		case "parameter":
			pattern := r.field(param, rsPatternField)
			function.Params = append(function.Params, RustParam{
				Name: r.text(pattern),
				Bool: r.text(r.field(param, "type")) == "bool",
				Pos:  r.pos(pattern),
			})
		}
	}

	if result := r.payload(r.field(fn, "return_type")); result != nil {
		function.Result = r.text(result)
		if rsNoResult.MatchString(function.Result) {
			function.Result = ""
		}

		function.Constant = r.constantResult(r.field(fn, "body"))
	}
}

// payload is the type inside Result and Option.
func (s rustSyntax) payload(typ *ts.Node) *ts.Node {
	for typ != nil && typ.Type(s.grammar) == "generic_type" {
		name := s.text(s.field(typ, "type"))
		if !strings.HasSuffix(name, "Result") && name != "Option" {
			break
		}

		typ = s.field(typ, "type_arguments").NamedChild(0)
	}

	return typ
}

func (s rustSyntax) results(fn *ts.Node) int {
	typ := s.payload(s.field(fn, "return_type"))
	if typ == nil || typ.Type(s.grammar) != "tuple_type" {
		return 0
	}

	return typ.NamedChildCount()
}

// constantResult returns the one constant that every path of body returns
// on success. A body of one expression only names the constant.
func (s rustSyntax) constantResult(body *ts.Node) string {
	if len(s.statements(body)) <= 1 {
		return ""
	}

	value, same := "", true

	result := func(node *ts.Node) {
		text := s.text(node)
		if strings.HasPrefix(text, "Err(") {
			return
		}

		if inner := rsWrapped.FindStringSubmatch(text); inner != nil {
			text = inner[1]
		}

		same = same && rsConstantResult.MatchString(text) && (value == "" || value == text)
		value = text
	}

	s.tails(body, result)
	s.contains(body, func(node *ts.Node) bool {
		kind := node.Type(s.grammar)
		return kind == rsClosureNode || kind == rsFunctionNode || kind == rsAsyncNode
	}, func(node *ts.Node) bool {
		switch node.Type(s.grammar) {
		case rsReturnNode:
			s.tails(node.NamedChild(0), result)
		case rsAttributeNode:
			// Another platform can return another value.
			same = false
		}

		return false
	})

	if !same {
		return ""
	}

	return value
}

// tails visits each expression that can be the value of node.
func (s rustSyntax) tails(node *ts.Node, visit func(*ts.Node)) {
	if node == nil {
		visit(nil)
		return
	}

	switch node.Type(s.grammar) {
	case pyBlockNode:
		statements := s.statements(node)
		if len(statements) == 0 {
			visit(nil)
			return
		}

		s.tails(statements[len(statements)-1], visit)
	case rsExprNode, elseNode, tsParenNode:
		s.tails(node.NamedChild(0), visit)
	case rsIfNode:
		s.tails(s.field(node, "consequence"), visit)
		s.tails(s.field(node, rsElseField), visit)
	case rsMatchNode:
		for _, arm := range s.statements(s.field(node, "body")) {
			s.tails(s.field(arm, valueField), visit)
		}
	case rsReturnNode:
		// constantResult visits it as a return.
	default:
		visit(node)
	}
}

func (r *rustWalker) call(node *ts.Node) {
	name, _ := r.callee(node)
	if name == nil {
		return
	}

	var args []string
	for _, arg := range r.statements(r.field(node, "arguments")) {
		args = append(args, constantArgument(r.text(arg)))
	}

	r.addCall(name, node, args)
}

// macroCall records a call inside a macro, where the grammar sees tokens.
func (r *rustWalker) macroCall(name, tokens *ts.Node) {
	var args []string

	start, end := tokens.StartByte()+1, tokens.EndByte()-1

	for index := range tokens.ChildCount() {
		if comma := tokens.Child(index); r.text(comma) == "," {
			args = append(args, constantArgument(string(r.src[start:comma.StartByte()])))
			start = comma.EndByte()
		}
	}

	if last := string(r.src[start:end]); strings.TrimSpace(last) != "" {
		args = append(args, constantArgument(last))
	}

	r.addCall(name, name, args)
}

func (r *rustWalker) addCall(name, call *ts.Node, args []string) {
	pos := r.pos(name)
	r.called[pos.Offset] = true
	r.walker.file.Calls = append(r.walker.file.Calls, RustCall{
		Name:    r.text(name),
		Pos:     pos,
		Args:    args,
		Known:   r.known[pos.Offset],
		Dropped: r.dropped(call),
		Test:    r.walker.file.Test || r.walker.testCode.hold(pos.Line),
	})
}

func constantArgument(text string) string {
	if text = strings.TrimSpace(text); rsConstant.MatchString(text) {
		return text
	}

	return ""
}

// dropped reports whether call's caller ignores the value it returns, as in
// f(); let _ = f()?; and f().await.unwrap();
func (s rustSyntax) dropped(call *ts.Node) bool {
	for node := call; ; {
		parent := node.Parent()

		switch parent.Type(s.grammar) {
		case tsAwaitNode, rsTryNode:
			node = parent
		case rsFieldExprNode:
			node = parent.Parent()
			if name := s.text(s.field(parent, "field")); name != "unwrap" && name != rsExpect {
				return false
			}
		case rsExprNode:
			return strings.HasSuffix(s.text(parent), ";")
		case rsLetNode:
			return s.text(s.field(parent, rsPatternField)) == "_"
		default:
			return false
		}
	}
}
