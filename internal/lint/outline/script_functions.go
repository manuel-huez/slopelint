package outline

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

const (
	pyDecoratorNode = "decorator"
	pyConstructor   = "__init__"
	tsConstructor   = "constructor"
	// keywordSlot is past the positions that calls use.
	keywordSlot = 1 << 10
)

var (
	// pyPlainDecorator keeps a function's callers and arguments the same.
	pyPlainDecorator = regexp.MustCompile(
		`^@(functools\.)?(staticmethod|classmethod|cache|lru_cache)\b`,
	)
	pyDataclass = regexp.MustCompile(`^@(dataclasses\.)?dataclass\b`)
	scBool      = regexp.MustCompile(`^(true|false|True|False|boolean|bool)$`)
	scUnknown   = setOf("call_expression call await_expression await unary_expression " +
		"undefined none null")
	scClasses    = setOf("class_definition class_declaration class abstract_class_declaration")
	scNothing    = regexp.MustCompile(`^(|None|null|undefined|void .*)$`)
	scSignatures = setOf("function_signature method_signature abstract_method_signature")
	// scHolders keep a function under another name, and scPasses pass it on.
	scHolders  = setOf("pair object assignment_expression")
	scPasses   = setOf("arguments return_statement")
	pySpecial  = regexp.MustCompile(`^__\w+__$`)
	scNoResult = regexp.MustCompile(
		`^:?\s*((Promise|Awaitable)[<\[])?(void|never|undefined|None|NoReturn|asserts .*|this|Self)[>\]]?$`,
	)
)

type scriptWalker struct {
	scriptSyntax

	walker *walker
	file   *File
	// functions are the declared functions by the start of their node.
	functions map[uint32]*Function
	known     map[int]map[string]map[string]bool
	// shared variables change in a function that does not declare them, and
	// assigned ones get more than one value.
	shared   map[string]bool
	assigned map[string]bool
	imported importedNames
	modules  moduleScan
	// outside is set when the file reads data that the code did not write.
	outside bool
}

func (w *walker) finishScript(root *ts.Node) {
	s := &scriptWalker{
		scriptSyntax: scriptSyntax{w.syntax, w.language},
		walker:       w,
		file:         w.file,
		functions:    make(map[uint32]*Function),
		known:        make(map[int]map[string]map[string]bool),
		shared:       make(map[string]bool),
		assigned:     make(map[string]bool),
		imported:     make(importedNames),
		modules: moduleScan{
			make(map[string]string),
			make(map[string][]string),
			make(map[string]bool),
		},
		outside: scOutside.Match(w.src),
	}

	w.file.begin()

	any := func(*ts.Node) bool { return false }

	var order []uint32

	s.contains(root, any, func(node *ts.Node) bool {
		if function := s.declare(node); function != nil {
			s.functions[node.StartByte()] = function
			order = append(order, node.StartByte())
		}

		s.assignments(node)
		s.imported.add(s.scriptSyntax, node)
		s.shape(node)

		return false
	})

	s.follow(root)
	s.contains(root, any, func(node *ts.Node) bool {
		s.use(node)
		return false
	})
	s.reach(root)

	again := repeats{w.syntax, w.file, s.callee, func(path, root string) bool {
		fields := strings.Split(path, ".")[1:]

		return s.assigned[root] || slices.ContainsFunc(fields, func(field string) bool {
			return w.file.Shapes.Set[field]
		})
	}}
	if w.file.Test {
		again.fixtures(root, w.testCode.hold)
	} else {
		again.normalizations(root, make(map[string]string), make(map[string]bool))
	}

	for _, start := range order {
		w.file.Functions = append(w.file.Functions, *s.functions[start])
	}
}

