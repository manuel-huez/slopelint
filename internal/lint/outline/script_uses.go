package outline

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

var (
	scNoValues = setOf("new_expression jsx_closing_element jsx_opening_element " +
		"jsx_self_closing_element import_clause namespace_import dotted_name type type_query union_type")
	// scNames are the fields with a name that a node declares, calls or sets.
	scNames = strings.Fields("function name left pattern key")
	// scIndirect call the function that has them, as f.bind() and a task's
	// f.delay() do.
	scIndirect  = setOf("call apply bind delay apply_async remote map submit starmap")
	scOuter     = setOf("global_statement nonlocal_statement")
	scTyped     = setOf("type type_annotation")
	scModule    = regexp.MustCompile(`[\w@./-]+`)
	scImports   = setOf("import_statement import_from_statement future_import_statement")
	scLoads     = regexp.MustCompile(`^(await\s+)?(import|require)\(`)
	scExtension = regexp.MustCompile(`\.([cm]?[jt]sx?|py)$`)
)

// MainBody names the code that runs only when Python starts the file.
const MainBody = "__main__"

// use records a call, or a name that can pass a function on.
func (s *scriptWalker) use(node *ts.Node) {
	kind := node.Type(s.grammar)
	uses := s.file.Uses

	switch {
	case scCalls[kind]:
		s.recordCall(node)
	case kind == stringNode, kind == "template_string":
		// getattr, a mock or a registry can find a function by its name.
		if word := s.lastWord(node); word != "" && !s.exportList(node) {
			uses.Values[word] = true
		}
	case kind == identifierNode, kind == scShorthand, kind == "property_identifier":
		if s.passesOn(node, kind) {
			uses.Values[s.text(node)] = true
		}
	}
}

func (s *scriptWalker) recordCall(node *ts.Node) {
	name, args := s.arguments(node)
	if name == nil {
		return
	}

	pos := s.pos(name)
	known := s.known[pos.Offset]
	call := Call{
		Name: s.text(
			name,
		),
		Form:    s.imported.form(s.scriptSyntax, name),
		Pos:     pos,
		Args:    make(map[string]Argument, len(args)),
		Open:    s.spreads(node),
		Dropped: s.dropped(node),
		Test:    s.file.Test,
	}

	for slot, arg := range args {
		call.Args[slot] = Argument{Constant: s.constant(arg), Known: known[slot]}
		if slot[0] >= '0' && slot[0] <= '9' && !strings.Contains(slot, ".") {
			call.Count++
		}
	}

	s.file.Calls = append(s.file.Calls, call)
	s.modules.record(s, node, call.Name)
}

// importedNames are the names that an import, import() or require() binds.
type importedNames map[string]bool

func (n importedNames) form(s scriptSyntax, name *ts.Node) Form {
	parent := name.Parent()
	if kind := parent.Type(s.grammar); kind != tsMemberNode && kind != pyAttributeNode {
		return Bare
	}

	if n[s.text(parent.NamedChild(0))] {
		return Qualified
	}

	return OnValue
}

func (n importedNames) add(s scriptSyntax, node *ts.Node) {
	bound := node

	switch kind := node.Type(s.grammar); {
	case kind == tsDeclaratorNode && scLoads.MatchString(s.text(s.field(node, valueField))):
		bound = s.field(node, nameField)
	case !scImports[kind]:
		return
	}

	for _, name := range scModule.FindAllString(s.text(bound), -1) {
		n[name] = true
	}
}

// exportList reports a string of Python's __all__.
func (s *scriptWalker) exportList(node *ts.Node) bool {
	list := node.Parent()

	return list != nil && list.Parent() != nil &&
		s.text(s.field(list.Parent(), "left")) == "__all__"
}

