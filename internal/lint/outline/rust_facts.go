package outline

import (
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	rsWhileNode   = "while_expression"
	rsLoopNode    = "loop_expression"
	rsForNode     = "for_expression"
	rsAsyncNode   = "async_block"
	rsLetChain    = "let_chain"
	rsReference   = "reference_expression"
	rsSelfNode    = "self"
	rsMutableNode = "mutable_specifier"
)

var (
	// rsVolatile matches types that other code can change through a shared
	// reference.
	rsVolatile = regexp.MustCompile(
		`Cell\b|Atomic|Mutex|RwLock|Lock\b|Receiver|Sender|Queue|DashMap|Notify|Semaphore|Token\b|Watch`,
	)
	rsBorrowsMutably = regexp.MustCompile(`\bmut\b|_mut\(|lock\(|borrow\(|write\(`)
	rsSomePattern    = regexp.MustCompile(`^(Some|Ok)\(`)
	rsAnyPattern     = regexp.MustCompile(`^(Some|Ok)\((ref )?(mut )?[a-z_]\w*\)$`)
)

// rustRules read Rust, where only a mutable borrow or a shared type changes
// what a variable holds.
type rustRules struct {
	rustConditions

	file *File
}

func (r rustRules) statement(w *factWalker, node *ts.Node) bool {
	switch node.Type(r.grammar) {
	case rsFunctionNode, rsAttributeNode, rsUseNode:
	case rsClosureNode, rsAsyncNode:
		w.later(node, r.field(node, "parameters"), func() { w.children(node) })
	case pyBlockNode:
		w.branch(node, func() { w.block(node) })
	case rsIfNode:
		r.ifExpression(w, node)
	case rsWhileNode, rsLoopNode, rsForNode:
		r.loop(w, node)
	case rsMatchNode:
		r.match(w, node)
	case rsLetNode:
		r.let(w, node)
	case rsLetCondNode:
		w.visit(r.field(node, valueField))
	case tsBinaryNode, tsUnaryNode:
		w.check(node, redundantSubexpression)
	case tsCallNode:
		w.call(node)
	default:
		return false
	}

	return true
}

func (r rustRules) learn(w *factWalker, condition *ts.Node, holds outcome) {
	if condition.Type(r.grammar) != rsLetCondNode {
		return
	}

	pattern := r.field(condition, rsPatternField)
	r.learnPattern(w, r.field(condition, valueField), r.text(pattern), holds)

	if holds {
		w.bind(pattern)
	}
}

func (r rustRules) implied(predicate) []predicate { return nil }

func (r rustRules) decide(facts map[string]fact, key string) (fact, bool) {
	known, ok := facts[key]
	return known, ok
}

func (r rustRules) guard(block *ts.Node, statements []*ts.Node, index int) {
	rustGuards(r).check(block, statements, index)
}

func (r rustRules) argument(arg *ts.Node) (*ts.Node, map[string]bool) {
	if rsSomePattern.MatchString(r.text(arg)) {
		return nil, map[string]bool{"$" + rsIsNone: false, "$" + rsIsErr: false}
	}

	if arg.Type(r.grammar) == rsReference {
		arg = r.field(arg, valueField)
	}

	return arg, nil
}

func (s rustSyntax) arguments(call *ts.Node) (*ts.Node, map[string]*ts.Node) {
	name, method := s.callee(call)
	if name == nil {
		return nil, nil
	}

	args := positional(s.statements(s.field(call, "arguments")))
	if method {
		args[ReceiverSlot] = s.field(name.Parent(), valueField)
	}

	return name, args
}

