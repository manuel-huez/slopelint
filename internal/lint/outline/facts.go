package outline

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	redundantCondition     = "redundant_condition"
	redundantSubexpression = "redundant_subexpression"

	conditionField = "condition"
	// paramPrefix marks a parameter that still has the caller's value.
	paramPrefix = "param "
	// contentPrefix marks one whose content nothing has changed either.
	contentPrefix = "content "
	// ReceiverSlot is the slot of self or this among the arguments.
	ReceiverSlot = "self"

	allOf  = "&&"
	anyOf  = "||"
	negate = "!"
	group  = "()"
)

func setOf(words string) map[string]bool {
	set := make(map[string]bool)
	for word := range strings.FieldsSeq(words) {
		set[word] = true
	}

	return set
}

// Condition is one condition about a parameter that still has the caller's
// value. In Key, $ stands for the parameter.
type Condition struct {
	// Param is an index into Params, or -1 for the receiver.
	Param int
	Key   string
	// Holds is the value of Key that makes the condition true.
	Holds bool
	// Kind is the rule that a decided condition breaks.
	Kind string
	Text string
	Pos  Pos
}

type outcome bool

const (
	met   outcome = true
	unmet outcome = false
)

// predicate is a condition in one spelling: x.is_some() is !x.is_none().
type predicate struct {
	key   string
	holds outcome
	roots []string
	node  *ts.Node
	// content marks a predicate about what a variable refers to, which a
	// call can change without a new value for the variable.
	content bool
}

// fact is what earlier code proves about a predicate.
type fact struct {
	holds   outcome
	roots   []string
	line    int
	content bool
}

type conditionRules interface {
	// logic returns the parts that a condition joins, negates or encloses.
	logic(node *ts.Node) (string, []*ts.Node)
	predicate(node *ts.Node) (predicate, bool)
}

type factRules interface {
	conditionRules

	// statement follows a node with its own control flow or bindings.
	statement(w *factWalker, node *ts.Node) bool
	// learn adds what a condition that is no predicate proves.
	learn(w *factWalker, condition *ts.Node, holds outcome)
	// implied returns what else follows from a predicate.
	implied(found predicate) []predicate
	decide(facts map[string]fact, key string) (fact, bool)
	// change ends the facts that node itself makes stale.
	change(w *factWalker, node *ts.Node)
	// guard reports a statement that the code after it makes needless.
	guard(block *ts.Node, statements []*ts.Node, index int)
	// arguments returns the name of a called function and its arguments by slot.
	arguments(call *ts.Node) (*ts.Node, map[string]*ts.Node)
	// argument returns the path that arg passes on, or what arg proves itself.
	argument(arg *ts.Node) (*ts.Node, map[string]bool)
	root(node *ts.Node) string
}

// factWalker follows one function in execution order. A fact ends when its
// variable changes or a new binding hides the name.
type factWalker struct {
	syntax

	rules          factRules
	file           *File
	function       *Function
	productionCode bool
	// known receives, by the offset of a call's name, the facts on its
	// arguments by slot.
	known map[int]map[string]map[string]bool
	// settled variables cannot change.
	settled map[string]bool
	facts   map[string]fact
}

func (w *factWalker) visit(node *ts.Node) {
	if node == nil || w.rules.statement(w, node) {
		return
	}

	w.children(node)
	w.rules.change(w, node)
}

func (w *factWalker) children(node *ts.Node) {
	for _, child := range w.namedChildren(node) {
		w.visit(child)
	}
}

func (w *factWalker) call(node *ts.Node) {
	w.argumentFacts(node)
	w.children(node)
	w.disturb(node)
}

