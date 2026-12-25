package outline

import (
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	tsIsNull      = " === null"
	tsIsUndefined = " === undefined"
	tsIsNullish   = " == null"
	pyIsNone      = " is None"
	tsEquals      = " === "
	pyEquals      = " == "
	pyLen         = "len("
)

var (
	scValues = setOf("number integer float string true false null undefined none")
	scTests  = setOf("binary_expression comparison_operator call_expression call " +
		"member_expression attribute identifier subscript subscript_expression this")
	scJumps = setOf(
		"return_statement throw_statement raise_statement break_statement continue_statement",
	)
	// scSizes tells for each test of a length whether there are elements.
	scSizes = map[string]outcome{
		"==0": unmet, "<1": unmet, "<=0": unmet, "!==0": met, "!=0": met, ">0": met, ">=1": met,
	}
	scOpposites = map[string]string{tsDiffers: tsSame, "!=": "==", "is not": "is", "not in": "in"}
	scCompares  = setOf("=== == is in < > <= >=")
	scSameTests = map[string]string{
		"== None": pyIsNone, "== null": tsIsNullish, "== undefined": tsIsNullish,
	}
	scBlocks        = setOf("statement_block block")
	scChoices       = setOf("ternary_expression conditional_expression")
	scIndexed       = setOf("subscript subscript_expression tuple")
	scPureOperators = setOf("parenthesized_expression unary_expression binary_expression " +
		"comparison_operator unary_operator binary_operator")
	scLoops = setOf("while_statement do_statement for_statement for_in_statement")
	scCases = setOf(
		"switch_case switch_default case_clause except_clause except_group_clause catch_clause",
	)
	scOperators = setOf(
		"binary_expression boolean_operator comparison_operator not_operator unary_expression",
	)
	scBinds = setOf("assignment_expression augmented_assignment_expression assignment " +
		"augmented_assignment update_expression named_expression for_in_clause")
	scWaits = setOf("await_expression await yield_expression yield")
	scQuiet = setOf("type_annotation type type_arguments comment import_statement " +
		"import_from_statement interface_declaration type_alias_declaration decorator")
)

// scriptRules read TypeScript or Python, where any call can change what a
// variable refers to, but only an assignment gives it another value.
type scriptRules struct {
	scriptSyntax

	walker *scriptWalker
}

func (s *scriptWalker) follow(root *ts.Node) {
	w := &factWalker{
		syntax: s.syntax, rules: scriptRules{s.scriptSyntax, s}, file: s.file, known: s.known,
		productionCode: !s.file.Test,
		settled:        make(map[string]bool), facts: make(map[string]fact),
	}

	w.block(root)
}

func (r scriptRules) statement(w *factWalker, node *ts.Node) bool {
	kind := node.Type(r.grammar)

	switch {
	case scQuiet[kind]:
	case scFunctions[kind]:
		r.nested(w, node, kind)
	case scBlocks[kind]:
		w.branch(node, func() { w.block(node) })
	case scLoops[kind]:
		r.loop(w, node)
	case scCases[kind]:
		w.branch(node, func() {
			w.bind(r.field(node, "alternative"))
			w.bind(r.field(node, "parameter"))
			w.children(node)
		})
	case scChoices[kind]:
		r.choice(w, node, kind)
	case kind == tsDeclaratorNode:
		w.visit(r.field(node, valueField))
		r.rebind(w, r.field(node, nameField))
	case scOperators[kind]:
		r.value(w, node)
	case scCalls[kind]:
		w.argumentFacts(node)
		w.children(node)
		r.change(w, node)
	case kind == "assert_statement":
		w.children(node)
		w.learn(node.NamedChild(0), met)
	default:
		return r.ifStatement(w, node, kind)
	}

	return true
}