func (s *scriptWalker) declare(node *ts.Node) *Function {
	kind := node.Type(s.grammar)

	switch {
	case scSignatures[kind]:
		name := s.field(node, nameField)
		return &Function{Name: s.text(name), Pos: s.pos(name), Fixed: true}
	case kind == pyClassNode:
		return s.dataclass(node)
	case !scFunctions[kind]:
		return nil
	}

	name, anchor := s.name(node)
	if anchor == nil {
		return nil
	}

	class := s.owner(node)
	function := &Function{
		Name: name, Pos: s.pos(anchor), Method: class != nil, Public: s.public(node, name),
		Fixed: s.file.Test || s.calledElsewhere(node, class),
	}

	if name == tsConstructor || name == pyConstructor {
		if class == nil || s.field(class, nameField) == nil {
			return nil
		}

		function.Name = s.text(s.field(class, nameField))
	}

	s.parameters(node, function)

	switch {
	case function.Name != name:
		// Callers name the class.
		function.Method = false
	case !function.Fixed:
		s.result(node, function)
	}

	return function
}

// name returns the name of a function or of the variable that holds it.
func (s *scriptWalker) name(node *ts.Node) (string, *ts.Node) {
	if anchor := s.field(node, nameField); anchor != nil {
		return s.text(anchor), anchor
	}

	name, anchor, _ := s.walker.boundName(node)

	return name, anchor
}

// owner returns the class whose method node is.
func (s *scriptWalker) owner(node *ts.Node) *ts.Node {
	parent := node.Parent()
	if kind := parent.Type(s.grammar); kind == pyDecoratedNode || kind == tsFieldNode {
		parent = parent.Parent()
	}

	if class := parent.Parent(); class != nil {
		if scClasses[class.Type(s.grammar)] {
			return class
		}
	}

	return nil
}

func (s *scriptWalker) public(node *ts.Node, name string) bool {
	if s.language == Python {
		return !strings.HasPrefix(name, "_") || name == pyConstructor
	}

	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		switch kind := parent.Type(s.grammar); {
		case kind == tsExportNode:
			return true
		case scFunctions[kind]:
			return false
		}
	}

	return false
}

// calledElsewhere reports whether a framework, a base class or an unknown
// caller can use the function.
func (s *scriptWalker) calledElsewhere(node, class *ts.Node) bool {
	parent, name := node.Parent(), s.text(s.field(node, nameField))

	switch kind := parent.Type(s.grammar); {
	case class != nil && s.derived(class), scHolders[kind], name != "" && scPasses[kind],
		kind == tsExportNode && s.hasChild(parent, defaultName),
		kind == pyDecoratedNode && s.registered(parent),
		pySpecial.MatchString(name) && name != pyConstructor:
		return true
	}

	return slices.ContainsFunc([]string{"get", "set", "override_modifier"}, func(kind string) bool {
		return s.hasChild(node, kind)
	})
}

// registered reports a decorator that can call or change the function.
func (s *scriptWalker) registered(definition *ts.Node) bool {
	return slices.ContainsFunc(s.namedChildren(definition), func(child *ts.Node) bool {
		return child.Type(s.grammar) == pyDecoratorNode &&
			!pyPlainDecorator.MatchString(s.text(child))
	})
}

// derived reports a class with a base, which can call or replace a method,
// or with a decorator.
func (s *scriptWalker) derived(class *ts.Node) bool {
	if bases := s.field(class, "superclasses"); bases != nil && bases.NamedChildCount() > 0 {
		return true
	}

	return class.Parent().Type(s.grammar) == pyDecoratedNode ||
		s.hasChild(class, "class_heritage") || s.hasChild(class, pyDecoratorNode)
}

func (s *scriptWalker) parameters(node *ts.Node, function *Function) {
	list := s.field(node, "parameters")

	switch single := s.field(node, "parameter"); {
	case single != nil:
		function.Params = []Param{{Name: s.text(single), Pos: s.pos(single)}}
		function.Slots = 1
	case s.language == Python:
		params := s.statements(list)
		if function.Method && len(params) > 0 && !s.static(node) {
			function.Self, params = true, params[1:]
		}

		s.pythonParameters(params, function)
	default:
		function.Self = function.Method && !s.hasChild(node, "static")

		for _, param := range s.statements(list) {
			if strings.HasPrefix(s.text(param), "...") {
				function.Rest = true
			} else {
				s.tsParameter(param, function)
			}
		}
	}
}

