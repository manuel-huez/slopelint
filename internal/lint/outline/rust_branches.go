package outline

import (
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

var (
	rsIterators = setOf(
		"iter into_iter iter_mut chars bytes lines keys values into_keys into_values drain",
	)
	// rsAdapters give nothing for nothing, on an iterator or an Option.
	rsAdapters = setOf(
		"map filter filter_map flat_map flatten copied cloned enumerate rev inspect take skip " +
			"take_while skip_while map_while peekable zip scan as_ref as_deref clone and_then",
	)
	rsCopies  = setOf("to_owned to_string clone to_vec into cloned copied")
	rsAppends = setOf("extend extend_from_slice append push_str")
	rsEmpty   = regexp.MustCompile(
		`^(""|vec!\[\]|\w+(::<.*>)?::(new|default)\(\)|""\.(to_owned|to_string|into)\(\))$`,
	)
	rsNothing = map[string]*regexp.Regexp{
		"collect": rsEmpty, "to_vec": rsEmpty, "join": rsEmpty, "concat": rsEmpty,
		"count": regexp.MustCompile(`^0$`), "sum": regexp.MustCompile(`^0(\.0)?$`),
		"any": regexp.MustCompile(`^false$`), "all": regexp.MustCompile(`^true$`),
	}
	rsFinders = setOf(
		"max min last next find find_map position reduce max_by min_by max_by_key min_by_key",
	)
)

// rustGuards finds branches that change nothing.
type rustGuards struct {
	rustConditions

	file *File
}

// check reports the if statement at index when the code after it, or the
// code inside it, already gives the same outcome without the check.
func (g rustGuards) check(block *ts.Node, statements []*ts.Node, index int) {
	check := expression(g.syntax, statements[index])
	if check == nil || check.Type(g.grammar) != rsIfNode {
		return
	}

	inside := g.statements(g.field(check, "consequence"))
	if len(inside) != 1 {
		return
	}

	only := expression(g.syntax, inside[0])

	if otherwise := g.field(check, rsElseField); otherwise != nil {
		rest := g.statements(otherwise.NamedChild(0))
		if len(rest) == 1 && inside[0].Type(g.grammar) != rsExprNode {
			g.sameValue(check, inside[0], rest[0])
		}
	} else if only != nil && !g.unneededEmptyCheck(check, only) &&
		only.Type(g.grammar) == rsReturnNode {
		g.earlyReturn(block, check, only, statements[index+1:])
	}
}

func (g rustGuards) earlyReturn(block, check, early *ts.Node, after []*ts.Node) {
	if len(after) == 0 {
		return
	}

	next := expression(g.syntax, after[0])
	if next.Type(g.grammar) == rsReturnNode {
		g.sameValue(check, early.NamedChild(0), next.NamedChild(0))
	} else if len(after) == 1 && block.Parent().Type(g.grammar) == rsFunctionNode {
		g.lastStatement(check, early, after[0])
	}
}

func (g rustGuards) lastStatement(check, early, last *ts.Node) {
	next := expression(g.syntax, last)

	if early.NamedChildCount() == 0 {
		source, empty := g.emptyWhen(g.field(check, conditionField))
		if empty == met && next.Type(g.grammar) == rsForNode &&
			g.goesOver(g.field(next, valueField), source) {
			g.report(
				check,
				"range_ceremony",
				"the return for an empty %s is redundant; the loop does nothing then and ends the function",
				source,
			)
		}

		return
	}

	if last.Type(g.grammar) != rsExprNode {
		g.sameValue(check, early.NamedChild(0), next)
	}
}

func expression(s syntax, node *ts.Node) *ts.Node {
	if node.Type(s.grammar) == rsExprNode {
		return node.NamedChild(0)
	}

	return node
}

// unneededEmptyCheck reports if !x.is_empty() around a loop over x or
// around adding x to another collection.
func (g rustGuards) unneededEmptyCheck(check, only *ts.Node) bool {
	source, empty := g.emptyWhen(g.field(check, conditionField))
	if source == "" || empty == met {
		return false
	}

	switch only.Type(g.grammar) {
	case rsForNode:
		if g.goesOver(g.field(only, valueField), source) {
			g.report(
				check,
				"range_ceremony",
				"the check before the loop over %s is redundant; the loop does nothing when it is empty",
				source,
			)

			return true
		}
	case tsCallNode:
		name, method := g.callee(only)
		args := g.statements(g.field(only, "arguments"))

		if method && rsAppends[g.text(name)] && len(args) == 1 &&
			rsPlainPath.MatchString(
				g.oneLine(g.field(name.Parent(), valueField)),
			) && g.goesOver(args[0], source) {
			g.report(
				check,
				"append_ceremony",
				"the check before %s is redundant; it adds nothing when %s is empty",
				g.text(name),
				source,
			)

			return true
		}
	}

	return false
}

func (g rustGuards) report(node *ts.Node, kind, format string, args ...any) {
	g.file.smell(g.pos(node), kind, format, args...)
}

func (g rustGuards) predicates(condition *ts.Node) []predicate {
	return predicates(g, condition, met, func(*ts.Node, outcome) {})
}

// emptyWhen returns x, and whether x is empty when condition holds, for a
// condition that only tests that.
func (g rustGuards) emptyWhen(condition *ts.Node) (string, outcome) {
	found := g.predicates(condition)
	if len(found) != 1 || g.compound(condition) {
		return "", unmet
	}

	source, ok := strings.CutSuffix(found[0].key, rsIsEmpty)
	if !ok {
		return "", unmet
	}

	return source, found[0].holds
}

func (g rustGuards) compound(condition *ts.Node) bool {
	operator := g.text(g.field(condition, "operator"))
	return operator == "&&" || operator == "||" || condition.Type(g.grammar) == rsLetChain
}

func (g rustGuards) goesOver(node *ts.Node, source string) bool {
	methods, ok := g.chain(node, source)

	return ok && !slices.ContainsFunc(methods, func(name string) bool {
		return !rsIterators[name] && !rsAdapters[name] && !rsCopies[name] && name != "as_str"
	})
}

// chain returns the methods called on source, last call first.
func (g rustGuards) chain(node *ts.Node, source string) ([]string, bool) {
	var methods []string

	for node != nil {
		if g.oneLine(node) == source {
			return methods, true
		}

		switch node.Type(g.grammar) {
		case rsReference:
			node = g.field(node, valueField)
		case tsCallNode:
			name, method := g.callee(node)
			if !method {
				return nil, false
			}

			methods = append(methods, g.text(name))
			node = g.field(name.Parent(), valueField)
		default:
			return nil, false
		}
	}

	return nil, false
}

// sameValue reports check when the value it gives early is the value that
// the code after it gives anyway.
func (g rustGuards) sameValue(check, early, late *ts.Node) {
	if first := g.oneLine(early); first == g.oneLine(late) {
		g.report(
			check,
			"redundant_guard",
			"this check returns %q, and so does the code after it. Keep any effect of the condition",
			first,
		)

		return
	}

	early, late = g.unwrapped(early, late)
	if early == nil || late == nil {
		return
	}

	condition := g.field(check, conditionField)
	if kind := condition.Type(g.grammar); kind == rsLetCondNode || kind == rsLetChain {
		return
	}

	first := g.oneLine(early)

	for _, found := range g.predicates(condition) {
		if found.holds == met && g.gives(found.key, first, late) {
			g.report(check, "redundant_branch",
				"when %q holds, %q already gives %s, so this check changes nothing",
				g.oneLine(found.node), g.oneLine(late), first)

			return
		}
	}
}

// unwrapped removes the same Ok or Some from both values. An iterator can
// also collect into an Ok, so late may have none.
func (g rustGuards) unwrapped(early, late *ts.Node) (*ts.Node, *ts.Node) {
	wrapper := func(node *ts.Node) string {
		if node == nil || node.Type(g.grammar) != tsCallNode {
			return ""
		}

		name, _ := g.callee(node)
		if text := g.text(name); text == "Ok" || text == rsSome {
			return text
		}

		return ""
	}

	for {
		outer, other := wrapper(early), wrapper(late)
		if outer == "" {
			return early, late
		}

		early = g.field(early, "arguments").NamedChild(0)

		if other == outer {
			late = g.field(late, "arguments").NamedChild(0)
		} else if outer == rsSome || other != "" {
			return nil, nil
		}
	}
}

// gives reports whether late has the value early when the predicate holds.
func (g rustGuards) gives(key, early string, late *ts.Node) bool {
	if left, right, ok := strings.Cut(key, " == "); ok {
		value := g.oneLine(late)
		return early == right && value == left || early == left && value == right
	}

	if source, ok := strings.CutSuffix(key, rsIsNone); ok {
		methods, found := g.chain(late, source)
		return found && early == rsNone && allIn(rsAdapters, methods)
	}

	source, ok := strings.CutSuffix(key, rsIsEmpty)
	if !ok {
		return false
	}

	methods, found := g.chain(late, source)

	return found && emptyGives(methods, early)
}

// emptyGives reports whether these calls, last first, turn an empty
// collection into value.
func emptyGives(methods []string, value string) bool {
	if len(methods) == 0 || len(methods) == 1 && rsCopies[methods[0]] {
		return rsEmpty.MatchString(value)
	}

	last, rest := methods[0], methods[1:]
	if len(rest) == 0 || !rsIterators[rest[len(rest)-1]] || !allIn(rsAdapters, rest[:len(rest)-1]) {
		return false
	}

	if rsFinders[last] {
		return value == rsNone
	}

	return rsNothing[last] != nil && rsNothing[last].MatchString(value)
}

func allIn(set map[string]bool, names []string) bool {
	return !slices.ContainsFunc(names, func(name string) bool { return !set[name] })
}