// nested follows a function that node declares. JavaScript can call a
// function declaration before it reaches it.
func (r scriptRules) nested(w *factWalker, node *ts.Node, kind string) {
	parameters := r.field(node, "parameters")
	if parameters == nil {
		parameters = r.field(node, "parameter")
	}

	w.later(node, parameters, func() {
		outer := w.function
		defer func() { w.function = outer }()

		if kind == tsFuncDeclNode || kind == tsMethodNode {
			clear(w.facts)
		}

		w.function = r.walker.functions[node.StartByte()]
		names := []string{tsThisNode, ReceiverSlot}

		if w.function != nil {
			for _, param := range w.function.Params {
				names = append(names, param.Name)
			}
		}

		for _, name := range names {
			w.settled[name] = !r.walker.assigned[name]
			w.facts[paramPrefix+name] = fact{roots: []string{name}}
			w.facts[contentPrefix+name] = fact{roots: []string{name}, content: true}
		}

		body := r.field(node, "body")
		if scBlocks[body.Type(r.grammar)] {
			w.block(body)
		} else {
			w.visit(body)
		}
	})
}

func (r scriptRules) rebind(w *factWalker, pattern *ts.Node) {
	for _, name := range r.boundNames(pattern) {
		w.forget(name)
		w.settled[name] = !r.walker.assigned[name]
	}
}

func (r scriptRules) ifStatement(w *factWalker, node *ts.Node, kind string) bool {
	if kind != ifNode {
		return false
	}

	arms, conditions := r.arms(node)

	w.check(conditions[0], redundantCondition)

	for index, arm := range arms {
		w.branch(arm, func() {
			for _, earlier := range conditions[:min(index, len(conditions))] {
				w.learn(earlier, unmet)
			}

			if index < len(conditions) {
				if index > 0 {
					w.check(conditions[index], redundantCondition)
				}

				w.learn(conditions[index], met)
			}

			w.visit(arm)
		})
	}

	for index, condition := range conditions {
		if !r.leaves(arms[index]) {
			break
		}

		w.learn(condition, unmet)
	}

	if len(conditions) == 1 && len(arms) > 1 && r.leaves(arms[1]) && !r.leaves(arms[0]) {
		w.learn(conditions[0], met)
	}

	return true
}

// arms returns the code of each branch, and the condition of each but else.
func (r scriptRules) arms(node *ts.Node) ([]*ts.Node, []*ts.Node) {
	arms := []*ts.Node{r.field(node, "consequence")}
	conditions := []*ts.Node{r.field(node, conditionField)}

	for _, child := range r.namedChildren(node) {
		switch child.Type(r.grammar) {
		case pyElifNode:
			arms = append(arms, r.field(child, "consequence"))
			conditions = append(conditions, r.field(child, conditionField))
		case elseNode:
			arms = append(arms, r.elseBody(child))
		}
	}

	return arms, conditions
}

func (r scriptRules) elseBody(clause *ts.Node) *ts.Node {
	if body := r.field(clause, "body"); body != nil {
		return body
	}

	return clause.NamedChild(clause.NamedChildCount() - 1)
}

// leaves reports whether node always ends its function or loop pass.
func (r scriptRules) leaves(node *ts.Node) bool {
	kind := node.Type(r.grammar)
	if scBlocks[kind] {
		statements := r.statements(node)
		return len(statements) > 0 && r.leaves(statements[len(statements)-1])
	}

	return scJumps[kind]
}

func (r scriptRules) loop(w *factWalker, node *ts.Node) {
	w.visit(r.field(node, "initializer"))
	w.visit(r.field(node, "right"))
	// A later pass sees what an earlier one changed.
	w.disturb(node)

	condition, body := r.field(node, conditionField), r.field(node, "body")
	if condition != nil && node.Type(r.grammar) == "do_statement" {
		condition = nil
	}

	if condition != nil {
		w.check(condition, redundantCondition)
	}

	w.branch(body, func() {
		r.rebind(w, r.field(node, "left"))

		if condition != nil {
			w.learn(condition, met)
		}

		w.visit(body)
	})

	for _, child := range w.namedChildren(node) {
		if child.Type(r.grammar) == elseNode {
			w.visit(r.elseBody(child))
		}
	}
}