func (r *rustWalker) followFacts(fn *ts.Node, function *Function) {
	body := r.field(fn, "body")
	if body == nil {
		return
	}

	rules := rustRules{rustConditions{r.rustSyntax, r.volatile}, r.walker.file}
	w := &factWalker{
		syntax: r.syntax, rules: rules, file: r.walker.file, function: function, known: r.known,
		productionCode: !r.walker.file.Test && !r.inTest,
		settled:        make(map[string]bool), facts: make(map[string]fact),
	}

	for _, param := range r.statements(r.field(fn, "parameters")) {
		name, typ := r.text(r.field(param, rsPatternField)), r.text(r.field(param, "type"))
		if param.Type(r.grammar) == rsSelfParam {
			name, typ = rsSelfNode, r.text(param)
		}

		if rsVolatile.MatchString(typ) {
			r.volatile[name] = true
			defer delete(r.volatile, name)
		}

		w.settled[name] = !strings.Contains(typ, "mut ") &&
			!r.hasChild(param, rsMutableNode)
		w.facts[paramPrefix+name] = fact{roots: []string{name}}
	}

	w.visit(body)
}

// begin finds the fields whose type lets a shared reference change them.
func (r *rustWalker) begin(root *ts.Node) {
	r.walker.file.begin()

	r.contains(root, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if node.Type(r.grammar) == "field_declaration" &&
			rsVolatile.MatchString(r.text(r.field(node, "type"))) {
			r.volatile[r.text(r.field(node, nameField))] = true
		}

		return false
	})
}

func (s syntax) hasChild(node *ts.Node, kind string) bool {
	for index := range node.ChildCount() {
		if node.Child(index).Type(s.grammar) == kind {
			return true
		}
	}

	return false
}

func (r rustRules) ifExpression(w *factWalker, node *ts.Node) {
	condition := w.field(node, conditionField)
	consequence, alternative := w.field(node, "consequence"), w.field(node, rsElseField)

	w.check(condition, redundantCondition)
	w.given(condition, met, consequence)
	w.given(condition, unmet, alternative)

	if r.leaves(consequence) {
		w.learn(condition, unmet)
	} else if alternative != nil && r.leaves(alternative.NamedChild(0)) {
		w.learn(condition, met)
	}
}

// leaves reports whether block always ends its function or loop pass.
func (r rustRules) leaves(block *ts.Node) bool {
	statements := r.statements(block)
	if len(statements) == 0 {
		return false
	}

	last := statements[len(statements)-1]
	if last.Type(r.grammar) == rsExprNode {
		last = last.NamedChild(0)
	}

	switch last.Type(r.grammar) {
	case rsReturnNode, "break_expression", "continue_expression":
		return true
	default:
		return false
	}
}

func (r rustRules) loop(w *factWalker, node *ts.Node) {
	// A later pass sees what an earlier one changed.
	w.disturb(node)

	condition, body := w.field(node, conditionField), w.field(node, "body")
	if condition != nil {
		w.check(condition, redundantCondition)
	}

	w.visit(w.field(node, valueField))
	w.branch(body, func() {
		w.bind(w.field(node, rsPatternField))

		if condition != nil {
			w.learn(condition, met)
		}

		w.visit(body)
	})
}

func (r rustRules) match(w *factWalker, node *ts.Node) {
	value := w.field(node, valueField)
	w.visit(value)

	for _, arm := range w.statements(w.field(node, "body")) {
		w.branch(arm, func() {
			pattern := w.field(arm, rsPatternField)
			guard := w.field(pattern, conditionField)

			text := w.text(pattern)
			if guard != nil {
				text = strings.TrimSpace(string(w.src[pattern.StartByte():guard.StartByte()]))
				text = strings.TrimSpace(strings.TrimSuffix(text, "if"))
			}

			r.learnPattern(w, value, text, met)
			w.bind(pattern)

			if guard != nil {
				w.check(guard, redundantCondition)
				w.learn(guard, met)
			}

			w.visit(w.field(arm, valueField))
		})
	}
}

func (r rustRules) let(w *factWalker, node *ts.Node) {
	pattern, value := w.field(node, rsPatternField), w.field(node, valueField)
	w.visit(value)
	w.visit(w.field(node, rsElseField))
	r.learnPattern(w, value, w.text(pattern), met)
	w.bind(pattern)

	if pattern.Type(w.grammar) == identifierNode {
		w.settled[w.text(pattern)] = value != nil && !w.hasChild(node, rsMutableNode) &&
			!rsBorrowsMutably.MatchString(w.text(value))
	}
}

