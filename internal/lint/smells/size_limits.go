package smells

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/outline"
	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

const (
	ownerFileLineLimit = 1000
	funcStatementLimit = 40
	funcParamLimit     = 6
	funcResultLimit    = 3
	typeMethodLimit    = 40
)

// OutlineFinding is one finding in files[File] of a CheckSizes call.
type OutlineFinding struct {
	File    int
	Pos     outline.Pos
	Kind    string
	Message string
}

// CheckSizes reports size limits for files that share method owners: one Go
// package, or one TypeScript, Python or Rust file. Test files get only the file
// limit; generated files get none but still declare types.
func CheckSizes(files []outline.File) []OutlineFinding {
	var findings []OutlineFinding

	methods := make(map[string]int)
	methodFiles := make(map[string]map[int]struct{})

	for index, file := range files {
		if file.Generated {
			continue
		}

		if file.Lines > ownerFileLineLimit {
			findings = append(findings, OutlineFinding{
				File: index,
				Pos:  file.Start,
				Kind: "oversized_owner_file",
				Message: fmt.Sprintf(
					"source file has %d lines",
					file.Lines,
				),
			})
		}

		if file.Test {
			continue
		}

		for _, fn := range file.Funcs {
			if fn.Test {
				continue
			}

			for _, finding := range funcOutlineFindings(fn) {
				finding.File = index
				findings = append(findings, finding)
			}

			if !fn.Literal && fn.Receiver != "" {
				methods[fn.Receiver]++

				if methodFiles[fn.Receiver] == nil {
					methodFiles[fn.Receiver] = make(map[int]struct{})
				}

				methodFiles[fn.Receiver][index] = struct{}{}
			}
		}
	}

	return append(findings, godReceiverFindings(files, methods, methodFiles)...)
}

func godReceiverFindings(
	files []outline.File,
	methods map[string]int,
	methodFiles map[string]map[int]struct{},
) []OutlineFinding {
	graph := typeGraph{
		embeds:    make(map[string][]string),
		fields:    make(map[string][]string),
		embedders: make(map[string][]string),
		methods:   methods,
	}

	for _, file := range files {
		for _, typ := range file.Types {
			graph.embeds[typ.Name] = typ.Embeds
			graph.fields[typ.Name] = typ.Fields

			for _, embedded := range typ.Embeds {
				graph.embedders[embedded] = append(graph.embedders[embedded], typ.Name)
			}
		}
	}

	// A part counted inside another type is reported with that type, so a
	// chain of embedded parts yields one finding at its outermost type.
	promoted := make(map[string]map[string]int)
	counted := make(map[string]bool)

	for name := range graph.embeds {
		promoted[name] = graph.promoted(name)
		for part := range promoted[name] {
			counted[part] = true
		}
	}

	var findings []OutlineFinding

	for index, file := range files {
		for _, typ := range file.Types {
			own := methods[typ.Name]
			embedded := promoted[typ.Name]

			total := own
			for _, count := range embedded {
				total += count
			}

			if file.Test || counted[typ.Name] || total <= typeMethodLimit {
				continue
			}

			findings = append(findings, OutlineFinding{
				File: index,
				Pos:  typ.Pos,
				Kind: "god_receiver",
				Message: godReceiverMessage(
					typ.Name,
					own,
					total,
					len(methodFiles[typ.Name]),
					embedded,
				),
			})
		}
	}

	return findings
}

type typeGraph struct {
	embeds    map[string][]string
	fields    map[string][]string
	embedders map[string][]string
	methods   map[string]int
}