func (r scriptRules) choice(w *factWalker, node *ts.Node, kind string) {
	condition, yes, no := r.field(node, conditionField), r.field(node, "consequence"),
		r.field(node, "alternative")

	if kind == pyTernaryNode {
		parts := r.namedChildren(node)
		yes, condition, no = parts[0], parts[1], parts[len(parts)-1]
	}

	w.check(condition, redundantCondition)
	w.given(condition, met, yes)
	w.given(condition, unmet, no)
}

// value follows an operator whose result is a value. Its last operand is a
// value then, not a condition.
func (r scriptRules) value(w *factWalker, node *ts.Node) {
	operator, parts := r.logic(node)

	switch {
	case operator == allOf || operator == anyOf:
		last := parts[len(parts)-1]

		w.operands(operator, parts, func(part *ts.Node) {
			if part == last {
				w.visit(part)
			} else {
				w.check(part, redundantSubexpression)
			}
		})
	case operator == negate:
		w.check(node, redundantSubexpression)
	case node.Type(r.grammar) == tsBinaryNode && r.text(r.field(node, "operator")) == "??":
		left := r.field(node, "left")
		if found, ok := r.predicate(left); ok && len(found.roots) > 0 {
			w.judge(predicate{
				key: r.path(left) + tsIsNullish, holds: met, roots: found.roots, node: node,
				content: found.content,
			}, redundantSubexpression)
		}

		w.children(node)
	default:
		if found, ok := r.predicate(node); ok {
			w.judge(found, redundantSubexpression)
		}

		w.children(node)
	}
}

func (r scriptRules) logic(node *ts.Node) (string, []*ts.Node) {
	switch node.Type(r.grammar) {
	case tsParenNode:
		return group, []*ts.Node{node.NamedChild(0)}
	case pyNotNode:
		return negate, []*ts.Node{node.NamedChild(0)}
	case tsUnaryNode:
		if strings.HasPrefix(r.text(node), negate) {
			return negate, []*ts.Node{node.NamedChild(0)}
		}
	case tsBinaryNode, pyBoolNode:
		parts := []*ts.Node{r.field(node, "left"), r.field(node, "right")}

		switch r.text(r.field(node, "operator")) {
		case allOf, "and":
			return allOf, parts
		case anyOf, "or":
			return anyOf, parts
		}
	}

	return "", nil
}

func (r scriptRules) learn(*factWalker, *ts.Node, outcome) {}

func (r scriptRules) path(node *ts.Node) string {
	return r.oneLine(node)
}

func (r scriptRules) predicate(node *ts.Node) (predicate, bool) {
	kind := node.Type(r.grammar)
	if !scTests[kind] {
		return predicate{}, false
	}

	roots, content, ok := r.pure(node)
	if !ok || len(roots) == 0 {
		return predicate{}, false
	}

	found := predicate{
		key: r.path(node), holds: met, roots: roots, node: node,
		// An empty Python list is false, so a call can change the answer.
		content: content || r.language == Python && kind == identifierNode,
	}

	switch {
	case kind == tsBinaryNode || kind == pyCompareNode:
		// Python can chain comparisons.
		if last := node.NamedChildCount() - 1; last == 1 {
			return r.comparison(found, node, content)
		}
	case kind == pyCallNode && strings.HasPrefix(found.key, pyLen):
		found.key = strings.TrimSuffix(strings.TrimPrefix(found.key, pyLen), ")")
	}

	return found, true
}

