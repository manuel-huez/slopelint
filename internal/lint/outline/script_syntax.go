package outline

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// TypeScript and Python node types and fields that only the checks across
// functions read.
const (
	scNewNode       = "new_expression"
	scObjectNode    = "object"
	scPairNode      = "pair"
	scShorthand     = "shorthand_property_identifier"
	scSpread        = "spread_element"
	scObjectPattern = "object_pattern"
	scAttribute     = "jsx_attribute"
	scOpening       = "jsx_opening_element"
	scSelfClosing   = "jsx_self_closing_element"
	scKeyword       = "keyword_argument"
	scSubscript     = "subscript"
	scTSSubscript   = "subscript_expression"
	scTypeName      = "type_identifier"
	scAnnotation    = "type_annotation"
	ternaryNode     = "ternary_expression"
	pyTernaryNode   = "conditional_expression"
	pyGeneratorNode = "generator_expression"

	tsSame    = "==="
	tsDiffers = "!=="

	argumentsField = "arguments"
	propertyField  = "property"
	functionField  = "function"
	undefinedValue = "undefined"
)

var (
	scFunctions = setOf("function_declaration generator_function_declaration arrow_function " +
		"function_expression generator_function method_definition function_definition lambda")
	scConstant = regexp.MustCompile(
		`^(-?\d[\w.]*|true|false|null|undefined|True|False|None|[rbf]?"[^"{]*"|[rb]?'[^'{]*'|` +
			"`[^`$]*`" + `|\[\]|\{\}|\(\)|[A-Z][A-Z0-9_]+|[A-Z]\w*\.[A-Z]\w*)$`,
	)
	scCalls = setOf(
		"call_expression call new_expression jsx_opening_element jsx_self_closing_element",
	)
	scComponent = regexp.MustCompile(`^[A-Z]`)
	scOneWord   = regexp.MustCompile("^[\"'`]([\\w.]+)[\"'`]$")
	scPure      = setOf("len isinstance issubclass bool str int float callable hasattr type repr " +
		"isArray isFinite isNaN isInteger Boolean Number String includes startsWith endsWith has get " +
		"trim toLowerCase toUpperCase indexOf slice at join startswith endswith strip lower upper " +
		"isdigit isalpha isalnum keys values items count exists is_file is_dir toString")
)

// scriptSyntax answers questions that TypeScript or Python syntax alone settles.
type scriptSyntax struct {
	syntax

	language Language
}

// callee returns the name that a call, a new expression or a component
// element uses, and whether it is a method.
func (s scriptSyntax) callee(call *ts.Node) (*ts.Node, bool) {
	kind := call.Type(s.grammar)
	if !scCalls[kind] {
		return nil, false
	}

	name := s.field(call, functionField)

	switch kind {
	case scNewNode:
		name = s.field(call, "constructor")
	case scOpening, scSelfClosing:
		name = s.field(call, nameField)
		if !scComponent.MatchString(s.text(name)) {
			return nil, false
		}
	}

	if name == nil {
		return nil, false
	}

	switch name.Type(s.grammar) {
	case identifierNode:
		return name, false
	case tsMemberNode:
		return s.field(name, propertyField), true
	case pyAttributeNode:
		return s.field(name, pyAttributeNode), true
	default:
		return nil, false
	}
}

// arguments returns the called name and the arguments by slot, as Call has
// them. The slot of an object whose fields all show also has a dot alone.
func (s scriptSyntax) arguments(call *ts.Node) (*ts.Node, map[string]*ts.Node) {
	name, method := s.callee(call)
	if name == nil {
		return nil, nil
	}

	slots := make(map[string]*ts.Node)
	if method {
		slots[ReceiverSlot] = name.Parent().NamedChild(0)
	}

	if kind := call.Type(s.grammar); kind == scOpening || kind == scSelfClosing {
		s.attributes(call, slots)
		return name, slots
	}

	position := 0

	for _, arg := range s.statements(s.field(call, argumentsField)) {
		if arg.Type(s.grammar) == scKeyword {
			slots[s.text(s.field(arg, nameField))] = s.field(arg, valueField)
			continue
		}

		slot := strconv.Itoa(position)
		slots[slot] = arg
		position++

		if arg.Type(s.grammar) == scObjectNode {
			s.objectFields(arg, slot, slots)
		}
	}

	return name, slots
}