// promoted counts the methods each embedded type adds to name, nested embeds
// included. A type that something outside name's own parts also embeds is a
// shared helper, not a piece of name split off, so it adds nothing.
func (g typeGraph) promoted(name string) map[string]int {
	parts := map[string]bool{name: true}
	stack := []string{name}

	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for _, next := range slices.Concat(g.embeds[current], g.fields[current]) {
			if !parts[next] {
				parts[next] = true
				stack = append(stack, next)
			}
		}
	}

	counts := make(map[string]int)
	seen := map[string]bool{name: true}
	stack = []string{name}

	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for _, embedded := range g.embeds[current] {
			shared := slices.ContainsFunc(g.embedders[embedded], func(embedder string) bool {
				return !parts[embedder]
			})
			// Script bases may be imported; only declared types count.
			_, declared := g.embeds[embedded]
			if seen[embedded] || shared || !declared {
				continue
			}

			seen[embedded] = true
			counts[embedded] = g.methods[embedded]
			stack = append(stack, embedded)
		}
	}

	return counts
}

func godReceiverMessage(name string, own, total, fileCount int, embedded map[string]int) string {
	files := fmt.Sprintf("%d files", fileCount)
	if fileCount == 1 {
		files = "1 file"
	}

	var parts []string

	for _, embed := range slices.Sorted(maps.Keys(embedded)) {
		if embedded[embed] > 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", embed, embedded[embed]))
		}
	}

	if len(parts) == 0 {
		return fmt.Sprintf("type %q has %d methods in %s", name, total, files)
	}

	if own == 0 {
		return fmt.Sprintf(
			"type %q has %d methods, all from %s",
			name,
			total,
			strings.Join(parts, ", "),
		)
	}

	return fmt.Sprintf(
		"type %q has %d methods: %d of its own in %s, plus those from %s",
		name, total, own, files, strings.Join(parts, ", "),
	)
}

func funcOutlineFindings(fn outline.Func) []OutlineFinding {
	var findings []OutlineFinding

	report := func(kind, format string, args ...any) {
		findings = append(
			findings,
			OutlineFinding{Pos: fn.Pos, Kind: kind, Message: fmt.Sprintf(format, args...)},
		)
	}

	// A literal's statements count toward the function that holds it.
	if fn.Literal {
		return findings
	}

	if fn.Params > funcParamLimit && !fn.Callback {
		report(
			"long_param_list",
			"function %q has %d parameters",
			fn.Name,
			fn.Params,
		)
	}

	if fn.Results > funcResultLimit {
		report("long_result_list",
			"function %q returns %d results",
			fn.Name, fn.Results,
		)
	}

	if fn.Body && fn.Statements > funcStatementLimit {
		report(
			"long_function",
			"function %q has %d statements%s%s",
			fn.Name,
			fn.Statements,
			largestStatementsText(fn.Largest),
			movableClosuresText(fn.Movable),
		)
	}

	return findings
}

func movableClosuresText(closures []outline.StatementBlock) string {
	switch len(closures) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf(
			"; the closure at %s uses nothing from the function, so it can move out",
			blockText(closures[0]),
		)
	default:
		return "; the closures at " + blockList(
			closures,
		) + " use nothing from the function, so they can move out"
	}
}

func blockText(block outline.StatementBlock) string {
	return fmt.Sprintf("line %d (%d)", block.Line, block.Statements)
}

