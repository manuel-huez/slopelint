package outline

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	redundantCondition     = "redundant_condition"
	redundantSubexpression = "redundant_subexpression"

	rsWhileNode   = "while_expression"
	rsLoopNode    = "loop_expression"
	rsForNode     = "for_expression"
	rsAsyncNode   = "async_block"
	rsLetChain    = "let_chain"
	rsReference   = "reference_expression"
	rsSelfNode    = "self"
	rsMutableNode = "mutable_specifier"

	conditionField = "condition"
	// rsParamPrefix marks a parameter that still has the caller's value.
	rsParamPrefix = "param "
	// RustSelf is the index of self among the parameters.
	RustSelf = -1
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

func setOf(words string) map[string]bool {
	set := make(map[string]bool)
	for word := range strings.FieldsSeq(words) {
		set[word] = true
	}

	return set
}

// RustCondition is one condition about a parameter that still has the
// caller's value. In Key, $ stands for the parameter.
type RustCondition struct {
	// Param is an index into Params, or RustSelf.
	Param int
	Key   string
	// Holds is the value of Key that makes the condition true.
	Holds bool
	// Kind is the rule that a decided condition breaks.
	Kind string
	Text string
	Pos  Pos
}

// rustFact is what earlier code proves about a predicate.
type rustFact struct {
	holds outcome
	roots []string
	line  int
}

// factWalker follows one function in execution order. A fact ends when its
// variable changes or a new binding hides the name.
type factWalker struct {
	rustConditions

	rust           *rustWalker
	function       *RustFunction
	productionCode bool
	// settled variables cannot change: not mut and no mutable borrow.
	settled map[string]bool
	facts   map[string]rustFact
}

func (r *rustWalker) followFacts(fn *ts.Node, function *RustFunction) {
	body := r.field(fn, "body")
	if body == nil {
		return
	}

	w := &factWalker{
		rustConditions: rustConditions{r.rustSyntax, r.volatile}, rust: r, function: function,
		productionCode: !r.walker.file.Test && !r.inTest,
		settled:        make(map[string]bool), facts: make(map[string]rustFact),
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
		w.facts[rsParamPrefix+name] = rustFact{roots: []string{name}}
	}

	w.visit(body)
}

// begin finds the fields whose type lets a shared reference change them.
func (r *rustWalker) begin(root *ts.Node) {
	r.walker.file.Uses = newUses()
	r.walker.file.RustTypes, r.walker.file.Words = newRustTypes(), newRustWords()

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

func (w *factWalker) visit(node *ts.Node) {
	if node == nil {
		return
	}

	switch kind := node.Type(w.grammar); kind {
	case rsFunctionNode, rsAttributeNode, rsUseNode:
		return
	case rsClosureNode, rsAsyncNode:
		// The code can run later, after its variables change.
		w.branch(node, func() {
			w.disturb(node)
			maps.DeleteFunc(w.facts, func(_ string, fact rustFact) bool {
				return slices.ContainsFunc(
					fact.roots,
					func(root string) bool { return !w.settled[root] },
				)
			})
			w.bind(w.field(node, "parameters"))
			w.children(node)
		})
	case pyBlockNode:
		w.branch(node, func() { w.block(node) })
	case rsIfNode:
		w.ifExpression(node)
	case rsWhileNode, rsLoopNode, rsForNode:
		w.loop(node)
	case rsMatchNode:
		w.match(node)
	case rsLetNode:
		w.let(node)
	case tsBinaryNode, tsUnaryNode:
		w.check(node, redundantSubexpression)
	case tsCallNode:
		w.argumentFacts(node)
		w.children(node)
		w.disturb(node)
	default:
		w.children(node)
		w.disturbOne(node)
	}
}

func (w *factWalker) children(node *ts.Node) {
	for _, child := range w.namedChildren(node) {
		w.visit(child)
	}
}

// branch runs do on node with its own copy of the facts. What node changes
// also ends the facts of the code after it.
func (w *factWalker) branch(node *ts.Node, do func()) {
	if node == nil {
		return
	}

	outer, settled := w.facts, w.settled
	w.facts, w.settled = maps.Clone(outer), maps.Clone(settled)

	do()

	w.facts, w.settled = outer, settled
	w.disturb(node)
}

func (w *factWalker) block(node *ts.Node) {
	statements := w.statements(node)
	for index, statement := range statements {
		if w.productionCode {
			rustGuards{w.rustConditions, w.rust.smell}.check(node, statements, index)
		}

		w.visit(statement)
	}
}

func (w *factWalker) ifExpression(node *ts.Node) {
	condition := w.field(node, conditionField)
	consequence, alternative := w.field(node, "consequence"), w.field(node, rsElseField)

	w.check(condition, redundantCondition)
	w.branch(consequence, func() {
		w.learn(condition, met)
		w.visit(consequence)
	})
	w.branch(alternative, func() {
		w.learn(condition, unmet)
		w.visit(alternative)
	})

	if w.leaves(consequence) {
		w.learn(condition, unmet)
	} else if alternative != nil && w.leaves(alternative.NamedChild(0)) {
		w.learn(condition, met)
	}
}

// leaves reports whether block always ends its function or loop pass.
func (w *factWalker) leaves(block *ts.Node) bool {
	statements := w.statements(block)
	if len(statements) == 0 {
		return false
	}

	last := statements[len(statements)-1]
	if last.Type(w.grammar) == rsExprNode {
		last = last.NamedChild(0)
	}

	switch last.Type(w.grammar) {
	case rsReturnNode, "break_expression", "continue_expression":
		return true
	default:
		return false
	}
}

func (w *factWalker) loop(node *ts.Node) {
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

func (w *factWalker) match(node *ts.Node) {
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

			w.learnPattern(value, text, met)
			w.bind(pattern)

			if guard != nil {
				w.check(guard, redundantCondition)
				w.learn(guard, met)
			}

			w.visit(w.field(arm, valueField))
		})
	}
}

