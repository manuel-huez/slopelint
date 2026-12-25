package outline

import (
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Shapes is what one file says about types, by name.
type Shapes struct {
	Declared []Shape
	Literals []Literal
	// Mentions are the names that the definition and impl blocks of each
	// production type use.
	Mentions map[string]map[string]bool
	// Changes marks the types with a method that changes them.
	Changes map[string]bool
	// Set and TestSet are the fields that production and test code can
	// change after construction, whatever their type.
	Set, TestSet map[string]bool
	// Read are the fields that production code reads.
	Read map[string]bool
	// Loose are the types that data from outside the code can fill.
	Loose map[string]bool
	// Work is each change to a field from outside its type.
	Work []FieldWork
}

// Shape is one struct, enum or trait of production code.
type Shape struct {
	Name   string
	Pos    Pos
	Public bool
	// Fields are those of a struct that only Rust code can fill.
	Fields []Field
}

// Field is one named field.
type Field struct {
	Name string
	Pos  Pos
	// Public is set for plain pub.
	Public bool
	// Shared marks a type that shared references can change.
	Shared bool
	// Optional marks a TypeScript field that a literal can leave out.
	Optional bool
}

// Literal is one struct expression.
type Literal struct {
	Type string
	Pos  Pos
	Test bool
	// Zero tells for each written field whether its value is the zero value.
	// A base expression is another value of the type, with its own literal.
	Zero map[string]bool
}

// FieldWork is one change to a field outside the methods of its type.
type FieldWork struct {
	Type, Field, Caller string
	Pos                 Pos
}

const rsStructNode = "struct_item"

var (
	rsZero = regexp.MustCompile(
		`^(0|0\.0|false|None|""|\[\]|vec!\[\]|String::new\(\)|Vec::new\(\)|\w*(Map|Set)::new\(\)|Default::default\(\)|(\w+::)*[A-Z]\w*::default\(\))$`,
	)
	// rsPlainDerives do not fill fields from data.
	rsPlainDerives = setOf("Debug Clone Copy Default PartialEq Eq Hash PartialOrd Ord Serialize")
	rsMutators     = setOf(
		"push push_back push_front push_str insert remove clear extend append pop pop_front pop_back " +
			"take replace retain drain truncate entry get_mut iter_mut sort sort_by sort_by_key " +
			"get_or_insert_with resize swap dedup",
	)
	rsTypeName = regexp.MustCompile(`^&?(?:'\w+ )?(?:mut )?(?:\w+::)*([A-Z]\w*)(?:<.*>)?$`)
)

// Reach are the words of a file by what can reach them.
type Reach struct {
	// Functions are the bodies of production functions, by name.
	Functions map[string]map[string]bool
	// Open is code that needs no call by name, such as a trait's method.
	Open  map[string]bool
	Tests map[string]bool
	// Loads names the modules that a TypeScript or Python file imports. Their
	// top level runs only then.
	Loads map[string]bool
}

// body returns the words of the functions called name.
func (reach *Reach) body(name string) map[string]bool {
	if reach.Functions[name] == nil {
		reach.Functions[name] = make(map[string]bool)
	}

	return reach.Functions[name]
}

func newReach() Reach {
	return Reach{
		Functions: make(map[string]map[string]bool),
		Open:      make(map[string]bool),
		Tests:     make(map[string]bool),
		Loads:     make(map[string]bool),
	}
}

// itemWords records the words of an item other than a use, module or impl,
// whose own items follow.
func (r *rustWalker) itemWords(item *ts.Node, attributes []*ts.Node) {
	words := &r.walker.file.Reach
	reached := words.Open

	if r.inTest || r.walker.file.Test {
		reached = words.Tests
	}

	for _, attribute := range attributes {
		r.addWords(reached, attribute)
	}

	switch item.Type(r.grammar) {
	case rsUseNode:
		// A new name for a function reaches it.
		if strings.Contains(r.text(item), " as ") {
			r.addWords(reached, item)
		}
	case rsModNode, rsImplNode, rsTraitNode, rsFunctionNode:
	default:
		r.addWords(reached, item)
	}
}

func (r *rustWalker) functionWords(fn *ts.Node, function *Function) {
	words := &r.walker.file.Reach

	switch {
	case r.inTest || r.walker.file.Test:
		r.addWords(words.Tests, fn)
	case function.Fixed:
		r.addWords(words.Open, fn)
	default:
		r.addWords(words.body(function.Name), r.field(fn, "body"))
	}
}

func (s syntax) addWords(set map[string]bool, node *ts.Node) {
	for _, word := range rsWord.FindAllString(s.text(node), -1) {
		set[word] = true
	}
}

func newShapes() Shapes {
	return Shapes{
		Mentions: make(map[string]map[string]bool),
		Changes:  make(map[string]bool),
		Set:      make(map[string]bool),
		TestSet:  make(map[string]bool),
		Read:     make(map[string]bool),
		Loose:    make(map[string]bool),
	}
}

func (r *rustWalker) declareType(item *ts.Node, attributes []*ts.Node) {
	switch item.Type(r.grammar) {
	case rsStructNode, "enum_item", rsTraitNode:
	case rsImplNode:
		if name := r.ownType(item); !r.inTest && !r.walker.file.Test {
			r.mention(name, item)
		}

		return
	default:
		return
	}

	if r.inTest || r.walker.file.Test {
		return
	}

	name := r.field(item, nameField)
	declared := Shape{
		Name: r.text(name), Pos: r.pos(name), Public: r.text(item.NamedChild(0)) == rsPublic,
	}
	r.mention(declared.Name, item)

	if body := r.field(item, "body"); body != nil && r.filledByCode(attributes) {
		declared.Fields = r.fields(body)
	}

	types := &r.walker.file.Shapes
	types.Declared = append(types.Declared, declared)
}

func (r *rustWalker) fields(body *ts.Node) []Field {
	var fields []Field

	attribute := false

	for _, child := range r.statements(body) {
		if child.Type(r.grammar) == rsAttributeNode {
			attribute = true
			continue
		}

		if name := r.field(
			child,
			nameField,
		); child.Type(r.grammar) == "field_declaration" &&
			!attribute {
			fields = append(fields, Field{
				Name: r.text(name), Pos: r.pos(name),
				Public: r.text(child.NamedChild(0)) == rsPublic,
				Shared: rsVolatile.MatchString(r.text(r.field(child, "type"))),
			})
		}

		attribute = false
	}

	return fields
}

// filledByCode reports whether no derive or attribute macro fills the fields.
func (r *rustWalker) filledByCode(attributes []*ts.Node) bool {
	for _, attribute := range attributes {
		switch r.attributeName(attribute) {
		case "derive":
			for _, name := range rsWord.FindAllString(r.text(attribute), -1) {
				if name != "derive" && !rsPlainDerives[name] {
					return false
				}
			}
		case "doc", "must_use", "allow", "expect", "non_exhaustive", "serde":
		default:
			return false
		}
	}

	return true
}

func (r *rustWalker) mention(name string, item *ts.Node) {
	types := &r.walker.file.Shapes
	if types.Mentions[name] == nil {
		types.Mentions[name] = make(map[string]bool)
	}

	r.contains(item, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		switch node.Type(r.grammar) {
		case "type_identifier":
			types.Mentions[name][r.text(node)] = true
		case rsScopedNode:
			// The last name of a path is a function or a variant.
			if path := r.field(
				node,
				"path",
			); path != nil &&
				path.Type(r.grammar) == identifierNode {
				types.Mentions[name][r.text(path)] = true
			}
		case rsSelfParam:
			if r.hasChild(node, rsMutableNode) {
				types.Changes[name] = true
			}
		}

		return false
	})
}