func blockList(blocks []outline.StatementBlock) string {
	parts := make([]string, len(blocks))
	for index, block := range blocks {
		parts[index] = blockText(block)
	}

	if len(parts) == 1 {
		return parts[0]
	}

	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

func largestStatementsText(blocks []outline.StatementBlock) string {
	switch len(blocks) {
	case 0:
		return ""
	case 1:
		return "; the largest statement is at " + blockText(blocks[0])
	default:
		return "; the largest are at " + blockList(blocks)
	}
}

type sizeLimitCheck struct {
	ruleEnv
}

// check feeds the package to CheckSizes. Positions carry byte offsets so
// findings map back to token positions; lines follow //line directives as
// the rest of the Go report does.
func (l sizeLimitCheck) check() {
	production := make(map[*ast.File]bool, len(l.pkg.ProductionFiles))
	for _, file := range l.pkg.ProductionFiles {
		production[file] = true
	}

	files := make([]outline.File, len(l.pkg.Files))
	tokenFiles := make([]*token.File, len(l.pkg.Files))

	for index, file := range l.pkg.Files {
		tokenFiles[index] = l.pkg.FSet.File(file.Pos())
		files[index] = outline.File{
			Lines:     tokenFiles[index].LineCount(),
			Start:     l.outlinePos(file.Package),
			Test:      !production[file],
			Generated: ast.IsGenerated(file),
		}

		if production[file] {
			l.outlineDecls(file, &files[index])
		}
	}

	for _, finding := range CheckSizes(files) {
		l.report(tokenFiles[finding.File].Pos(finding.Pos.Offset), finding.Kind, finding.Message)
	}
}

func (l sizeLimitCheck) outlineDecls(file *ast.File, out *outline.File) {
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.GenDecl:
			if decl.Tok != token.TYPE {
				continue
			}

			for _, spec := range decl.Specs {
				if spec, ok := spec.(*ast.TypeSpec); ok {
					embeds, fields := l.structTypes(spec)
					out.Types = append(out.Types, outline.Type{
						Name:   spec.Name.Name,
						Pos:    l.outlinePos(spec.Name.Pos()),
						Embeds: embeds,
						Fields: fields,
					})
				}
			}
		case *ast.FuncDecl:
			if !out.Generated {
				out.Funcs = append(out.Funcs, l.outlineFuncs(decl)...)
			}
		}
	}
}

// structTypes names the package types a struct embeds, whose methods are
// promoted, and the ones its named fields hold, which make them its parts.
func (l sizeLimitCheck) structTypes(spec *ast.TypeSpec) ([]string, []string) {
	st, ok := spec.Type.(*ast.StructType)
	if !ok {
		return nil, nil
	}

	var embeds, fields []string

	for _, field := range st.Fields.List {
		typ := types.Unalias(l.pkg.TypesInfo.TypeOf(field.Type))
		if ptr, ok := typ.(*types.Pointer); ok {
			typ = types.Unalias(ptr.Elem())
		}

		named, ok := typ.(*types.Named)
		if !ok || named.Obj().Pkg() != l.pkg.TypesPkg {
			continue
		}

		if name := named.Origin().Obj().Name(); len(field.Names) == 0 {
			embeds = append(embeds, name)
		} else {
			fields = append(fields, name)
		}
	}

	return embeds, fields
}

// outlineFuncs outlines fn, and apart from it each closure fn keeps in a
// local and calls from two or more places: such a closure is the merged
// repeat, so it counts as its own function, not toward fn.
func (l sizeLimitCheck) outlineFuncs(fn *ast.FuncDecl) []outline.Func {
	size := funcSize{info: l.pkg.TypesInfo, separate: l.reusedClosures(fn.Body)}
	signature := l.pkg.TypesInfo.Defs[fn.Name].(*types.Func).Signature()
	out := outline.Func{
		Name:       fn.Name.Name,
		Pos:        l.outlinePos(fn.Name.Pos()),
		Statements: size.block(fn.Body),
		Largest:    l.largestStatements(size, fn.Body),
		Movable:    l.movableClosures(size, fn),
		Params:     funcParamCount(fn.Type.Params),
		Results:    resultCount(signature),
		Body:       fn.Body != nil,
		Receiver:   l.receiverName(signature),
	}

	funcs := []outline.Func{out}

	for lit, name := range size.separate {
		funcs = append(funcs, outline.Func{
			Name:       name,
			Pos:        l.outlinePos(lit.Pos()),
			Statements: size.block(lit.Body),
			Largest:    l.largestStatements(size, lit.Body),
			Params:     funcParamCount(lit.Type.Params),
			Results:    resultCount(l.pkg.TypesInfo.TypeOf(lit).(*types.Signature)),
			Body:       true,
		})
	}

	return funcs
}