func (w *factWalker) let(node *ts.Node) {
	pattern, value := w.field(node, rsPatternField), w.field(node, valueField)
	w.visit(value)
	w.visit(w.field(node, rsElseField))
	w.learnPattern(value, w.text(pattern), met)
	w.bind(pattern)

	if pattern.Type(w.grammar) == identifierNode {
		w.settled[w.text(pattern)] = value != nil && !w.hasChild(node, rsMutableNode) &&
			!rsBorrowsMutably.MatchString(w.text(value))
	}
}

// bind ends the facts about the names that pattern binds.
func (w *factWalker) bind(pattern *ts.Node) {
	if pattern == nil {
		return
	}

	w.contains(pattern, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if strings.HasSuffix(node.Type(w.grammar), identifierNode) {
			w.settled[w.text(node)] = false
			w.forget(w.text(node))
		}

		return false
	})
}

func (w *factWalker) forget(root string) {
	maps.DeleteFunc(w.facts, func(_ string, fact rustFact) bool {
		return slices.Contains(fact.roots, root)
	})
}

// disturb ends the facts about each variable that node can change.
func (w *factWalker) disturb(node *ts.Node) {
	w.contains(node, func(*ts.Node) bool { return false }, func(child *ts.Node) bool {
		w.disturbOne(child)
		return false
	})
}

func (w *factWalker) disturbOne(node *ts.Node) {
	switch node.Type(w.grammar) {
	case tsAssignNode, "compound_assignment_expr":
		w.forget(w.root(w.field(node, "left")))
	case rsReference:
		if w.hasChild(node, rsMutableNode) {
			w.forget(w.root(w.field(node, valueField)))
		}
	case rsTokensNode:
		for _, word := range rsWord.FindAllString(w.text(node), -1) {
			w.disturbVariable(word)
		}
	case tsCallNode:
		if name, method := w.callee(node); method && !rsPureMethods[w.text(name)] {
			w.disturbVariable(w.root(name.Parent()))
		}

		for _, arg := range w.statements(w.field(node, "arguments")) {
			switch arg.Type(w.grammar) {
			case identifierNode, rsFieldExprNode, rsSelfNode:
				w.disturbVariable(w.root(arg))
			}
		}
	}
}

