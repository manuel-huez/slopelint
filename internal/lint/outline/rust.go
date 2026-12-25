package outline

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Rust item node types.
const (
	rsAttributeNode      = "attribute_item"
	rsInnerAttributeNode = "inner_attribute_item"
	rsFunctionNode       = "function_item"
	rsImplNode           = "impl_item"
	rsModNode            = "mod_item"
	rsTraitNode          = "trait_item"
	rsItemsNode          = "declaration_list"
	rsVisibilityNode     = "visibility_modifier"
)

// Rust statement and expression node types.
const (
	rsLetNode     = "let_declaration"
	rsLetCondNode = "let_condition"
	rsIfNode      = "if_expression"
	rsMatchNode   = "match_expression"
	rsArmNode     = "match_arm"
	rsReturnNode  = "return_expression"
	rsClosureNode = "closure_expression"
	rsMacroNode   = "macro_invocation"
)

// Rust name, token, and field names.
const (
	rsTokensNode    = "token_tree"
	rsFieldExprNode = "field_expression"
	rsScopedNode    = "scoped_identifier"
	rsPatternField  = "pattern"
	rsElseField     = "alternative"
)

var (
	rsAllow      = regexp.MustCompile(`^#!?\[\s*(allow|expect)\s*\(`)
	rsVisibility = regexp.MustCompile(`^pub(\([^)]*\))? `)
	rsErrPattern = regexp.MustCompile(`^(Some\()?Err\(`)
	rsTestFile   = regexp.MustCompile(`(^|/)(tests|benches)/|(_tests?|(^|/)tests)\.rs$`)
	rsNoDelay    = regexp.MustCompile(`::ZERO$|\(0\)$`)
	// rsTestAttributes end the path of an attribute that makes a function a
	// test, as in #[test], #[tokio::test], and #[rstest].
	rsTestAttributes = map[string]bool{testName: true, "rstest": true, "test_case": true}
	rsFailingMacros  = map[string]bool{
		"bail": true, "panic": true, "unreachable": true, "todo": true, "unimplemented": true,
	}
	rsFallbacks = map[string]bool{
		"unwrap_or": true, "unwrap_or_default": true, "unwrap_or_else": true,
	}
	rsIterAdapters = map[string]bool{"filter_map": true, "flat_map": true, "map_while": true}
	// rsCommonCalls build or unwrap standard types, so tests that share them
	// share no step.
	rsCommonCalls = map[string]bool{
		"Ok": true, "Err": true, "Some": true, "new": true, ".unwrap": true, ".expect": true,
		".unwrap_err": true, ".clone": true, ".into": true, ".to_string": true, ".to_owned": true,
		".iter": true, ".into_iter": true, ".map": true, ".collect": true, ".len": true,
		".is_empty": true, ".as_str": true, ".as_ref": true, "from": true, defaultName: true,
	}
)

// rustSyntax answers questions that Rust syntax alone settles.
type rustSyntax struct{ syntax }

// rustWalker fills a walker's file from Rust items.
type rustWalker struct {
	rustSyntax

	walker *walker
	inTest bool
	// itemStarts maps the first line of an item to that of its attributes.
	itemStarts map[int]int
}

func (r *rustWalker) item(node *ts.Node, kind, receiver string) {
	switch kind {
	case "source_file", rsItemsNode, pyBlockNode:
		r.items(node, receiver)
		return
	case rsAttributeNode, rsInnerAttributeNode:
		r.suppression(node)
		return
	case "struct_item", "enum_item", "union_item", rsTraitNode:
		name := r.field(node, nameField)
		r.walker.file.Types = append(
			r.walker.file.Types,
			Type{Name: r.text(name), Pos: r.pos(name)},
		)
		receiver = r.text(name)
	case rsImplNode:
		receiver = r.implName(node)
	case rsFunctionNode:
		name := r.field(node, nameField)
		r.walker.function(node, r.text(name), name, receiver)

		fn := &r.walker.file.Funcs[len(r.walker.file.Funcs)-1]
		fn.Test = r.inTest
		// The trait fixes the parameters of its methods.
		fn.Callback = strings.Contains(receiver, " for ")
		receiver = ""
	default:
		receiver = ""

		if r.walker.file.Test || r.inTest {
			r.sleep(node, kind)
		} else {
			r.handler(node, kind)
		}
	}

	r.walker.walkChildren(node, receiver)
}