func (s *scriptWalker) pythonParameters(params []*ts.Node, function *Function) {
	keywords := false

	for _, param := range params {
		switch text := s.text(param); {
		case text == "/":
		case strings.HasPrefix(text, "*"):
			function.Rest = function.Rest || text != "*" && !strings.HasPrefix(text, "**")
			keywords = true
		default:
			s.pythonParameter(param, function, keywords)
		}
	}
}

func (s *scriptWalker) static(node *ts.Node) bool {
	parent := node.Parent()

	return parent.Type(s.grammar) == pyDecoratedNode &&
		strings.HasPrefix(s.text(parent), "@staticmethod")
}

func (s *scriptWalker) pythonParameter(node *ts.Node, function *Function, keyword bool) {
	name := s.field(node, nameField)
	if name == nil {
		name = node
		if node.Type(s.grammar) == "typed_parameter" {
			name = node.NamedChild(0)
		}
	}

	param := Param{
		Name: s.text(name), Key: s.text(name), Pos: s.pos(name),
		Slot: function.Slots, Type: s.typeName(node),
	}

	if keyword {
		param.Slot = keywordSlot
	} else {
		function.Slots++
	}

	s.defaultValue(&param, s.field(node, valueField))
	function.Params = append(function.Params, param)
}

func (s *scriptWalker) defaultValue(param *Param, value *ts.Node) {
	if value != nil {
		param.Optional, param.Default = true, s.oneLine(value)
	}

	param.Bool = scBool.MatchString(param.Default) || scBool.MatchString(param.Type)
}

func (s *scriptWalker) tsParameter(node *ts.Node, function *Function) {
	pattern := s.field(node, "pattern")
	if pattern == nil || pattern.Type(s.grammar) == tsThisNode {
		return
	}

	slot := function.Slots
	function.Slots++

	if pattern.Type(s.grammar) == scObjectPattern {
		for _, field := range s.statements(pattern) {
			s.fieldParameter(field, slot, function)
		}

		return
	}

	param := Param{
		Name: s.text(pattern), Pos: s.pos(pattern), Slot: slot, Type: s.typeName(node),
		Optional: node.Type(s.grammar) == "optional_parameter", Default: undefinedValue,
	}
	s.defaultValue(&param, s.field(node, valueField))
	function.Params = append(function.Params, param)
}

// fieldParameter adds a field that the function takes from an object. The
// compiler reports a call that leaves out a required one.
func (s *scriptWalker) fieldParameter(node *ts.Node, slot int, function *Function) {
	param := Param{Slot: slot, Field: true, Optional: true, Default: undefinedValue}
	name, value := node, (*ts.Node)(nil)

	switch node.Type(s.grammar) {
	case "shorthand_property_identifier_pattern":
	case "object_assignment_pattern":
		name, value = s.field(node, "left"), s.field(node, "right")
	case "pair_pattern":
		param.Key, name = s.text(s.field(node, "key")), s.field(node, valueField)
		if name.Type(s.grammar) == "assignment_pattern" {
			name, value = s.field(name, "left"), s.field(name, "right")
		}
	default:
		return
	}

	param.Name, param.Pos = s.text(name), s.pos(name)
	if param.Key == "" {
		param.Key = param.Name
	}

	s.defaultValue(&param, value)
	function.Params = append(function.Params, param)
}

// dataclass returns the constructor that Python writes from the fields.
func (s *scriptWalker) dataclass(class *ts.Node) *Function {
	parent := class.Parent()
	if s.file.Test || parent.Type(s.grammar) != pyDecoratedNode ||
		!pyDataclass.MatchString(s.text(parent)) {
		return nil
	}

	name, bases := s.field(class, nameField), s.field(class, "superclasses")
	function := &Function{
		Name:   s.text(name),
		Pos:    s.pos(name),
		Public: s.public(class, s.text(name)),
		// A base adds fields, and cls() is a call that no name shows.
		Fixed: bases != nil && bases.NamedChildCount() > 0 ||
			strings.Contains(s.text(class), "cls("),
	}

	for _, statement := range s.statements(s.field(class, "body")) {
		s.dataclassField(statement, function)
	}

	return function
}