// Check the generated signature and body, including any locals that
// now have to be returned to the caller.
func helperFits(p rewrite.Package, fn *ast.FuncDecl) bool {
	check := sizeLimitCheck{
		newRuleEnv(&Package{FSet: p.FSet, TypesPkg: p.TypesPkg, TypesInfo: p.TypesInfo}),
	}
	for _, part := range check.outlineFuncs(fn) {
		if len(funcOutlineFindings(part)) != 0 {
			return false
		}
	}

	return true
}

// resultCount counts results without a trailing error: that is how Go
// reports failure, not another value to group.
func resultCount(signature *types.Signature) int {
	count := signature.Results().Len()
	if count > 0 && isErrorType(signature.Results().At(count-1).Type()) {
		count--
	}

	return count
}

// receiverName names the type that owns a method. A plain function that
// takes a pointer to a package type first is a method in all but name, so
// turning methods into such functions does not shrink the type.
func (l sizeLimitCheck) receiverName(signature *types.Signature) string {
	owner := methodOwnerTypeName(l.pkg.TypesPkg, signature)
	if owner == nil {
		owner = pointerParamOwner(l.pkg.TypesPkg, signature)
	}

	if owner == nil {
		return ""
	}

	return owner.Name()
}

func (l sizeLimitCheck) outlinePos(pos token.Pos) outline.Pos {
	position := l.pkg.FSet.Position(pos)

	return outline.Pos{Offset: position.Offset, Line: position.Line, Column: position.Column}
}

// funcSize counts the statements in a function, nested blocks and closures
// included. Blocks only group statements, a switch counts one per case plus
// its longest case, since a table of short cases reads case by case, and an
// error check that only returns counts as one statement. Closures in
// separate count apart.
const reusedClosureCalls = 2

type funcSize struct {
	info     *types.Info
	separate map[*ast.FuncLit]string
}

func (s funcSize) block(body *ast.BlockStmt) int {
	if body == nil {
		return 0
	}

	count := 0
	for _, stmt := range body.List {
		count += s.stmt(stmt)
	}

	return count
}

func (s funcSize) stmt(stmt ast.Stmt) int {
	switch stmt := stmt.(type) {
	case nil, *ast.EmptyStmt:
		return 0
	case *ast.BlockStmt:
		return s.block(stmt)
	case *ast.SwitchStmt:
		return 1 + s.stmt(stmt.Init) + s.clauses(stmt.Body)
	case *ast.TypeSwitchStmt:
		return 1 + s.stmt(stmt.Init) + s.clauses(stmt.Body)
	case *ast.SelectStmt:
		return 1 + s.clauses(stmt.Body)
	case *ast.IfStmt:
		if ret := s.errorReturn(stmt); ret != nil {
			return s.stmt(stmt.Init) + s.stmt(ret)
		}
	}

	count := 1

	ast.Inspect(stmt, func(node ast.Node) bool {
		if lit, ok := node.(*ast.FuncLit); ok && s.separate[lit] != "" {
			return false
		}

		inner, ok := node.(ast.Stmt)
		if !ok || inner == stmt {
			return true
		}

		count += s.stmt(inner)

		return false
	})

	return count
}

// errorReturn returns the only statement of an `if err != nil` check that
// only returns.
func (s funcSize) errorReturn(stmt *ast.IfStmt) *ast.ReturnStmt {
	if stmt.Else != nil || len(stmt.Body.List) != 1 || nonNilErrorCheck(s.info, stmt.Cond) == nil {
		return nil
	}

	ret, _ := stmt.Body.List[0].(*ast.ReturnStmt)

	return ret
}

