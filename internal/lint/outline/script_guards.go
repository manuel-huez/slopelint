package outline

import (
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

var (
	// tsAdapters give an empty array for an empty array.
	tsAdapters = setOf("map filter flatMap slice toSorted toReversed flat")
	// tsNothing is what each method gives for an empty array, and pyNothing
	// what each function gives for an empty list.
	tsNothing = textsOf("some false every true find undefined join \"\" indexOf -1 findIndex -1 " +
		"at undefined includes false")
	pyNothing = textsOf(
		"sum 0 any False all True len 0 list [] sorted [] tuple () set set() dict {}",
	)

	pyComprehensions = textsOf(
		"list_comprehension [] dictionary_comprehension {} set_comprehension set()",
	)
	pyNullable = regexp.MustCompile(`None|Optional|Any|object`)
)

// textsOf returns a map from a list of keys, each with its value after it.
func textsOf(words string) map[string]string {
	texts, key := make(map[string]string), ""

	for word := range strings.FieldsSeq(words) {
		if key == "" {
			key = word
		} else {
			texts[key], key = word, ""
		}
	}

	return texts
}

// scriptGuards finds branches that change nothing.
type scriptGuards struct {
	scriptSyntax

	rules scriptRules
}

// check reports the if statement at index when the code after it, or the
// code inside it, already gives the same outcome without the check.
func (g scriptGuards) check(_ *ts.Node, statements []*ts.Node, index int) {
	check := statements[index]
	inside := g.onlyBranch(check)

	if len(inside) != 1 {
		return
	}

	only := inside[0]
	source, empty := g.emptyWhen(check)

	if source != "" && empty == unmet {
		g.unneededCheck(check, only, source)
		return
	}

	if only.Type(g.grammar) != returnNode || index+1 == len(statements) {
		return
	}

	next := statements[index+1]

	switch {
	case next.Type(g.grammar) == returnNode:
		g.sameValue(check, only.NamedChild(0), next.NamedChild(0), source)
	case source != "" && only.NamedChildCount() == 0 && index+2 == len(statements) &&
		g.endsFunction(check) && g.loopsOver(next, source):
		g.rules.walker.file.smell(
			g.pos(check),
			"range_ceremony",
			"the return for an empty %s is redundant; the loop does nothing then and ends the function",
			source,
		)
	}
}

func (g scriptGuards) onlyBranch(check *ts.Node) []*ts.Node {
	if check.Type(g.grammar) != ifNode || g.field(check, "alternative") != nil {
		return nil
	}

	return g.branchStatements(g.field(check, "consequence"))
}

// endsFunction reports whether node is a statement of a function's own body.
func (g scriptGuards) endsFunction(node *ts.Node) bool {
	parent := node.Parent().Parent()

	return parent != nil && scFunctions[parent.Type(g.grammar)]
}

// emptyWhen returns x, and whether x is empty when the condition of check
// holds, if the condition only tests that. Python calls None false too, so
// the type of x must rule it out.
func (g scriptGuards) emptyWhen(check *ts.Node) (string, outcome) {
	others := 0

	found := predicates(
		g.rules,
		g.field(check, conditionField),
		met,
		func(*ts.Node, outcome) { others++ },
	)
	if len(found) != 1 || others > 0 {
		return "", unmet
	}

	if g.language == Python {
		if !g.neverNone(check, found[0]) {
			return "", unmet
		}

		return found[0].key, !found[0].holds
	}

	path, ok := strings.CutSuffix(found[0].key, ".length")
	if !ok || !rsPlainPath.MatchString(path) {
		return "", unmet
	}

	return path, !found[0].holds
}

func (g scriptGuards) neverNone(check *ts.Node, found predicate) bool {
	if strings.HasPrefix(strings.TrimLeft(g.text(found.node), "( "), "len(") {
		return true
	}

	if found.node.Type(g.grammar) != identifierNode {
		return false
	}

	function := g.rules.walker.function(check)
	if function == nil {
		return false
	}

	for _, param := range g.statements(g.field(function, "parameters")) {
		typ := g.text(g.field(param, "type"))
		if names := g.boundNames(param); len(names) > 0 && names[0] == found.key {
			return strings.ContainsAny(typ, "[") && !pyNullable.MatchString(typ) &&
				!g.rules.walker.assigned[found.key]
		}
	}

	return false
}

func (g scriptGuards) loopsOver(node *ts.Node, source string) bool {
	switch node.Type(g.grammar) {
	case tsForInNode, forNode:
		right := g.field(node, "right")

		// for..in reads keys, and a Python loop can have an else.
		return right != nil && g.oneLine(right) == source && !g.hasChild(node, elseNode)
	default:
		return false
	}
}

func (g scriptGuards) unneededCheck(check, only *ts.Node, source string) {
	if g.loopsOver(only, source) {
		g.rules.walker.file.smell(
			g.pos(check),
			"range_ceremony",
			"the check before the loop over %s is redundant; the loop does nothing when it is empty",
			source,
		)

		return
	}

	if only.Type(g.grammar) == statementNode {
		only = only.NamedChild(0)
	}

	name, method := g.callee(only)
	if !method {
		return
	}

	args := g.statements(g.field(only, argumentsField))
	if len(args) != 1 {
		return
	}

	text := g.oneLine(args[0])
	if g.text(name) == "push" && text == "..."+source ||
		(g.text(name) == "extend" || g.text(name) == "update") && text == source {
		g.rules.walker.file.smell(
			g.pos(check),
			"append_ceremony",
			"the check before %s is redundant; it adds nothing when %s is empty",
			g.text(name),
			source,
		)
	}
}

// sameValue reports check when the value it returns early is the value that
// the code after it returns anyway.
func (g scriptGuards) sameValue(check, early, late *ts.Node, source string) {
	if early == nil || late == nil {
		return
	}

	first := g.oneLine(early)
	if first == g.oneLine(late) {
		// control_flow_merge reports this one.
		return
	}

	same := source != "" && g.emptyGives(late, source) == quoted(first)

	for _, found := range predicates(g.rules, g.field(check, conditionField), met, func(*ts.Node, outcome) {}) {
		for _, equals := range []string{tsEquals, pyIsNone[:4]} {
			path, value, ok := strings.Cut(found.key, equals)
			same = same || ok && found.holds == met && path == g.oneLine(late) &&
				value == quoted(first)
		}
	}

	if same {
		g.rules.walker.file.smell(g.pos(check), "redundant_branch",
			"when %q holds, %q already gives %s, so this check changes nothing",
			g.oneLine(g.unparen(g.field(check, conditionField))), g.oneLine(late), first)
	}
}

// emptyGives returns what value is when source has no elements, or nothing
// when that does not show.
func (g scriptGuards) emptyGives(value *ts.Node, source string) string {
	if g.language == Python {
		return g.emptyPython(value, source)
	}

	var methods []string

	for node := value; g.oneLine(node) != source; {
		name, method := g.callee(node)
		if !method {
			return ""
		}

		methods = append(methods, g.text(name))
		node = name.Parent().NamedChild(0)
	}

	if len(methods) == 0 {
		return ""
	}

	if slices.ContainsFunc(methods[1:], func(name string) bool { return !tsAdapters[name] }) {
		return ""
	}

	if tsAdapters[methods[0]] {
		return "[]"
	}

	return tsNothing[methods[0]]
}

func (g scriptGuards) emptyPython(value *ts.Node, source string) string {
	kind := value.Type(g.grammar)
	if nothing := pyComprehensions[kind]; nothing != "" || kind == pyGeneratorNode {
		if !g.readsFirst(value, source) {
			return ""
		}

		return nothing
	}

	name, method := g.callee(value)
	if name == nil || method {
		return ""
	}

	arg := g.field(value, argumentsField)
	if arg.Type(g.grammar) != pyGeneratorNode {
		list := g.statements(arg)
		if len(list) != 1 {
			return ""
		}

		arg = list[0]
	}

	if g.oneLine(arg) == source || g.emptyPython(arg, source) != "" || g.readsFirst(arg, source) {
		return pyNothing[g.text(name)]
	}

	return ""
}

// readsFirst reports a comprehension or generator whose outer loop is over
// source.
func (g scriptGuards) readsFirst(value *ts.Node, source string) bool {
	for _, child := range g.namedChildren(value) {
		if child.Type(g.grammar) == "for_in_clause" {
			return g.oneLine(g.field(child, "right")) == source
		}
	}

	return false
}
