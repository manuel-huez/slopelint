package outline

import (
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// statements counts the statements under node: every node directly in a
// block, and *_statement nodes outside one, such as an unbraced if body or
// a switch case. The Python grammar puts bare expressions such as
// assignments in blocks, so node types alone would miss them.
func (w *walker) statements(node *ts.Node) int {
	count := 0
	inBlock := node.Type(w.grammar) == pyBlockNode || node.Type(w.grammar) == tsBlockNode

	for index := range node.NamedChildCount() {
		child := node.NamedChild(index)
		if kind := child.Type(w.grammar); !isComment(child.Type(w.grammar)) &&
			(inBlock || strings.HasSuffix(kind, "_statement")) {
			count += w.statementSize(child)
		} else if kind == rsMatchNode {
			count += w.caseSize(child)
		} else if !w.separateDef(child) {
			count += w.statements(child)
		}
	}

	return count
}

// statementSize counts node and the statements it holds. A switch or match
// counts one per case plus its longest case: a table of short cases reads
// case by case.
func (w *walker) statementSize(node *ts.Node) int {
	if w.separateDef(node) {
		return 1
	}

	switch node.Type(w.grammar) {
	case tsSwitchNode, "match_statement", rsMatchNode:
		return 1 + w.caseSize(node)
	case rsAttributeNode, "empty_statement":
		return 0
	case rsLetNode:
		// `let ... else { return }` is one step, as a Go error check is.
		if other := w.field(node, rsElseField); other != nil && w.statements(other) == 1 {
			return w.statements(node)
		}
	}

	return 1 + w.statements(node)
}

func (w *walker) caseSize(node *ts.Node) int {
	body := w.field(node, "body")
	if body == nil {
		return w.statements(node)
	}

	cases, longest := 0, 0

	for index := range body.NamedChildCount() {
		if clause := body.NamedChild(index); !isComment(clause.Type(w.grammar)) {
			cases++
			longest = max(longest, w.caseStatements(clause))
		}
	}

	return cases + longest
}

func (w *walker) caseStatements(clause *ts.Node) int {
	if body := w.field(clause, "consequence"); body != nil {
		return w.statements(body)
	}

	value := w.field(clause, "value")
	if clause.Type(w.grammar) == rsArmNode {
		if value.Type(w.grammar) == pyBlockNode {
			return w.statements(value)
		}

		return w.statementSize(value)
	}

	count := 0

	for index := range clause.NamedChildCount() {
		if child := clause.NamedChild(
			index,
		); child != value &&
			!isComment(child.Type(w.grammar)) {
			count += w.statementSize(child)
		}
	}

	return count
}

func (w *walker) largestStatements(node *ts.Node) []StatementBlock {
	body := w.field(node, "body")
	if body == nil {
		return nil
	}

	var blocks []StatementBlock

	for index := range body.NamedChildCount() {
		if child := body.NamedChild(index); !isComment(child.Type(w.grammar)) {
			blocks = append(blocks, StatementBlock{
				Line:       int(child.StartPoint().Row) + 1,
				Statements: w.statementSize(child),
			})
		}
	}

	return LargestStatements(blocks)
}

// movableClosures returns the closures in a named function that use no name
// the function declares, so they can move out of it.
func (w *walker) movableClosures(node, anchor *ts.Node) []StatementBlock {
	body := w.field(node, "body")
	if anchor == nil || body == nil {
		return nil
	}

	declared := make(map[string]bool)
	w.declaredNames(node, declared)

	var closures []StatementBlock

	var visit func(*ts.Node)

	visit = func(current *ts.Node) {
		for index := range current.NamedChildCount() {
			child := current.NamedChild(index)
			if w.separateDef(child) {
				continue
			}

			if !w.closureNode(child) {
				visit(child)
				continue
			}

			if w.usesAny(child, w.field(child, nameField), declared) {
				visit(child)
				continue
			}

			closures = append(closures, StatementBlock{
				Line:       int(child.StartPoint().Row) + 1,
				Statements: w.statements(child),
			})
		}
	}

	visit(body)

	return LargestStatements(closures)
}

func (s syntax) closureNode(node *ts.Node) bool {
	switch node.Type(s.grammar) {
	case tsArrowNode, tsFuncExprNode, tsGeneratorExpr, pyLambdaNode, pyFunctionNode:
		return true
	default:
		return false
	}
}

// declaredNames collects the parameter and local names of a function,
// without those of the closures inside it.
func (s syntax) declaredNames(node *ts.Node, names map[string]bool) {
	add := func(each *ts.Node) { names[s.text(each)] = true }

	if params := s.field(node, "parameters"); params != nil {
		s.identifiers(params, add)
	}

	var visit func(*ts.Node)

	visit = func(current *ts.Node) {
		for index := range current.NamedChildCount() {
			child := current.NamedChild(index)

			switch child.Type(s.grammar) {
			case tsDeclaratorNode, pyFunctionNode, tsFuncDeclNode, pyClassNode:
				if name := s.field(child, nameField); name != nil {
					s.identifiers(name, add)
				}
			case pyAssignNode, "augmented_assignment", forNode, tsForInNode:
				if left := s.field(child, "left"); left != nil {
					s.identifiers(left, add)
				}
			}

			if !s.closureNode(child) {
				visit(child)
			}
		}
	}

	visit(s.field(node, "body"))
}

// usesAny reports whether node uses one of names, outside skip, the name of
// a nested def.
func (w *walker) usesAny(node, skip *ts.Node, names map[string]bool) bool {
	if node == skip {
		return false
	}

	if node.Type(w.grammar) == identifierNode && names[w.text(node)] {
		return true
	}

	for index := range node.NamedChildCount() {
		if w.usesAny(node.NamedChild(index), skip, names) {
			return true
		}
	}

	return false
}

// markSeparateDefs records each def nested in a Python function that the
// function passes as a callback or calls from two or more places. Such a def
// is the merged repeat, so it counts as its own function, not toward scope.
func (w *walker) markSeparateDefs(node, scope *ts.Node) {
	for index := range node.NamedChildCount() {
		child := node.NamedChild(index)

		switch child.Type(w.grammar) {
		case pyFunctionNode:
			if scope != nil && w.reusedIn(scope, child) {
				w.separateDefs[child.StartByte()] = true
			}

			w.markSeparateDefs(child, child)
		case pyClassNode:
			w.markSeparateDefs(child, nil)
		default:
			w.markSeparateDefs(child, scope)
		}
	}
}

// reusedIn reports whether scope, outside def itself, calls def from two or
// more places or uses it as a value.
func (w *walker) reusedIn(scope, def *ts.Node) bool {
	name := w.text(w.field(def, nameField))
	refs, calls := 0, 0

	var visit func(*ts.Node)

	visit = func(node *ts.Node) {
		if node.StartByte() == def.StartByte() && node.Type(w.grammar) == pyFunctionNode {
			return
		}

		switch node.Type(w.grammar) {
		case identifierNode:
			if w.text(node) == name {
				refs++
			}
		case pyCallNode:
			if callee := w.field(node, "function"); callee != nil &&
				callee.Type(w.grammar) == identifierNode && w.text(callee) == name {
				calls++
			}
		}

		for index := range node.NamedChildCount() {
			visit(node.NamedChild(index))
		}
	}

	visit(w.field(scope, "body"))

	return calls >= 2 || refs > calls
}

func (w *walker) separateDef(node *ts.Node) bool {
	kind := node.Type(w.grammar)

	// A nested Rust fn cannot use the names around it.
	return kind == rsFunctionNode || w.separateDefs[node.StartByte()] && kind == pyFunctionNode
}
