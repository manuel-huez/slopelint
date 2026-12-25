package outline

import (
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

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
}

type rustConditions struct {
	rustSyntax

	// volatile names variables and fields that shared references can change.
	volatile map[string]bool
}

// predicates returns what must be true or false for condition to be holds.
func (s rustConditions) predicates(condition *ts.Node, holds outcome) []predicate {
	switch condition.Type(s.grammar) {
	case tsParenNode:
		return s.predicates(condition.NamedChild(0), holds)
	case tsUnaryNode:
		if strings.HasPrefix(s.text(condition), "!") {
			return s.predicates(condition.NamedChild(0), !holds)
		}
	case tsBinaryNode:
		operator := s.text(s.field(condition, "operator"))
		if operator == "&&" && holds || operator == "||" && !holds {
			return append(
				s.predicates(s.field(condition, "left"), holds),
				s.predicates(s.field(condition, "right"), holds)...,
			)
		}
	}

	found, ok := s.predicate(condition)
	if !ok {
		return nil
	}

	found.holds = found.holds == holds

	return []predicate{found}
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