func (w *factWalker) disturbVariable(name string) {
	if !w.settled[name] {
		w.forget(name)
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

// check reports each part of a condition that a fact decides, and records
// those that the caller's value decides.
func (w *factWalker) check(condition *ts.Node, kind string) {
	node := condition.Type(w.grammar)
	operator := w.text(w.field(condition, "operator"))

	switch {
	case node == rsLetCondNode:
		w.visit(w.field(condition, valueField))
	case node == rsLetChain:
		w.branch(condition, func() { w.checkChain(condition) })
	case node == tsParenNode, node == tsUnaryNode && strings.HasPrefix(w.text(condition), "!"):
		w.check(condition.NamedChild(0), kind)
	case node == tsBinaryNode && (operator == "&&" || operator == "||"):
		left, right := w.field(condition, "left"), w.field(condition, "right")
		w.check(left, redundantSubexpression)
		w.branch(right, func() {
			w.learn(left, operator == "&&")
			w.check(right, redundantSubexpression)
		})
	default:
		if found, ok := w.predicate(condition); ok {
			w.judge(found, kind)
		} else if node == tsBinaryNode || node == tsUnaryNode {
			w.children(condition)
		} else {
			w.visit(condition)
		}
	}
}

func (w *factWalker) checkChain(chain *ts.Node) {
	for _, part := range w.statements(chain) {
		w.check(part, redundantSubexpression)
		w.learn(part, met)
	}
}

func (w *factWalker) judge(found predicate, kind string) {
	if !w.productionCode {
		return
	}

	if fact, ok := w.facts[found.key]; ok {
		w.rust.smell(
			found.node,
			kind,
			"condition %q is always %t here; line %d already decides it",
			w.oneLine(found.node),
			fact.holds == found.holds,
			fact.line,
		)

		return
	}

	if len(found.roots) != 1 || w.function.Fixed {
		return
	}

	root := found.roots[0]
	if _, unchanged := w.facts[rsParamPrefix+root]; !unchanged {
		return
	}

	index := RustSelf
	if root != rsSelfNode {
		index = slices.IndexFunc(
			w.function.Params,
			func(param RustParam) bool { return param.Name == root },
		)
	}

	w.function.Conditions = append(w.function.Conditions, RustCondition{
		Param: index, Key: replacePath(found.key, root, "$"), Holds: bool(found.holds), Kind: kind,
		Text: w.oneLine(found.node), Pos: w.pos(found.node),
	})
}

func (r *rustWalker) smell(node *ts.Node, kind, format string, args ...any) {
	r.walker.file.Smells = append(r.walker.file.Smells, Smell{
		Pos: r.pos(node), Kind: kind, Message: fmt.Sprintf(format, args...),
	})
}

// learn adds what follows when condition has the value holds.
func (w *factWalker) learn(condition *ts.Node, holds outcome) {
	switch condition.Type(w.grammar) {
	case rsLetCondNode:
		w.learnPattern(
			w.field(condition, valueField),
			w.text(w.field(condition, rsPatternField)),
			holds,
		)

		if holds {
			w.bind(w.field(condition, rsPatternField))
		}

		return
	case rsLetChain:
		if holds {
			for _, part := range w.statements(condition) {
				w.learn(part, met)
			}
		}

		return
	}

	for _, found := range w.predicates(condition, holds) {
		w.facts[found.key] = rustFact{found.holds, found.roots, w.pos(found.node).Line}
	}
}

// learnPattern adds what a match of value against pattern proves.
func (w *factWalker) learnPattern(value *ts.Node, pattern string, holds outcome) {
	roots, ok := w.pure(value)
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
	w.facts[path+method] = rustFact{outcome(some) != holds, roots, w.pos(value).Line}
}

func (w *factWalker) argumentFacts(call *ts.Node) {
	name, method := w.callee(call)
	if name == nil {
		return
	}

	known := make(map[int]map[string]bool)

	if method {
		known[RustSelf] = w.about(w.field(name.Parent(), valueField))
	}

	for index, arg := range w.statements(w.field(call, "arguments")) {
		known[index] = w.about(arg)
	}

	w.rust.known[w.pos(name).Offset] = known
}

// about returns the facts on arg alone, with $ in its place.
func (w *factWalker) about(arg *ts.Node) map[string]bool {
	if rsSomePattern.MatchString(w.text(arg)) {
		return map[string]bool{"$" + rsIsNone: false, "$" + rsIsErr: false}
	}

	if arg.Type(w.grammar) == rsReference {
		arg = w.field(arg, valueField)
	}

	path := w.oneLine(arg)
	if rsPlainPath.FindString(path) == "" {
		return nil
	}

	facts := make(map[string]bool)
	root := w.root(arg)

	for key, fact := range w.facts {
		if len(fact.roots) != 1 || fact.roots[0] != root || strings.HasPrefix(key, rsParamPrefix) {
			continue
		}

		if general := replacePath(
			key,
			path,
			"$",
		); general != key &&
			replacePath(general, root, "$") == general {
			facts[general] = bool(fact.holds)
		}
	}

	return facts
}

// replacePath replaces path where it starts an expression in text.
func replacePath(text, path, with string) string {
	word := func(index int) bool {
		return index >= 0 && index < len(text) &&
			(text[index] == '_' || text[index] == '.' || text[index] == '"' || rsWord.MatchString(text[index:index+1]))
	}

	var out strings.Builder

	for index := 0; index < len(text); {
		end := index + len(path)
		if strings.HasPrefix(text[index:], path) && !word(index-1) &&
			(end == len(text) || text[end] == '.' || !word(end)) {
			out.WriteString(with)

			index = end

			continue
		}

		out.WriteByte(text[index])
		index++
	}

	return out.String()
}