func (s funcSize) clauses(body *ast.BlockStmt) int {
	longest := 0

	for _, clause := range body.List {
		var stmts []ast.Stmt

		switch clause := clause.(type) {
		case *ast.CaseClause:
			stmts = clause.Body
		case *ast.CommClause:
			stmts = append([]ast.Stmt{clause.Comm}, clause.Body...)
		}

		longest = max(longest, s.block(&ast.BlockStmt{List: stmts}))
	}

	return len(body.List) + longest
}

// reusedClosures maps each closure that body keeps in a local and calls from
// two or more places outside the closure itself to that local's name.
func (l sizeLimitCheck) reusedClosures(body *ast.BlockStmt) map[*ast.FuncLit]string {
	if body == nil {
		return nil
	}

	held := l.heldClosures(body)
	calls := make(map[*ast.FuncLit]int)

	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}

		ident, _ := ast.Unparen(call.Fun).(*ast.Ident)

		lit := held[l.pkg.TypesInfo.Uses[ident]]
		if lit != nil && (call.Pos() < lit.Pos() || call.Pos() >= lit.End()) {
			calls[lit]++
		}

		return true
	})

	separate := make(map[*ast.FuncLit]string)

	for obj, lit := range held {
		if calls[lit] >= reusedClosureCalls {
			separate[lit] = obj.Name()
		}
	}

	return separate
}

func (l sizeLimitCheck) heldClosures(body *ast.BlockStmt) map[types.Object]*ast.FuncLit {
	held := make(map[types.Object]*ast.FuncLit)
	hold := func(name *ast.Ident, value ast.Expr) {
		if lit, ok := ast.Unparen(value).(*ast.FuncLit); ok && name != nil {
			held[l.pkg.TypesInfo.ObjectOf(name)] = lit
		}
	}

	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.AssignStmt:
			if len(node.Lhs) == len(node.Rhs) {
				for index, name := range node.Lhs {
					ident, _ := name.(*ast.Ident)
					hold(ident, node.Rhs[index])
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == len(node.Values) {
				for index, name := range node.Names {
					hold(name, node.Values[index])
				}
			}
		}

		return true
	})

	return held
}

func (l sizeLimitCheck) largestStatements(
	size funcSize,
	body *ast.BlockStmt,
) []outline.StatementBlock {
	if body == nil {
		return nil
	}

	blocks := make([]outline.StatementBlock, 0, len(body.List))

	for _, stmt := range body.List {
		blocks = append(blocks, outline.StatementBlock{
			Line:       l.pkg.FSet.Position(stmt.Pos()).Line,
			Statements: size.stmt(stmt),
		})
	}

	return outline.LargestStatements(blocks)
}

// movableClosures returns the closures in fn that use nothing fn declares,
// so they can move out of it and stop counting toward its size.
func (l sizeLimitCheck) movableClosures(size funcSize, fn *ast.FuncDecl) []outline.StatementBlock {
	if fn.Body == nil {
		return nil
	}

	var closures []outline.StatementBlock

	ast.Inspect(fn.Body, func(node ast.Node) bool {
		lit, ok := node.(*ast.FuncLit)
		if !ok {
			return true
		}

		if size.separate[lit] != "" {
			return false
		}

		if l.capturesFrom(lit, fn) {
			return true
		}

		closures = append(closures, outline.StatementBlock{
			Line:       l.pkg.FSet.Position(lit.Pos()).Line,
			Statements: size.block(lit.Body),
		})

		return false
	})

	return outline.LargestStatements(closures)
}

func (l sizeLimitCheck) capturesFrom(lit *ast.FuncLit, fn *ast.FuncDecl) bool {
	captures := false

	ast.Inspect(lit, func(node ast.Node) bool {
		ident, ok := node.(*ast.Ident)
		if !ok || captures {
			return !captures
		}

		obj := l.pkg.TypesInfo.Uses[ident]
		captures = obj != nil && obj.Pos() >= fn.Pos() && obj.Pos() < fn.End() &&
			(obj.Pos() < lit.Pos() || obj.Pos() >= lit.End())

		return !captures
	})

	return captures
}