// items walks items with the attributes before each, which the grammar
// makes siblings. #[cfg(test)] and #[test] mark an item as test code.
func (r *rustWalker) items(list *ts.Node, receiver string) {
	var attributes []*ts.Node

	for index := range list.NamedChildCount() {
		child := list.NamedChild(index)
		if kind := child.Type(r.grammar); kind == rsAttributeNode || isComment(kind) {
			if kind == rsAttributeNode {
				attributes = append(attributes, child)
			}

			r.walker.walk(child, "")

			continue
		}

		span := Decl{StartLine: r.pos(child).Line, EndLine: r.endLine(child)}
		if len(attributes) > 0 {
			r.itemStarts[span.StartLine] = r.pos(attributes[0]).Line
			span.StartLine = r.pos(attributes[0]).Line
		}

		outer := r.inTest
		if !outer && slices.ContainsFunc(attributes, r.testAttribute) {
			r.inTest = true
			r.walker.testCode = append(r.walker.testCode, span)
		}

		r.test(child, attributes, span)
		r.public(child, attributes)
		r.walker.walk(child, receiver)

		r.inTest, attributes = outer, nil
	}
}

func (r *rustWalker) testAttribute(attribute *ts.Node) bool {
	name := r.attributeName(attribute)
	if name != "cfg" {
		return rsTestAttributes[name]
	}

	return !strings.Contains(r.text(attribute), "not(test)") &&
		r.contains(attribute, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
			return node.Type(r.grammar) == identifierNode && r.text(node) == testName
		})
}

// attributeName is the last name of an attribute's path: test for
// #[tokio::test].
func (s rustSyntax) attributeName(attribute *ts.Node) string {
	path := attribute.NamedChild(0).NamedChild(0)
	if path != nil && path.Type(s.grammar) == rsScopedNode {
		path = s.field(path, nameField)
	}

	return s.text(path)
}

func (r *rustWalker) test(item *ts.Node, attributes []*ts.Node, span Decl) {
	runs := false

	for _, attribute := range attributes {
		name := r.attributeName(attribute)
		if name == "ignore" {
			return
		}

		runs = runs || rsTestAttributes[name]
	}

	if !runs || item.Type(r.grammar) != rsFunctionNode {
		return
	}

	name := r.field(item, nameField)
	r.walker.file.Tests = append(r.walker.file.Tests, Test{
		Name:      r.text(name),
		Pos:       r.pos(name),
		StartLine: span.StartLine,
		EndLine:   span.EndLine,
		Calls:     r.testCalls(r.field(item, "body")),
	})
}

// testCalls is testCalls for Rust, whose assertions are macros that hold
// the calls under test as plain tokens.
func (s rustSyntax) testCalls(body *ts.Node) []string {
	calls := make(map[string]bool)

	add := func(call string) {
		if !rsCommonCalls[call] {
			calls[call] = true
		}
	}

	s.contains(body, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		switch node.Type(s.grammar) {
		case tsCallNode:
			if name, method := s.callee(node); name != nil && method {
				add("." + s.text(name))
			} else if name != nil {
				add(s.text(name))
			}
		case rsTokensNode:
			s.tokenCalls(node, add)
		}

		return false
	})

	return slices.Sorted(maps.Keys(calls))
}

// callee returns the last name of a callee and whether it is a method.
func (s rustSyntax) callee(call *ts.Node) (*ts.Node, bool) {
	callee := s.field(call, "function")
	if callee != nil && callee.Type(s.grammar) == "generic_function" {
		callee = s.field(callee, "function")
	}

	if callee == nil {
		return nil, false
	}

	switch callee.Type(s.grammar) {
	case identifierNode:
		return callee, false
	case rsScopedNode:
		return s.field(callee, nameField), false
	case rsFieldExprNode:
		return s.field(callee, "field"), true
	default:
		return nil, false
	}
}

// tokenCalls reports each name that opens a parenthesis in macro tokens,
// with a leading dot for a method.
func (s rustSyntax) tokenCalls(tokens *ts.Node, add func(string)) {
	for index := 1; index < tokens.ChildCount(); index++ {
		name := tokens.Child(index - 1)
		if name.Type(s.grammar) != identifierNode ||
			tokens.Child(index).Type(s.grammar) != rsTokensNode ||
			!strings.HasPrefix(s.text(tokens.Child(index)), "(") {
			continue
		}

		if start := name.StartByte(); s.src[start-1] == '.' {
			add("." + s.text(name))
		} else {
			add(s.text(name))
		}
	}
}

// suppression records #[allow] and #[expect], which silence a lint.
func (r *rustWalker) suppression(attribute *ts.Node) {
	if rsAllow.MatchString(r.text(attribute)) {
		r.walker.comments = append(r.walker.comments, rawComment{
			start:       attribute.StartByte(),
			end:         attribute.EndByte(),
			pos:         r.pos(attribute),
			endLine:     r.endLine(attribute),
			judged:      true,
			suppression: true,
			docstring:   true,
		})
	}
}