func (s scriptSyntax) attributes(element *ts.Node, slots map[string]*ts.Node) {
	slots["0"], slots["0."] = element, element

	for _, child := range s.namedChildren(element) {
		switch child.Type(s.grammar) {
		case scAttribute:
			value := child
			if child.NamedChildCount() > 1 {
				value = child.NamedChild(1)
			}

			if value.Type(s.grammar) == "jsx_expression" && value.NamedChildCount() > 0 {
				value = value.NamedChild(0)
			}

			slots["0."+s.text(child.NamedChild(0))] = value
		case "jsx_expression":
			delete(slots, "0.")
		}
	}

	if element.Type(s.grammar) == scOpening {
		slots["0.children"] = element.Parent()
	}
}

func (s scriptSyntax) objectFields(object *ts.Node, slot string, slots map[string]*ts.Node) {
	fields := make(map[string]*ts.Node)

	for _, child := range s.statements(object) {
		switch child.Type(s.grammar) {
		case scPairNode:
			fields[strings.Trim(s.text(s.field(child, "key")), `"'`)] = s.field(child, valueField)
		case scShorthand:
			fields[s.text(child)] = child
		case tsMethodNode:
			fields[s.text(s.field(child, nameField))] = child
		default:
			return
		}
	}

	slots[slot+"."] = object
	for name, value := range fields {
		slots[slot+"."+name] = value
	}
}

// constant returns the text of a value that never changes.
func (s scriptSyntax) constant(node *ts.Node) string {
	if node.Type(s.grammar) == scAttribute {
		return trueNode
	}

	if text := s.oneLine(node); scConstant.MatchString(text) {
		return quoted(text)
	}

	return ""
}

func quoted(text string) string {
	if strings.HasPrefix(text, "'") && !strings.ContainsAny(text, `"\\`) {
		return strings.ReplaceAll(text, "'", `"`)
	}

	return text
}

// spreads reports whether a call spreads a value over its arguments, or has
// a template or a generator in place of them.
func (s scriptSyntax) spreads(call *ts.Node) bool {
	list := s.field(call, argumentsField)
	if list != nil && !strings.HasPrefix(list.Type(s.grammar), "argument") {
		return true
	}

	return slices.ContainsFunc(
		s.statements(list),
		func(arg *ts.Node) bool {
			switch arg.Type(s.grammar) {
			case scSpread, "list_splat", "dictionary_splat":
				return true
			default:
				return false
			}
		},
	)
}

// dropped reports whether the caller ignores the value of a call.
func (s scriptSyntax) dropped(call *ts.Node) bool {
	for node := call.Parent(); node != nil; node = node.Parent() {
		switch node.Type(s.grammar) {
		case tsAwaitNode, "await", tsParenNode:
		case tsUnaryNode:
			if !strings.HasPrefix(s.text(node), "void") {
				return false
			}
		case statementNode, pyBlockNode, pyModuleNode:
			return true
		case pyAssignNode:
			return s.text(s.field(node, "left")) == "_"
		default:
			return false
		}
	}

	return false
}

// typeName returns the type of a parameter or field if that is one name.
func (s scriptSyntax) typeName(node *ts.Node) string {
	typ := s.field(node, "type")
	if typ == nil || typ.NamedChildCount() != 1 {
		return ""
	}

	switch name := typ.NamedChild(0); name.Type(s.grammar) {
	case scTypeName, identifierNode, "predefined_type":
		return s.text(name)
	default:
		return ""
	}
}

// ownNodes visits the nodes under node but not those of a nested function.
func (s scriptSyntax) ownNodes(node *ts.Node, visit func(*ts.Node)) {
	s.contains(node, func(child *ts.Node) bool {
		return child != node && scFunctions[child.Type(s.grammar)]
	}, func(child *ts.Node) bool {
		visit(child)
		return false
	})
}
