package outline

import (
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

var (
	scMutators = setOf("append extend insert remove pop clear update add discard setdefault sort " +
		"reverse push shift unshift splice set delete fill")
	scSetters = setOf("replace setattr")
	// scOutside reads data that the code did not write.
	scOutside = regexp.MustCompile(
		`\.json\(|JSON\.parse|\bparse\(|safeParse|\bfetch\(|postMessage|rows?\b|\.query`,
	)
	scTypes = setOf("class_declaration abstract_class_declaration interface_declaration " +
		"type_alias_declaration class_definition enum_declaration")
)

func (s *scriptWalker) shape(node *ts.Node) {
	shapes := &s.file.Shapes
	s.setFields(node)

	switch kind := node.Type(s.grammar); {
	case scTypes[kind]:
		s.declareShape(node, kind)
	case kind == scTypeName:
		if s.outside || s.loose(node) {
			shapes.Loose[s.text(node)] = true
		}
	case kind == tsMemberNode && !s.file.Test:
		shapes.Read[s.text(s.field(node, propertyField))] = true
	case kind == scObjectNode:
		if typ := s.literalType(node); typ != "" {
			shapes.Literals = append(
				shapes.Literals, Literal{Type: typ, Pos: s.pos(node), Test: s.file.Test},
			)
		}
	case scFunctions[kind] && !s.file.Test:
		s.fieldWork(node)
	}
}

func (s *scriptWalker) setFields(node *ts.Node) {
	set := s.file.Shapes.Set
	if s.file.Test {
		set = s.file.Shapes.TestSet
	}

	switch kind := node.Type(s.grammar); {
	case kind == scPairNode && s.language == TypeScript:
		set[strings.Trim(s.text(s.field(node, "key")), `"'`)] = true
	case kind == scShorthand, kind == scAttribute:
		name, _, _ := strings.Cut(s.text(node), "=")
		set[name] = true
	case kind == pyCallNode:
		if name, _ := s.callee(node); scSetters[s.text(name)] {
			for _, arg := range s.statements(s.field(node, argumentsField)) {
				set[strings.Trim(s.text(arg.NamedChild(0)), `"'`)] = true
				set[strings.Trim(s.text(arg), `"'`)] = true
			}
		}
	case scBinds[kind]:
		for _, name := range s.targetFields(node) {
			set[name] = true
		}
	}
}

// targetFields returns the fields on the path that an assignment changes.
func (s scriptSyntax) targetFields(node *ts.Node) []string {
	target := s.target(node)

	var names []string

	for target != nil {
		switch target.Type(s.grammar) {
		case tsMemberNode:
			names = append(names, s.text(s.field(target, propertyField)))
		case pyAttributeNode:
			names = append(names, s.text(s.field(target, pyAttributeNode)))
		}

		target = target.NamedChild(0)
	}

	return names
}

// loose reports a use of a type where the code does not show who fills it.
func (s scriptSyntax) loose(node *ts.Node) bool {
	parent := node.Parent()
	if parent.Type(s.grammar) != scAnnotation {
		return !scTypes[parent.Type(s.grammar)]
	}

	if owner := parent.Parent(); owner.Type(s.grammar) == tsDeclaratorNode {
		value := s.field(owner, valueField)
		return value == nil || value.Type(s.grammar) != scObjectNode
	}

	return false
}

func (s scriptSyntax) literalType(object *ts.Node) string {
	parent := object.Parent()

	switch parent.Type(s.grammar) {
	case tsDeclaratorNode:
		return s.typeName(parent)
	case tsParenNode, returnNode:
		for parent != nil && !scFunctions[parent.Type(s.grammar)] {
			parent = parent.Parent()
		}

		if parent != nil {
			return strings.Trim(s.text(s.field(parent, "return_type")), ": ")
		}
	}

	return ""
}

func (s *scriptWalker) declareShape(node *ts.Node, kind string) {
	name := s.field(node, nameField)
	if name == nil || s.file.Test {
		return
	}

	shapes := &s.file.Shapes
	shape := Shape{Name: s.text(name), Pos: s.pos(name), Public: s.public(node, s.text(name))}

	mentions := make(map[string]bool)
	shapes.Mentions[shape.Name] = mentions

	s.contains(node, func(*ts.Node) bool { return false }, func(child *ts.Node) bool {
		if kind := child.Type(s.grammar); kind == scTypeName || kind == identifierNode {
			mentions[s.text(child)] = true
		}

		return false
	})

	if kind == "interface_declaration" {
		shape.Fields = s.interfaceFields(s.field(node, "body"))
	} else if strings.HasPrefix(kind, "class") || strings.HasPrefix(kind, "abstract") {
		shape.Fields = s.classFields(node, shape.Name)
	}

	shapes.Declared = append(shapes.Declared, shape)
}

func (s *scriptWalker) interfaceFields(body *ts.Node) []Field {
	var fields []Field

	for _, child := range s.statements(body) {
		if name := s.field(child, nameField); child.Type(s.grammar) == "property_signature" {
			fields = append(fields, Field{
				Name: s.text(name), Pos: s.pos(name), Optional: s.hasChild(child, "?"),
				// Other code can count on a method or a union that includes nothing.
				Shared: strings.Contains(s.text(s.field(child, "type")), "never"),
			})
		}
	}

	return fields
}

// classFields returns the fields a class declares or sets on itself, and
// marks a class whose own methods change them after construction.
func (s *scriptWalker) classFields(class *ts.Node, name string) []Field {
	var fields []Field

	seen := make(map[string]bool)
	add := func(node *ts.Node) {
		if field := s.text(node); !seen[field] {
			seen[field] = true
			fields = append(fields, Field{Name: field, Pos: s.pos(node)})
		}
	}

	for _, member := range s.statements(s.field(class, "body")) {
		if member.Type(s.grammar) == tsFieldNode {
			add(s.field(member, nameField))
		}
	}

	s.contains(class, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		for _, field := range s.changedFields(node, setOf("this self")) {
			add(field)

			method := s.function(node)
			for method != nil && s.owner(method) == nil {
				method = s.function(method.Parent())
			}

			if method != nil {
				called := s.text(s.field(method, nameField))
				s.file.Shapes.Changes[name] = s.file.Shapes.Changes[name] ||
					called != pyConstructor && called != tsConstructor
			}
		}

		return false
	})

	return fields
}