// implName is the type an impl block extends without its generics, or
// "Trait for Type", so trait methods never count toward the type's own.
func (s rustSyntax) implName(impl *ts.Node) string {
	name := func(node *ts.Node) string {
		if node.Type(s.grammar) == "generic_type" {
			node = s.field(node, "type")
		}

		if node.Type(s.grammar) == "scoped_type_identifier" {
			node = s.field(node, nameField)
		}

		return s.text(node)
	}

	typ := name(s.field(impl, "type"))
	if trait := s.field(impl, "trait"); trait != nil {
		return name(trait) + " for " + typ
	}

	return typ
}

// sleep records waits for real time. A paused Tokio clock covers Tokio
// sleeps, but not thread::sleep.
func (r *rustWalker) sleep(node *ts.Node, kind string) {
	if kind != tsCallNode {
		return
	}

	name, method := r.callee(node)
	if method || r.text(name) != pythonSleep || rsNoDelay.MatchString(r.text(r.argument(node, 0))) {
		return
	}

	source := string(r.src)
	paused := strings.Contains(source, "start_paused") || strings.Contains(source, "time::pause(")

	if !paused || strings.Contains(r.text(r.field(node, "function")), "thread::") {
		r.walker.sleeps = append(r.walker.sleeps, sleep{pos: r.pos(node)})
	}
}

// handler records a place that drops an Err or replaces it. Syntax
// cannot tell a Result from an Option, so it takes only forms that name the
// error or that a Result produces.
func (r *rustWalker) handler(node *ts.Node, kind string) {
	dropped := false

	switch kind {
	case rsLetNode:
		dropped = r.letDrops(node)
	case tsCallNode:
		dropped = r.callDrops(node)
	case rsArmNode:
		dropped = rsErrPattern.MatchString(r.text(r.field(node, rsPatternField))) &&
			!r.fails(r.field(node, valueField))
	case rsIfNode:
		dropped = r.ifDrops(node)
	}

	if !dropped {
		return
	}

	unit := r.outermostDecl(node)
	if start, ok := r.itemStarts[unit.StartLine]; ok {
		unit.StartLine = start
	}

	r.walker.file.Handlers = append(r.walker.file.Handlers, Handler{
		Pos:       r.pos(node),
		StartLine: r.pos(node).Line,
		EndLine:   r.endLine(node),
		Unit:      unit,
	})
}

func (s rustSyntax) letDrops(let *ts.Node) bool {
	value := s.field(let, valueField)
	if value == nil {
		return false
	}

	if other := s.field(let, rsElseField); other != nil {
		return strings.HasPrefix(s.text(s.field(let, rsPatternField)), "Ok(") && !s.fails(other)
	}

	switch value.Type(s.grammar) {
	case tsCallNode, tsAwaitNode, rsMacroNode:
		return s.text(s.field(let, rsPatternField)) == "_"
	default:
		return false
	}
}

func (s rustSyntax) callDrops(call *ts.Node) bool {
	callee, method := s.callee(call)
	if !method {
		return false
	}

	name, first := s.text(callee), s.argument(call, 0)

	switch {
	case name == "ok":
		return call.Parent().Type(s.grammar) == statementNode
	case rsIterAdapters[name]:
		return s.text(first) == "Result::ok" ||
			first != nil && first.Type(s.grammar) == rsClosureNode &&
				strings.HasSuffix(s.text(first), ".ok()")
	default:
		return rsFallbacks[name] && s.fallbackDrops(call, name, first)
	}
}

func (s rustSyntax) fallbackDrops(call *ts.Node, name string, first *ts.Node) bool {
	// Only a Result passes its closure an argument.
	if name == "unwrap_or_else" && first != nil && first.Type(s.grammar) == rsClosureNode &&
		s.text(s.field(first, "parameters")) != "||" {
		return !s.fails(s.field(first, "body"))
	}

	source := s.field(s.field(call, "function"), valueField)
	if source.Type(s.grammar) != tsCallNode {
		return false
	}

	producer, method := s.callee(source)

	return method && (s.text(producer) == "ok" || s.text(producer) == "parse")
}

func (s rustSyntax) ifDrops(branch *ts.Node) bool {
	condition := s.field(branch, "condition")
	conditions := []*ts.Node{condition}

	if condition.Type(s.grammar) == "let_chain" {
		conditions = s.statements(condition)
	}

	for _, each := range conditions {
		if each.Type(s.grammar) != rsLetCondNode {
			continue
		}

		pattern := s.text(s.field(each, rsPatternField))
		if rsErrPattern.MatchString(pattern) {
			return !s.fails(s.field(branch, "consequence"))
		}

		if strings.HasPrefix(pattern, "Ok(") {
			return !s.fails(s.field(branch, rsElseField))
		}
	}

	return false
}