// ownType is the type that an impl block extends.
func (s rustSyntax) ownType(impl *ts.Node) string {
	name := s.implName(impl)
	if _, typ, ok := strings.Cut(name, " for "); ok {
		return typ
	}

	return name
}

func (r *rustWalker) typeUse(node *ts.Node) {
	types := &r.walker.file.Shapes
	test := r.walker.file.Test || r.walker.testCode.hold(r.pos(node).Line)

	set := types.Set
	if test {
		set = types.TestSet
	}

	switch node.Type(r.grammar) {
	case "struct_expression":
		types.Literals = append(types.Literals, r.literal(node, test))
	case "field_pattern":
		// A match on a mutable reference can change the field.
		set[r.text(r.field(node, nameField))] = true
	default:
		for name := range r.changedFields(node) {
			set[name] = true
		}
	}
}

func (r *rustWalker) literal(node *ts.Node, test bool) Literal {
	literal := Literal{Pos: r.pos(node), Test: test, Zero: make(map[string]bool)}

	name := rsWord.FindAllString(r.text(r.field(node, nameField)), -1)
	literal.Type = name[0]

	for _, word := range name {
		if word[0] >= 'A' && word[0] <= 'Z' {
			literal.Type = word
			break
		}
	}

	if literal.Type == rsSelfType {
		for owner := node.Parent(); owner != nil; owner = owner.Parent() {
			if owner.Type(r.grammar) == rsImplNode {
				literal.Type = r.ownType(owner)
				break
			}
		}
	}

	for _, field := range r.statements(r.field(node, "body")) {
		switch field.Type(r.grammar) {
		case "field_initializer":
			literal.Zero[r.text(r.field(field, "field"))] = rsZero.MatchString(
				r.oneLine(r.field(field, valueField)),
			)
		case "shorthand_field_initializer":
			literal.Zero[r.text(field)] = false
		}
	}

	return literal
}