// passesOn reports whether a name stands for the function itself here, not
// for a call to it, a declaration or a type.
func (s *scriptWalker) passesOn(node *ts.Node, kind string) bool {
	parent := node.Parent()
	parentKind := parent.Type(s.grammar)

	if parentKind == tsMemberNode || parentKind == pyAttributeNode {
		if parent.NamedChild(0) == node {
			return scIndirect[s.text(parent.NamedChild(parent.NamedChildCount()-1))]
		}

		name, _ := s.callee(parent.Parent())

		return name != node
	}

	switch {
	case scNoValues[parentKind], kind == "property_identifier", s.inType(parent):
		return false
	case parentKind == "import_specifier", parentKind == "export_specifier":
		return s.field(parent, "alias") != nil
	}

	for _, field := range scNames {
		if s.field(parent, field) == node {
			return false
		}
	}

	return true
}

// inType reports a Python annotation, where a class name is no value.
func (s *scriptWalker) inType(node *ts.Node) bool {
	for ; node != nil; node = node.Parent() {
		switch kind := node.Type(s.grammar); {
		case scTyped[kind]:
			return true
		case kind == statementNode, kind == pyBlockNode, scFunctions[kind], scCalls[kind]:
			return false
		}
	}

	return false
}

// reach records which code the names in each function and at the top of the
// file can reach. An import alone runs no function.
func (s *scriptWalker) reach(root *ts.Node) {
	reach := &s.file.Reach

	var visit func(node *ts.Node, words map[string]bool)

	visit = func(node *ts.Node, words map[string]bool) {
		kind := node.Type(s.grammar)

		switch {
		case scImports[kind]:
			s.loads(node)
			return
		case kind == ifNode && strings.Contains(s.text(s.field(node, conditionField)), MainBody):
			words = reach.body(MainBody)
		case strings.HasSuffix(kind, identifierNode):
			words[s.text(node)] = true
		case kind == stringNode && !strings.Contains(s.text(node), " "):
			s.loads(node)

			words[s.lastWord(node)] = true
		}

		if function := s.functions[node.StartByte()]; scFunctions[kind] && function != nil &&
			!function.Fixed {
			words = reach.body(function.Name)
		}

		for _, child := range s.namedChildren(node) {
			visit(child, words)
		}
	}

	if s.file.Test {
		visit(root, reach.Tests)
	} else {
		visit(root, reach.Open)
	}

	s.modules.addLoads(reach)
}

func (m moduleScan) addLoads(reach *Reach) {
	for base, patterns := range m.scans {
		if dir := m.dirs[base]; dir != "" && m.required[base] {
			for _, pattern := range patterns {
				reach.Loads[dir+pattern] = true
			}
		}
	}
}

// moduleScan links a recursive scan to a dynamic require through their
// common directory URL. An asset URL or a glob alone loads no modules.
type moduleScan struct {
	dirs     map[string]string
	scans    map[string][]string
	required map[string]bool
}

func (m moduleScan) record(s *scriptWalker, node *ts.Node, name string) {
	switch name {
	case "URL":
		dir := unquoteImportPath(s.text(s.argument(node, 0)))
		if strings.HasSuffix(dir, "/") && s.text(s.argument(node, 1)) == "import.meta.url" {
			m.dirs[s.text(s.field(node.Parent(), nameField))] = dir
		}
	case "require":
		url := s.argument(s.argument(node, 0), 0)
		file := s.argument(url, 0)

		if file != nil && file.Type(s.grammar) == identifierNode &&
			s.text(s.field(url, "constructor")) == "URL" {
			m.required[s.text(s.argument(url, 1))] = true
		}
	case "scan", "scanSync":
		glob := s.field(s.field(node, functionField), "object")
		pattern := unquoteImportPath(s.text(s.argument(glob, 0)))
		base := s.argument(s.argument(node, 0), 0)

		if base != nil && s.text(s.field(glob, "constructor")) == "Bun.Glob" &&
			strings.HasPrefix(pattern, "**/*.") {
			key := s.text(base)
			m.scans[key] = append(m.scans[key], pattern)
		}
	}
}

// lastWord returns the name that a string holds, as in "module.name".
func (s *scriptWalker) lastWord(node *ts.Node) string {
	word := scOneWord.FindStringSubmatch(s.text(node))
	if word == nil {
		return ""
	}

	return word[1][strings.LastIndexByte(word[1], '.')+1:]
}