// comparison gives equal comparisons one key.
func (r scriptRules) comparison(found predicate, node *ts.Node, content bool) (predicate, bool) {
	first, second := node.NamedChild(0), node.NamedChild(1)
	left, right := r.path(first), quoted(r.path(second))
	operator := strings.Join(strings.Fields(
		string(r.src[first.EndByte():second.StartByte()])), " ")

	if size, sized := listSize(left); sized {
		if some, known := scSizes[strings.Replace(operator, tsSame, "==", 1)+right]; known {
			found.key, found.holds, found.content = size, some, true
			return found, true
		}
	}

	if positive := scOpposites[operator]; positive != "" {
		operator, found.holds = positive, unmet
	}

	if !scCompares[operator] {
		return predicate{}, false
	}

	found.content = content || r.language == Python &&
		(operator == "in" || operator == "==" && !scConstant.MatchString(right))

	if value, typed := strings.CutPrefix(left, "typeof "); typed && right == `"undefined"` {
		left, right = value, undefinedValue
	}

	found.key = left + " " + operator + " " + right
	if same := scSameTests[operator+" "+right]; same != "" {
		found.key = left + same
	}

	return found, true
}

// listSize returns the key for a list with elements when text is its length.
func listSize(text string) (string, bool) {
	if list, ok := strings.CutPrefix(text, pyLen); ok {
		return strings.CutSuffix(list, ")")
	}

	return text, strings.HasSuffix(text, ".length") || strings.HasSuffix(text, ".size")
}

// implied returns what a predicate about one path proves about that path.
func (r scriptRules) implied(found predicate) []predicate {
	also := func(key string, holds outcome, content bool) predicate {
		return predicate{key: key, holds: holds, roots: found.roots, content: content}
	}

	if r.language == Python {
		return r.impliedPython(found, also)
	}

	base := found.key

	for _, suffix := range []string{tsIsNull, tsIsUndefined, tsIsNullish} {
		path, ok := strings.CutSuffix(found.key, suffix)
		if !ok {
			continue
		}

		if found.holds == met {
			return []predicate{
				also(path+tsIsNullish, met, found.content), also(path, unmet, found.content),
			}
		}

		if suffix != tsIsNullish {
			return nil
		}

		base = path
	}

	if base == found.key {
		if found.holds == unmet {
			return nil
		}

		if path, value, equal := strings.Cut(
			base,
			tsEquals,
		); equal &&
			scConstant.MatchString(value) {
			base = path
		}

		if !rsPlainPath.MatchString(base) {
			return nil
		}
	}

	facts := []predicate{
		also(base+tsIsNull, unmet, found.content), also(base+tsIsUndefined, unmet, found.content),
		also(base+tsIsNullish, unmet, found.content),
	}

	if path, ok := strings.CutSuffix(base, ".length"); ok {
		facts = append(facts, also(path+tsIsNullish, unmet, found.content))
	}

	return facts
}

func (r scriptRules) impliedPython(
	found predicate, also func(string, outcome, bool) predicate,
) []predicate {
	if path, ok := strings.CutSuffix(found.key, pyIsNone); ok {
		if found.holds == met {
			return []predicate{also(path, unmet, true)}
		}

		return nil
	}

	if found.holds == unmet {
		return nil
	}

	path, value, equal := strings.Cut(found.key, pyEquals)
	if equal && !scConstant.MatchString(value) || !rsPlainPath.MatchString(path) {
		return nil
	}

	return []predicate{also(path+pyIsNone, unmet, strings.Contains(path, "."))}
}

// decide also knows that a value equal to one constant differs from others.
func (r scriptRules) decide(facts map[string]fact, key string) (fact, bool) {
	if known, ok := facts[key]; ok {
		return known, true
	}

	equals := tsEquals
	if r.language == Python {
		equals = pyEquals
	}

	path, value, ok := strings.Cut(key, equals)
	if !ok || !scLiteral(value) {
		return fact{}, false
	}

	for other, known := range facts {
		if rest, same := strings.CutPrefix(other, path+equals); same && known.holds == met &&
			scLiteral(rest) {
			known.holds = unmet
			return known, true
		}
	}

	return fact{}, false
}

// scLiteral reports a string or whole number, which equals no other one.
func scLiteral(value string) bool {
	return value != "" && (value[0] == '"' || rsInteger.MatchString(value))
}