func (s *scriptWalker) dataclassField(statement *ts.Node, function *Function) {
	if statement.Type(s.grammar) == statementNode {
		statement = statement.NamedChild(0)
	}

	typ, value := s.field(statement, "type"), s.field(statement, "right")
	if statement.Type(s.grammar) != pyAssignNode || typ == nil ||
		strings.Contains(s.text(typ), "ClassVar") ||
		value != nil && strings.Contains(s.text(value), "init=False") {
		return
	}

	field := s.field(statement, "left")
	param := Param{
		Name: s.text(field), Key: s.text(field), Pos: s.pos(field), Slot: function.Slots,
		Type: s.typeName(statement), Stored: true,
	}
	s.defaultValue(&param, value)
	function.Params = append(function.Params, param)
	function.Slots++
}

// result records whether the function returns a value to use, and the value
// if it is always the same.
func (s *scriptWalker) result(node *ts.Node, function *Function) {
	body, typ := s.field(node, "body"), s.text(s.field(node, "return_type"))
	if body == nil || !scBlocks[body.Type(s.grammar)] || scNoResult.MatchString(typ) ||
		s.language == TypeScript && scComponent.MatchString(function.Name) {
		return
	}

	values := s.returnValues(body)
	for value, known := range values {
		// Without a type, what another function returns can be nothing.
		if !scNothing.MatchString(value) && (known || typ != "") {
			function.Result = cmp.Or(typ, "value")
		}
	}

	if function.Result != "" && len(values) == 1 {
		function.Constant = s.constantAfterWork(s.statements(body), values)
	}
}

// constantAfterWork returns the only value of a function that ends with a
// return, if it is a constant and not all that the function has.
func (s *scriptWalker) constantAfterWork(statements []*ts.Node, values map[string]bool) string {
	for value := range values {
		if len(statements) > 1 && scConstant.MatchString(value) &&
			statements[len(statements)-1].Type(s.grammar) == returnNode {
			return value
		}
	}

	return ""
}

// returnValues returns the values of a function that is no generator, and
// whether each is more than what another function gives.
func (s *scriptWalker) returnValues(body *ts.Node) map[string]bool {
	values, generates := make(map[string]bool), false

	s.ownNodes(body, func(child *ts.Node) {
		switch kind := child.Type(s.grammar); {
		case kind == returnNode && child.NamedChildCount() > 0:
			value := child.NamedChild(0)
			values[s.oneLine(value)] = !scUnknown[value.Type(s.grammar)]
		case kind == returnNode:
			values[""] = false
		case scWaits[kind] && strings.HasPrefix(kind, "yield"):
			generates = true
		}
	})

	if generates {
		return nil
	}

	delete(values, tsThisNode)
	delete(values, ReceiverSlot)

	return values
}

// results counts the values of the tuple that the function returns.
func (s scriptSyntax) results(function *ts.Node) int {
	most := 0
	count := func(node *ts.Node) {
		kind := node.Type(s.grammar)
		if (kind == "tuple_type" || kind == "expression_list") &&
			!strings.Contains(s.text(node), "...") {
			most = max(most, node.NamedChildCount())
		}
	}

	if typ := s.field(function, "return_type"); typ != nil && s.language == TypeScript {
		s.contains(typ, func(node *ts.Node) bool {
			kind := node.Type(s.grammar)
			return kind == "function_type" || kind == "object_type" || kind == "array_type"
		}, func(node *ts.Node) bool {
			count(node)
			return false
		})
	}

	if body := s.field(function, "body"); body != nil && s.language == Python {
		s.ownNodes(body, func(node *ts.Node) {
			if node.Type(s.grammar) == returnNode && node.NamedChildCount() > 0 {
				count(node.NamedChild(0))
			}
		})
	}

	return most
}