// loads records the modules that an import or a path in node can run, by the
// last part of their path. Python also runs the packages around a module.
func (s *scriptWalker) loads(node *ts.Node) {
	if s.language == TypeScript {
		source := node
		if node.Type(s.grammar) == tsImportNode {
			if (&importCollector{s: s.syntax}).isTSTypeOnlyImport(node) {
				return
			}

			source = s.field(node, "source")
		}

		spec := scExtension.ReplaceAllString(unquoteImportPath(s.text(source)), "")
		if (strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")) &&
			path.Base(spec) == "index" {
			s.file.Reach.Loads[filepath.Join(filepath.Dir(s.walker.name), filepath.FromSlash(spec))] = true
			return
		}
	}

	for _, module := range scModule.FindAllString(s.text(node), -1) {
		names := []string{scExtension.ReplaceAllString(path.Base(module), "")}
		if s.language == Python {
			names = strings.Split(names[0], ".")
		}

		for _, name := range names {
			s.file.Reach.Loads[name] = true
		}
	}
}

// assignments finds the variables that settle on no single value.
func (s *scriptWalker) assignments(node *ts.Node) {
	kind := node.Type(s.grammar)

	if s.language == Python {
		s.pythonAssignments(node, kind)
		return
	}

	if !scBinds[kind] {
		return
	}

	for _, name := range s.boundNames(s.target(node)) {
		s.assigned[name] = true
		s.shared[name] = s.shared[name] || !s.declaredHere(node, name)
	}
}

// pythonAssignments counts the first value in a function as a declaration.
func (s *scriptWalker) pythonAssignments(node *ts.Node, kind string) {
	switch {
	case kind == pyFunctionNode:
		for _, name := range s.boundNames(s.field(node, "parameters")) {
			s.assigned[name+" in "+s.scope(node)] = true
		}
	case scOuter[kind]:
		for _, name := range s.namedChildren(node) {
			s.shared[s.text(name)] = true
		}
	case scBinds[kind] && kind != "for_in_clause", kind == forNode:
		for _, name := range s.boundNames(s.target(node)) {
			key := name + " in " + s.scope(node)
			s.assigned[name] = s.assigned[name] || s.assigned[key] || s.looped(node)
			s.assigned[key] = true
		}
	}
}

// boundNames returns the plain variables that a target binds.
func (s scriptSyntax) boundNames(target *ts.Node) []string {
	if target == nil {
		return nil
	}

	switch target.Type(s.grammar) {
	case identifierNode:
		return []string{s.text(target)}
	case tsMemberNode, pyAttributeNode, scSubscript, scTSSubscript:
		return nil
	}

	var names []string
	for _, child := range s.namedChildren(target) {
		names = append(names, s.boundNames(child)...)
	}

	return names
}

func (s *scriptWalker) function(node *ts.Node) *ts.Node {
	for node != nil && !scFunctions[node.Type(s.grammar)] {
		node = node.Parent()
	}

	return node
}

func (s *scriptWalker) scope(node *ts.Node) string {
	if function := s.function(node); function != nil {
		return s.pos(function).String()
	}

	return "module"
}

func (s *scriptWalker) looped(node *ts.Node) bool {
	for ; node != nil && !scFunctions[node.Type(s.grammar)]; node = node.Parent() {
		switch node.Type(s.grammar) {
		case forNode, "while_statement":
			return true
		}
	}

	return false
}

// declaredHere reports whether the function around node, or the top of the
// file, declares the variable.
func (s *scriptWalker) declaredHere(node *ts.Node, name string) bool {
	function := s.function(node)
	if function == nil {
		return true
	}

	found := false

	s.ownNodes(function, func(child *ts.Node) {
		switch child.Type(s.grammar) {
		case tsDeclaratorNode:
			for _, bound := range s.boundNames(s.field(child, nameField)) {
				found = found || bound == name
			}
		case tsForInNode:
			for _, bound := range s.boundNames(s.field(child, "left")) {
				found = found || bound == name
			}
		case "formal_parameters":
			found = found || strings.Contains(s.text(child), name)
		}
	})

	return found
}