// fails reports an expression that returns an Err, panics, or exits
// with a failure on every path, as alwaysRaises does for exceptions.
func (s rustSyntax) fails(node *ts.Node) bool {
	if node == nil {
		return false
	}

	switch node.Type(s.grammar) {
	case pyBlockNode:
		return s.blockFails(node)
	case statementNode, rsReturnNode, "try_expression", elseNode, "unsafe_block":
		return node.NamedChildCount() > 0 && s.fails(node.NamedChild(0))
	case rsMacroNode:
		name := s.field(node, "macro")
		if name.Type(s.grammar) == rsScopedNode {
			name = s.field(name, nameField)
		}

		return rsFailingMacros[s.text(name)]
	case tsCallNode:
		return s.callFails(node)
	case rsIfNode:
		return s.fails(s.field(node, "consequence")) && s.fails(s.field(node, rsElseField))
	case rsMatchNode:
		return !slices.ContainsFunc(s.statements(s.field(node, "body")), func(arm *ts.Node) bool {
			return !s.fails(s.field(arm, valueField))
		})
	default:
		return false
	}
}

func (s rustSyntax) blockFails(block *ts.Node) bool {
	for _, statement := range s.statements(block) {
		if s.fails(statement) {
			return true
		}

		if s.contains(statement, func(inner *ts.Node) bool {
			return inner.Type(s.grammar) == rsClosureNode
		}, func(inner *ts.Node) bool {
			kind := inner.Type(s.grammar)

			return kind == rsReturnNode || kind == "break_expression" ||
				kind == "continue_expression"
		}) {
			return false
		}
	}

	return false
}

func (s rustSyntax) callFails(call *ts.Node) bool {
	callee, method := s.callee(call)
	if method {
		return s.fails(s.field(s.field(call, "function"), valueField))
	}

	switch s.text(callee) {
	case "Err":
		return true
	case "Some":
		return s.fails(s.argument(call, 0))
	case "exit":
		return s.text(s.argument(call, 0)) != "0"
	default:
		return false
	}
}

// splitHelpers records private functions and methods of a production
// file that one other function calls once. A child module in another file
// can call them too, so a file that declares one records none.
func (r *rustWalker) splitHelpers(root *ts.Node) {
	helpers, uses := make(map[string]*ts.Node), make(map[string]*ts.Node)

	if r.contains(root, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		switch node.Type(r.grammar) {
		case rsModNode:
			return r.field(node, "body") == nil
		case rsFunctionNode:
			if r.private(node) {
				helpers[r.text(r.field(node, nameField))] = node
			}
		case tsCallNode:
			name, _ := r.callee(node)
			uses[r.text(name)] = node
		}

		return false
	}) {
		return
	}

	for name, helper := range helpers {
		if call := uses[name]; call != nil && occurrences(string(r.src), name) == 2 {
			r.splitHelper(helper, call)
		}
	}

	slices.SortFunc(
		r.walker.file.SplitHelpers,
		func(a, b SplitHelper) int { return a.Pos.Offset - b.Pos.Offset },
	)
}

func (r *rustWalker) private(fn *ts.Node) bool {
	first := fn.NamedChild(0)
	if first.Type(r.grammar) == rsVisibilityNode || r.walker.testCode.hold(r.pos(fn).Line) {
		return false
	}

	owner := fn.Parent().Parent()

	return owner == nil || owner.Type(r.grammar) == rsModNode ||
		owner.Type(r.grammar) == rsImplNode && r.field(owner, "trait") == nil
}

func (r *rustWalker) splitHelper(helper, call *ts.Node) {
	var caller *ts.Node

	for parent := call.Parent(); parent != nil; parent = parent.Parent() {
		if parent.Type(r.grammar) == rsFunctionNode {
			caller = parent
		}
	}

	if caller == nil || caller == helper || r.walker.testCode.hold(r.pos(caller).Line) {
		return
	}

	names, passed := make(map[string]bool), make(map[string]bool)

	r.contains(caller, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if pattern := r.field(node, rsPatternField); pattern != nil {
			r.identifiers(pattern, func(each *ts.Node) { names[r.text(each)] = true })
		}

		return false
	})
	r.identifiers(r.field(call, "arguments"), func(each *ts.Node) {
		if names[r.text(each)] {
			passed[r.text(each)] = true
		}
	})

	r.walker.file.SplitHelpers = append(r.walker.file.SplitHelpers, SplitHelper{
		Pos:        r.pos(r.field(helper, nameField)),
		Helper:     r.outermostDecl(r.field(helper, "body")),
		Caller:     r.outermostDecl(call),
		CallerName: r.text(r.field(caller, nameField)),
		Passed:     len(passed),
	})
}

func (s rustSyntax) members(item *ts.Node) *ts.Node {
	switch item.Type(s.grammar) {
	case rsImplNode, rsTraitNode, rsModNode:
		return s.field(item, "body")
	default:
		return nil
	}
}