func (s scriptSyntax) changedFields(node *ts.Node, variables map[string]bool) []*ts.Node {
	var (
		target *ts.Node
		fields []*ts.Node
	)

	if scBinds[node.Type(s.grammar)] {
		target = s.target(node)
	} else if name, method := s.callee(node); method && scMutators[s.text(name)] {
		target = name.Parent().NamedChild(0)
	}

	for target != nil {
		object := target.NamedChild(0)
		if kind := target.Type(s.grammar); (kind == tsMemberNode || kind == pyAttributeNode) &&
			variables[s.text(object)] {
			fields = append(fields, target.NamedChild(target.NamedChildCount()-1))
		}

		target = object
	}

	return fields
}

func (s *scriptWalker) fieldWork(fn *ts.Node) {
	function := s.functions[fn.StartByte()]
	if function == nil {
		return
	}

	own := ""
	if class := s.owner(fn); class != nil {
		own = s.text(s.field(class, nameField))
	}

	for _, param := range function.Params {
		if param.Type == "" || param.Type == own || param.Field || param.Stored {
			continue
		}

		s.contains(
			s.field(fn, "body"),
			func(*ts.Node) bool { return false },
			func(node *ts.Node) bool {
				for _, field := range s.changedFields(node, map[string]bool{param.Name: true}) {
					s.file.Shapes.Work = append(s.file.Shapes.Work, FieldWork{
						Type:   param.Type,
						Field:  s.text(field),
						Caller: function.Name,
						Pos:    s.pos(node),
					})
				}

				return false
			},
		)
	}
}