// later follows code that can run after its variables change.
func (w *factWalker) later(node, parameters *ts.Node, do func()) {
	w.branch(node, func() {
		w.disturb(node)
		maps.DeleteFunc(w.facts, func(_ string, known fact) bool {
			return known.content || slices.ContainsFunc(
				known.roots,
				func(root string) bool { return !w.settled[root] },
			)
		})
		w.bind(parameters)
		do()
	})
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

// given follows node, which runs only when condition has the value holds.
func (w *factWalker) given(condition *ts.Node, holds outcome, node *ts.Node) {
	w.branch(node, func() {
		w.learn(condition, holds)
		w.visit(node)
	})
}

func (w *factWalker) block(node *ts.Node) {
	statements := w.statements(node)
	for index, statement := range statements {
		if w.productionCode {
			w.rules.guard(node, statements, index)
		}

		w.visit(statement)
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
	maps.DeleteFunc(w.facts, func(_ string, known fact) bool {
		return slices.Contains(known.roots, root)
	})
}

// disturb ends the facts about each variable that node can change.
func (w *factWalker) disturb(node *ts.Node) {
	w.contains(node, func(*ts.Node) bool { return false }, func(child *ts.Node) bool {
		w.rules.change(w, child)
		return false
	})
}

// changeContent ends the facts about what variables refer to.
func (w *factWalker) changeContent() {
	maps.DeleteFunc(w.facts, func(_ string, known fact) bool { return known.content })
}

func (w *factWalker) disturbVariable(name string) {
	if !w.settled[name] {
		w.forget(name)
	}
}

// check reports each part of a condition that a fact decides, and records
// those that the caller's value decides.
func (w *factWalker) check(condition *ts.Node, kind string) {
	operator, parts := w.rules.logic(condition)

	switch operator {
	case group, negate:
		w.check(parts[0], kind)
	case allOf, anyOf:
		w.operands(operator, parts, func(part *ts.Node) { w.check(part, redundantSubexpression) })
	default:
		if found, ok := w.rules.predicate(condition); ok {
			w.judge(found, kind)
		} else if node := condition.Type(w.grammar); node == tsBinaryNode || node == tsUnaryNode {
			w.children(condition)
		} else {
			w.visit(condition)
		}
	}
}

// operands runs do on each part with what the parts before it prove.
func (w *factWalker) operands(operator string, parts []*ts.Node, do func(*ts.Node)) {
	do(parts[0])

	for index, part := range parts[1:] {
		w.branch(part, func() {
			for _, earlier := range parts[:index+1] {
				w.learn(earlier, operator == allOf)
			}

			do(part)
		})
	}
}

func (w *factWalker) judge(found predicate, kind string) {
	if !w.productionCode {
		return
	}

	if known, ok := w.rules.decide(w.facts, found.key); ok {
		w.file.smell(
			w.pos(found.node),
			kind,
			"condition %q is always %t here; line %d already decides it",
			w.oneLine(found.node),
			known.holds == found.holds,
			known.line,
		)

		return
	}

	if len(found.roots) != 1 || w.function == nil || w.function.Fixed {
		return
	}

	root := found.roots[0]

	start := paramPrefix
	if found.content {
		start = contentPrefix
	}

	if _, unchanged := w.facts[start+root]; !unchanged {
		return
	}

	index := -1
	if root != ReceiverSlot && root != tsThisNode {
		index = slices.IndexFunc(
			w.function.Params,
			func(param Param) bool { return param.Name == root },
		)
		if index < 0 {
			return
		}
	}

	w.function.Conditions = append(w.function.Conditions, Condition{
		Param: index, Key: replacePath(found.key, root, "$"), Holds: bool(found.holds), Kind: kind,
		Text: w.oneLine(found.node), Pos: w.pos(found.node),
	})
}

// learn adds what follows when condition has the value holds.
func (w *factWalker) learn(condition *ts.Node, holds outcome) {
	found := predicates(w.rules, condition, holds, func(other *ts.Node, holds outcome) {
		w.rules.learn(w, other, holds)
	})

	for _, first := range found {
		for _, next := range append(w.rules.implied(first), first) {
			w.facts[next.key] = fact{next.holds, first.roots, w.pos(first.node).Line, next.content}
		}
	}
}

// predicates returns what must be true or false for condition to be holds,
// and passes each part that is no predicate to other.
func predicates(
	rules conditionRules, condition *ts.Node, holds outcome, other func(*ts.Node, outcome),
) []predicate {
	operator, parts := rules.logic(condition)

	switch {
	case operator == group:
		return predicates(rules, parts[0], holds, other)
	case operator == negate:
		return predicates(rules, parts[0], !holds, other)
	case operator == allOf && holds == met, operator == anyOf && holds == unmet:
		var found []predicate
		for _, part := range parts {
			found = append(found, predicates(rules, part, holds, other)...)
		}

		return found
	case operator != "":
		return nil
	}

	found, ok := rules.predicate(condition)
	if !ok {
		other(condition, holds)
		return nil
	}

	found.holds = found.holds == holds

	return []predicate{found}
}

func (w *factWalker) argumentFacts(call *ts.Node) {
	name, args := w.rules.arguments(call)
	if name == nil {
		return
	}

	known := make(map[string]map[string]bool)
	for slot, arg := range args {
		known[slot] = w.about(arg)
	}

	w.known[w.pos(name).Offset] = known
}

// about returns the facts on arg alone, with $ in its place.
func (w *factWalker) about(arg *ts.Node) map[string]bool {
	arg, facts := w.rules.argument(arg)
	if arg == nil {
		return facts
	}

	path := w.oneLine(arg)
	if rsPlainPath.FindString(path) == "" {
		return nil
	}

	facts = make(map[string]bool)
	root := w.rules.root(arg)

	for key, known := range w.facts {
		if len(known.roots) != 1 || known.roots[0] != root || key == paramPrefix+root ||
			key == contentPrefix+root {
			continue
		}

		general := replacePath(key, path, "$")
		if general != key && replacePath(general, root, "$") == general {
			facts[general] = bool(known.holds)
		}
	}

	return facts
}

func positional(args []*ts.Node) map[string]*ts.Node {
	slots := make(map[string]*ts.Node, len(args))
	for index, arg := range args {
		slots[strconv.Itoa(index)] = arg
	}

	return slots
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