func (r rustRules) change(w *factWalker, node *ts.Node) {
	switch node.Type(w.grammar) {
	case tsAssignNode, "compound_assignment_expr":
		w.forget(r.root(w.field(node, "left")))
	case rsReference:
		if w.hasChild(node, rsMutableNode) {
			w.forget(r.root(w.field(node, valueField)))
		}
	case rsTokensNode:
		for _, word := range rsWord.FindAllString(w.text(node), -1) {
			w.disturbVariable(word)
		}
	case tsCallNode:
		if name, method := r.callee(node); method && !rsPureMethods[w.text(name)] {
			w.disturbVariable(r.root(name.Parent()))
		}

		for _, arg := range w.statements(w.field(node, "arguments")) {
			switch arg.Type(w.grammar) {
			case identifierNode, rsFieldExprNode, rsSelfNode:
				w.disturbVariable(r.root(arg))
			}
		}
	}
}

// root is the variable that starts a path such as a.b[0].c.
func (s rustSyntax) root(node *ts.Node) string {
	for node != nil {
		switch node.Type(s.grammar) {
		case rsFieldExprNode:
			node = s.field(node, valueField)
		case tsCallNode:
			node = s.field(node, "function")
		case identifierNode, rsSelfNode:
			return s.text(node)
		default:
			node = node.NamedChild(0)
		}
	}

	return ""
}

func (r rustRules) learnPattern(w *factWalker, value *ts.Node, pattern string, holds outcome) {
	roots, ok := r.pure(value)
	if !ok || value.Type(w.grammar) == tsCallNode && !strings.HasPrefix(w.text(value), "self.") {
		return
	}

	some := rsSomePattern.MatchString(pattern)
	if !some && pattern != rsNone || some && holds == unmet && !rsAnyPattern.MatchString(pattern) {
		return
	}

	method := rsIsNone
	if strings.HasPrefix(pattern, "Ok") {
		method = rsIsErr
	}

	path := strings.TrimLeft(w.oneLine(value), "&*")
	w.facts[path+method] = fact{
		holds: outcome(some) != holds,
		roots: roots,
		line:  w.pos(value).Line,
	}
}

const (
	rsNone    = "None"
	rsSome    = "Some"
	rsLength  = ".len()"
	rsIsEmpty = ".is_empty()"
	rsIsNone  = ".is_none()"
	rsIsErr   = ".is_err()"
)

var (
	// rsPureMethods read a value and return the same answer until it changes.
	rsPureMethods = setOf(
		"is_empty is_none is_some is_ok is_err len contains contains_key starts_with ends_with " +
			"as_str as_deref as_ref as_bytes is_finite is_nan is_infinite is_positive is_negative " +
			"abs trim eq_ignore_ascii_case is_ascii first last get copied cloned clone to_owned",
	)
	rsInteger     = regexp.MustCompile(`^-?\d[\d_]*([iu](8|16|32|64|128|size))?$`)
	rsOpposites   = map[string]string{"!=": " == ", ">=": " < ", "<=": " > "}
	rsComparisons = setOf("== < >")
	rsLiterals    = setOf(
		"scoped_identifier integer_literal float_literal boolean_literal char_literal string_literal",
	)
)

type rustConditions struct {
	rustSyntax

	// volatile names variables and fields that shared references can change.
	volatile map[string]bool
}

func (s rustConditions) logic(node *ts.Node) (string, []*ts.Node) {
	switch node.Type(s.grammar) {
	case tsParenNode:
		return group, []*ts.Node{node.NamedChild(0)}
	case tsUnaryNode:
		if strings.HasPrefix(s.text(node), negate) {
			return negate, []*ts.Node{node.NamedChild(0)}
		}
	case tsBinaryNode:
		if operator := s.text(s.field(node, "operator")); operator == allOf || operator == anyOf {
			return operator, []*ts.Node{s.field(node, "left"), s.field(node, "right")}
		}
	case rsLetChain:
		return allOf, s.statements(node)
	}

	return "", nil
}