// changedFields returns the fields on the path that node can change.
func (s rustSyntax) changedFields(node *ts.Node) map[string]bool {
	var target *ts.Node

	switch node.Type(s.grammar) {
	case tsAssignNode, "compound_assignment_expr":
		target = s.field(node, "left")
	case rsReference:
		if s.hasChild(node, rsMutableNode) {
			target = s.field(node, valueField)
		}
	case tsCallNode:
		if name, method := s.callee(node); method && !rsPureMethods[s.text(name)] {
			target = s.field(name.Parent(), valueField)
		}
	}

	names := make(map[string]bool)

	for target != nil {
		if target.Type(s.grammar) == rsFieldExprNode {
			names[s.text(s.field(target, "field"))] = true
		}

		target = target.NamedChild(0)
	}

	return names
}

// fieldWork records the changes that fn makes to the fields of a parameter
// of another type.
func (r *rustWalker) fieldWork(fn *ts.Node, function *Function) {
	body := r.field(fn, "body")
	if body == nil || r.inTest || r.walker.file.Test {
		return
	}

	types := r.otherTypes(fn)

	r.contains(body, func(*ts.Node) bool { return false }, func(node *ts.Node) bool {
		if name, method := r.callOrNil(node); method && !rsMutators[r.text(name)] {
			return false
		}

		for field := range r.changedFields(node) {
			if typ := types[r.firstField(node, field)]; typ != "" {
				work := &r.walker.file.Shapes.Work
				*work = append(*work, FieldWork{
					Type: typ, Field: field, Caller: function.Name, Pos: r.pos(node),
				})
			}
		}

		return false
	})
}

// otherTypes returns the type of each parameter, except the type that fn
// is a method of.
func (r *rustWalker) otherTypes(fn *ts.Node) map[string]string {
	own := rsSelfType
	if owner := fn.Parent().Parent(); owner != nil && owner.Type(r.grammar) == rsImplNode {
		own = r.ownType(owner)
	}

	types := make(map[string]string)

	for _, param := range r.statements(r.field(fn, "parameters")) {
		typ := rsTypeName.FindStringSubmatch(r.oneLine(r.field(param, "type")))
		if typ != nil && typ[1] != own && typ[1] != rsSelfType {
			types[r.text(r.field(param, rsPatternField))] = typ[1]
		}
	}

	return types
}

func (s rustSyntax) callOrNil(node *ts.Node) (*ts.Node, bool) {
	if node.Type(s.grammar) != tsCallNode {
		return nil, false
	}

	return s.callee(node)
}

// firstField returns the variable whose own field the path in node changes.
func (s rustSyntax) firstField(node *ts.Node, field string) string {
	variable := ""

	s.contains(node, func(*ts.Node) bool { return variable != "" }, func(child *ts.Node) bool {
		if child.Type(s.grammar) == rsFieldExprNode && s.text(s.field(child, "field")) == field {
			if value := s.field(child, valueField); value.Type(s.grammar) == identifierNode {
				variable = s.text(value)
			}
		}

		return false
	})

	return variable
}