// pure returns the variables that decide the value of node, and whether it
// also depends on what they refer to.
func (r scriptRules) pure(node *ts.Node) ([]string, bool, bool) {
	kind := node.Type(r.grammar)

	switch {
	case kind == identifierNode && r.text(node) == undefinedValue, scValues[kind],
		kind == scTypeName:
		return nil, false, !strings.Contains(r.text(node), "{")
	case kind == identifierNode, kind == tsThisNode:
		name := r.text(node)
		return []string{name}, false, !r.walker.shared[name]
	case kind == tsMemberNode, kind == pyAttributeNode:
		roots, _, ok := r.pure(node.NamedChild(0))
		return roots, true, ok
	case scIndexed[kind]:
		roots, _, ok := r.pureAll(r.statements(node), node.NamedChild(0))
		return roots, true, ok
	case kind == tsCallNode, kind == pyCallNode:
		return r.pureCall(node)
	case scPureOperators[kind]:
		return r.pureAll(r.namedChildren(node), nil)
	default:
		return nil, false, false
	}
}

func (r scriptRules) pureCall(node *ts.Node) ([]string, bool, bool) {
	name, method := r.callee(node)
	if name == nil || !scPure[r.text(name)] {
		return nil, false, false
	}

	parts := r.statements(r.field(node, argumentsField))
	if object := name.Parent().NamedChild(0); method && !scBuiltins[r.text(object)] {
		parts = append([]*ts.Node{object}, parts...)
	}

	roots, content, ok := r.pureAll(parts, nil)

	// The type of a value stays; its elements do not.
	return roots, content || method || r.text(name)+"(" == pyLen, ok
}

var scBuiltins = setOf("Array Number Object Boolean String")

func (r scriptRules) pureAll(nodes []*ts.Node, first *ts.Node) ([]string, bool, bool) {
	var (
		roots   []string
		content bool
	)

	if first != nil && len(nodes) > 0 && nodes[0] != first {
		nodes = append([]*ts.Node{first}, nodes...)
	}

	for _, node := range nodes {
		found, inside, ok := r.pure(node)
		if !ok {
			return nil, false, false
		}

		content = content || inside

		for _, root := range found {
			if !slices.Contains(roots, root) {
				roots = append(roots, root)
			}
		}
	}

	return roots, content, true
}

func (r scriptRules) change(w *factWalker, node *ts.Node) {
	kind := node.Type(r.grammar)

	switch {
	case scBinds[kind]:
		names := r.boundNames(r.target(node))
		for _, name := range names {
			w.forget(name)
		}

		if len(names) == 0 {
			w.changeContent()
		}
	case kind == "as_pattern_target", kind == "delete_statement":
		w.changeContent()

		for _, name := range r.boundNames(node) {
			w.forget(name)
		}
	case scWaits[kind]:
		w.changeContent()
	case kind == scOpening, kind == scSelfClosing:
		// An element only describes its component.
	case scCalls[kind]:
		if name, _ := r.callee(node); name == nil || !scPure[r.text(name)] {
			w.changeContent()
		}
	}
}

// target returns what an assignment, an update or a loop gives a value.
func (s scriptSyntax) target(node *ts.Node) *ts.Node {
	for _, field := range []string{"left", "argument", nameField} {
		if target := s.field(node, field); target != nil {
			return target
		}
	}

	return nil
}

func (r scriptRules) guard(block *ts.Node, statements []*ts.Node, index int) {
	scriptGuards{r.scriptSyntax, r}.check(block, statements, index)
}

func (r scriptRules) argument(arg *ts.Node) (*ts.Node, map[string]bool) {
	return arg, nil
}

func (r scriptRules) root(node *ts.Node) string {
	for node != nil {
		switch node.Type(r.grammar) {
		case identifierNode, tsThisNode, scShorthand:
			return r.text(node)
		}

		node = node.NamedChild(0)
	}

	return ""
}