// predicate names a condition that keeps its value until a root changes.
func (s rustConditions) predicate(node *ts.Node) (predicate, bool) {
	roots, ok := s.pure(node)
	if !ok || len(roots) == 0 {
		return predicate{}, false
	}

	found := predicate{key: s.oneLine(node), holds: met, roots: roots, node: node}

	switch node.Type(s.grammar) {
	case tsBinaryNode:
		left, right := s.oneLine(s.field(node, "left")), s.oneLine(s.field(node, "right"))

		key, holds, ok := comparison(left, s.text(s.field(node, "operator")), right)
		if !ok {
			return predicate{}, false
		}

		found.key, found.holds = key, holds
	case tsCallNode:
		for yes, no := range map[string]string{".is_some()": rsIsNone, ".is_ok()": rsIsErr} {
			if value, ok := strings.CutSuffix(found.key, yes); ok {
				found.key, found.holds = value+no, false
			}
		}
	case identifierNode, rsFieldExprNode:
	default:
		return predicate{}, false
	}

	return found, true
}

// comparison gives equal comparisons one key. Without types only an integer
// literal or a length shows that no side is NaN, so that !(a < b) is a >= b.
func comparison(left, operator, right string) (string, outcome, bool) {
	if key, holds, ok := emptyComparison(left, operator, right); ok {
		return key, holds, true
	}

	opposite, ok := rsOpposites[operator]
	if !ok {
		return left + " " + operator + " " + right, true, rsComparisons[operator]
	}

	if operator != "!=" && !rsInteger.MatchString(right) &&
		!strings.HasSuffix(left, rsLength) && !strings.HasSuffix(right, rsLength) {
		return left + " " + operator + " " + right, true, true
	}

	return left + opposite + right, false, true
}

func emptyComparison(left, operator, right string) (string, outcome, bool) {
	equal := outcome(operator == "==")

	if operator == "==" || operator == "!=" {
		switch right {
		case `""`:
			return left + rsIsEmpty, equal, true
		case rsNone:
			return left + rsIsNone, equal, true
		}
	}

	value, length := strings.CutSuffix(left, rsLength)
	if !length {
		return "", false, false
	}

	switch operator + right {
	case "==0", "<=0", "<1":
		return value + rsIsEmpty, true, true
	case "!=0", ">0", ">=1":
		return value + rsIsEmpty, false, true
	default:
		return "", false, false
	}
}

// pure returns the variables that decide the value of node, unless something
// else can change it.
func (s rustConditions) pure(node *ts.Node) ([]string, bool) {
	if node == nil {
		return nil, false
	}

	switch kind := node.Type(s.grammar); kind {
	case identifierNode, rsSelfNode:
		name := s.text(node)

		return []string{name}, !s.volatile[name]
	case rsFieldExprNode:
		roots, ok := s.pure(s.field(node, valueField))

		return roots, ok && !s.volatile[s.text(s.field(node, "field"))]
	case tsCallNode:
		name, method := s.callee(node)
		if !method || !rsPureMethods[s.text(name)] {
			return nil, false
		}

		return s.pureAll(append(
			[]*ts.Node{s.field(name.Parent(), valueField)},
			s.statements(s.field(node, "arguments"))...,
		))
	case "type_cast_expression":
		return s.pure(node.NamedChild(0))
	case tsParenNode, tsUnaryNode, tsBinaryNode, rsReference:
		if s.hasChild(node, rsMutableNode) {
			return nil, false
		}

		return s.pureAll(s.namedChildren(node))
	default:
		return nil, rsLiterals[kind]
	}
}

func (s rustConditions) pureAll(nodes []*ts.Node) ([]string, bool) {
	var roots []string

	for _, node := range nodes {
		found, ok := s.pure(node)
		if !ok {
			return nil, false
		}

		for _, root := range found {
			if !slices.Contains(roots, root) {
				roots = append(roots, root)
			}
		}
	}

	return roots, true
}
