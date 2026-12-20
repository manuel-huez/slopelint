package deadcode

import (
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// Declarations shares source facts between behavior proofs and the
// subsequent liveness analysis of the same selected packages.
type Declarations struct {
	packages []*Package
	graph    *deadCodeGraph
	linked   map[string]bool
}

// A linkname can appear apart from the declaration and on only one
// side. Neither symbol's callers are fully represented in the Go AST.
func linkedNames(pkgs []*Package) map[string]bool {
	names := make(map[string]bool)

	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}

		for _, file := range pkg.Files {
			for _, group := range file.Comments {
				for _, comment := range group.List {
					if strings.HasPrefix(comment.Text, "//go:linkname") {
						addLinkedNames(names, pkg.ImportPath, comment.Text)
					}
				}
			}
		}
	}

	return names
}

func addLinkedNames(names map[string]bool, pkgPath, comment string) {
	words := strings.Fields(comment)
	if len(words) < 2 || words[0] != "//go:linkname" {
		return
	}

	local, remote := words[1], words[2:]

	names[pkgPath+"."+local] = true
	if len(remote) == 1 {
		names[remote[0]] = true
	}
}

// The linker puts the package before the receiver, unlike Func.FullName.
func (index Declarations) linkedFunc(fn *types.Func) bool {
	if len(index.linked) == 0 {
		return false
	}

	recv := deadCodeFuncReceiver(fn)
	if recv == nil {
		return index.linked[fn.FullName()]
	}

	prefix := fn.Pkg().Path() + "."
	name := recv.Obj().Name()
	suffix := "." + fn.Name()
	// A value method can have a wrapper for the pointer method set.
	return index.linked[prefix+name+suffix] || index.linked[prefix+"(*"+name+")"+suffix]
}

func exportedToHost(fn *ast.FuncDecl) bool {
	if fn.Doc == nil {
		return false
	}

	for _, c := range fn.Doc.List {
		if strings.HasPrefix(c.Text, "//export ") || strings.HasPrefix(c.Text, "//go:wasmexport ") {
			return true
		}
	}

	return false
}

func (index Declarations) addPackageDecls(l *packageLinter, mode deadCodeMode) {
	l.forEachProductionDecl(func(decl ast.Decl) {
		if _, ok := l.pkg.GeneratedDecls[decl]; ok {
			index.addRootUses(l, decl)
			return
		}

		index.addDecl(l, decl, mode)
	})
}

func (index Declarations) addRootUses(l *packageLinter, node ast.Node) {
	index.graph.rootUses = append(index.graph.rootUses, deadCodeRootUse{pkg: l.pkg, node: node})
}

func (index Declarations) addDecl(l *packageLinter, decl ast.Decl, mode deadCodeMode) {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		index.addFuncDecl(l, decl, mode)
	case *ast.GenDecl:
		index.addGenDecl(l, decl, mode)
	}
}

func (index Declarations) addFuncDecl(
	l *packageLinter,
	fn *ast.FuncDecl,
	mode deadCodeMode,
) {
	obj, _ := l.pkg.TypesInfo.Defs[fn.Name].(*types.Func)

	if l.keepFuncLive(fn, obj, mode) || index.linkedFunc(obj) || exportedToHost(fn) {
		index.addRootUses(l, fn)

		if mode == deadCodePrivate && obj != nil {
			index.addConstraintMethodRoots(l.pkg.TypesPkg, obj.Signature().TypeParams())
		}

		return
	}

	index.addFuncCandidate(l.pkg, obj, fn, deadCodeFuncKind(fn))
}

func (l *packageLinter) keepFuncLive(
	fn *ast.FuncDecl,
	obj *types.Func,
	mode deadCodeMode,
) bool {
	return obj == nil ||
		!l.reportableFuncForMode(fn, mode) ||
		isErrorHookMethod(obj) ||
		l.isMarkerMethod(fn, obj)
}

func (l *packageLinter) reportableFuncForMode(
	fn *ast.FuncDecl,
	mode deadCodeMode,
) bool {
	if fn.Body == nil || fn.Name.Name == initFuncName {
		return false
	}

	if l.pkg.Name == mainPkgName && fn.Name.Name == mainPkgName {
		return false
	}

	return reportableDeadCodeNameForMode(fn.Name.Name, mode)
}

func deadCodeFuncKind(fn *ast.FuncDecl) string {
	if fn.Recv != nil {
		return "method"
	}

	return "function"
}

var errorHookParamTypeNames = map[string]string{
	"Is": "error",
	"As": "any",
}

func isErrorHookMethod(fn *types.Func) bool {
	sig := fn.Type().(*types.Signature)

	recv := sig.Recv()
	if recv == nil {
		return false
	}

	if !receiverCanBeError(recv.Type()) {
		return false
	}

	if fn.Name() == "Unwrap" {
		return unwrapHookSignature(sig)
	}

	paramTypeName, ok := errorHookParamTypeNames[fn.Name()]
	if !ok {
		return false
	}

	params := sig.Params()
	if tupleLen(params) != 1 {
		return false
	}

	results := sig.Results()
	if tupleLen(results) != 1 {
		return false
	}

	result, ok := types.Unalias(results.At(0).Type()).Underlying().(*types.Basic)
	if !ok {
		return false
	}

	if result.Kind() != types.Bool {
		return false
	}

	return typeIsUniverseType(params.At(0).Type(), paramTypeName)
}

func receiverCanBeError(receiver types.Type) bool {
	if typeAssignableToError(receiver) {
		return true
	}

	if _, ok := receiver.(*types.Pointer); ok {
		return false
	}

	return typeAssignableToError(types.NewPointer(receiver))
}

func typeAssignableToError(typ types.Type) bool {
	return types.AssignableTo(typ, types.Universe.Lookup("error").Type())
}

func unwrapHookSignature(sig *types.Signature) bool {
	if tupleLen(sig.Params()) != 0 || tupleLen(sig.Results()) != 1 {
		return false
	}

	result := sig.Results().At(0).Type()
	if typeIsError(result) {
		return true
	}

	slice, ok := types.Unalias(result).Underlying().(*types.Slice)

	return ok && typeIsError(slice.Elem())
}

func tupleLen(tuple *types.Tuple) int {
	if tuple == nil {
		return 0
	}

	return tuple.Len()
}

func typeIsError(typ types.Type) bool {
	return typeIsUniverseType(typ, "error")
}

func typeIsAny(typ types.Type) bool {
	return typeIsUniverseType(typ, "any")
}

func typeIsUniverseType(typ types.Type, name string) bool {
	return types.Identical(typ, types.Universe.Lookup(name).Type())
}

func (index Declarations) addFuncCandidate(
	pkg *Package,
	obj *types.Func,
	fn *ast.FuncDecl,
	kind string,
) {
	origin := obj.Origin()

	owner := ""
	if receiver := deadCodeFuncReceiver(origin); receiver != nil {
		owner = deadCodeObjectKey(receiver.Obj())
	}

	index.graph.addCandidate(deadCodeObjectKey(origin), deadCodeDecl{
		obj:      origin,
		node:     fn,
		owner:    owner,
		name:     fn.Name.Name,
		kind:     kind,
		pos:      fn.Name.Pos(),
		exported: ast.IsExported(fn.Name.Name),
		pkg:      pkg,
	})
}

func (index Declarations) addGenDecl(
	l *packageLinter,
	decl *ast.GenDecl,
	mode deadCodeMode,
) {
	var initializer *ast.ValueSpec

	for _, spec := range decl.Specs {
		switch spec := spec.(type) {
		case *ast.TypeSpec:
			index.addTypeSpec(l, spec, mode)
		case *ast.ValueSpec:
			// A const with no expression repeats the previous initializer.
			// It has its own name and position but the same dependencies.
			if decl.Tok != token.CONST || len(spec.Values) != 0 || initializer == nil {
				initializer = spec
			}

			index.addValueSpec(l, decl, spec.Names, initializer, mode)
		}
	}
}

func (index Declarations) addTypeSpec(
	l *packageLinter,
	spec *ast.TypeSpec,
	mode deadCodeMode,
) {
	obj, _ := l.pkg.TypesInfo.Defs[spec.Name].(*types.TypeName)
	if obj == nil {
		index.addRootUses(l, spec)
		return
	}

	if reportableDeadCodeNameForMode(spec.Name.Name, mode) {
		index.graph.addCandidate(deadCodeObjectKey(obj), deadCodeDecl{
			obj:      obj,
			node:     spec,
			name:     spec.Name.Name,
			kind:     "type",
			pos:      spec.Name.Pos(),
			exported: ast.IsExported(spec.Name.Name),
			pkg:      l.pkg,
		})
	} else {
		index.addRootUses(l, spec)
	}

	index.addStructFieldCandidates(l, spec, mode)
}

func (index Declarations) addStructFieldCandidates(
	l *packageLinter,
	spec *ast.TypeSpec,
	mode deadCodeMode,
) {
	if spec.Assign.IsValid() {
		return
	}

	structType, ok := spec.Type.(*ast.StructType)
	if !ok || structType.Fields == nil {
		return
	}

	for _, field := range structType.Fields.List {
		for _, name := range field.Names {
			obj, ok := l.deadCodeStructFieldObject(name, mode)
			if !ok {
				continue
			}

			index.graph.addCandidate(
				deadCodeStructFieldKey(l.pkg.ImportPath, spec.Name.Name, name.Name),
				deadCodeDecl{
					obj:      obj,
					node:     field,
					owner:    deadCodeObjectKey(l.pkg.TypesInfo.Defs[spec.Name]),
					name:     spec.Name.Name + "." + name.Name,
					kind:     "field",
					pos:      name.Pos(),
					exported: ast.IsExported(name.Name),
					pkg:      l.pkg,
				},
			)
		}
	}
}

func (l *packageLinter) deadCodeStructFieldObject(
	name *ast.Ident,
	mode deadCodeMode,
) (*types.Var, bool) {
	if !reportableDeadCodeNameForMode(name.Name, mode) {
		return nil, false
	}

	obj, _ := l.pkg.TypesInfo.Defs[name].(*types.Var)

	return obj, obj != nil && obj.IsField()
}

func (index Declarations) addValueSpec(
	l *packageLinter,
	decl *ast.GenDecl,
	names []*ast.Ident,
	spec *ast.ValueSpec,
	mode deadCodeMode,
) {
	sideEffect := decl.Tok == token.VAR && slices.ContainsFunc(spec.Values, astutil.HasCall)
	rootSpec := false

	for _, name := range names {
		if sideEffect || !reportableDeadCodeNameForMode(name.Name, mode) {
			rootSpec = true
			continue
		}

		obj := l.pkg.TypesInfo.Defs[name]
		if obj == nil {
			rootSpec = true
			continue
		}

		kind := "const"
		if decl.Tok == token.VAR {
			kind = "var"
		}

		index.graph.addCandidate(deadCodeObjectKey(obj), deadCodeDecl{
			obj:         obj,
			node:        spec,
			name:        name.Name,
			kind:        kind,
			pos:         name.Pos(),
			singleConst: decl.Tok == token.CONST && !decl.Lparen.IsValid() && len(names) == 1,
			exported:    ast.IsExported(name.Name),
			pkg:         l.pkg,
		})
	}

	if rootSpec {
		index.addRootUses(l, spec)
	}
}

func reportableDeadCodeNameForMode(name string, mode deadCodeMode) bool {
	if name == "" || name == "_" {
		return false
	}

	return mode == deadCodeRepo || !ast.IsExported(name)
}

// Trace constant initializers separately from declaration liveness.
// Test values can constrain inputs but must not become production roots.
type constantSource struct {
	info  *types.Info
	value astutil.ConstantValue
}

func (graph *deadCodeGraph) indexConstants(pkgs []*Package, sdk standardDefinitions) {
	graph.definitions = make(map[string]constantSource)

	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}

		for _, file := range pkg.Files {
			graph.indexFileConstants(pkg, file)
		}

		if sdk == nil || len(pkg.TrimmedDirs) == 0 {
			continue
		}

		graph.indexStandardDefinitions(pkg, sdk)
	}
}

func (graph *deadCodeGraph) indexStandardDefinitions(pkg *Package, sdk standardDefinitions) {
	for _, obj := range pkg.TypesInfo.Uses {
		switch obj.(type) {
		case *types.Const:
		case *types.TypeName:
			if _, scalar := obj.Type().Underlying().(*types.Basic); !scalar {
				continue
			}
		default:
			continue
		}

		if obj.Pkg() == nil || obj.Pkg() == pkg.TypesPkg {
			continue
		}

		key := deadCodeObjectKey(obj)
		if key == "" || graph.candidates[key].obj != nil {
			continue
		}

		if _, known := graph.targetDependent[key]; !known && sdk.fixed(pkg, obj) {
			graph.targetDependent[key] = false
		}
	}
}

func (graph *deadCodeGraph) indexFileConstants(pkg *Package, file *ast.File) {
	if ast.IsGenerated(file) {
		return
	}

	path := pkg.FSet.PositionFor(file.Pos(), false).Filename

	constrained := hasBuildConstraint(file, path)
	for _, node := range file.Decls {
		if constrained {
			graph.excludeConditional(pkg.TypesInfo, node)
			continue
		}

		group, ok := node.(*ast.GenDecl)
		if !ok {
			continue
		}

		if group.Tok == token.TYPE {
			graph.indexScalarTypes(pkg.TypesInfo, group)
			continue
		}

		if group.Tok != token.CONST {
			continue
		}

		for id, value := range astutil.ConstantValues(group) {
			key := deadCodeObjectKey(pkg.TypesInfo.Defs[id])
			if key != "" {
				graph.definitions[key] = constantSource{pkg.TypesInfo, value}
			}
		}
	}
}

func (graph *deadCodeGraph) excludeConditional(info *types.Info, node ast.Decl) {
	switch d := node.(type) {
	case *ast.FuncDecl:
		graph.targetDependent[deadCodeObjectKey(info.Defs[d.Name])] = true
	case *ast.GenDecl:
		for _, item := range d.Specs {
			if spec, ok := item.(*ast.TypeSpec); ok {
				graph.targetDependent[deadCodeObjectKey(info.Defs[spec.Name])] = true
			}
		}
	}
}

func (graph *deadCodeGraph) indexScalarTypes(info *types.Info, group *ast.GenDecl) {
	for _, item := range group.Specs {
		spec := item.(*ast.TypeSpec)

		obj := info.Defs[spec.Name]
		if obj == nil {
			continue
		}

		key := deadCodeObjectKey(obj)
		if _, basic := obj.Type().Underlying().(*types.Basic); basic && key != "" {
			graph.definitions[key] = constantSource{info, astutil.ConstantValue{Expr: spec.Type}}
		}
	}
}

// A constant can depend on a target-selected type through a conversion
// or alias. Follow both the initializer and the scalar type declaration.
func (graph *deadCodeGraph) targetConstant(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}

	if obj.Pkg() == types.Unsafe {
		// The type unsafe.Pointer itself does not fold to a layout
		// constant. Calls to Sizeof, Alignof and Offsetof can.
		_, builtin := obj.(*types.Builtin)

		return builtin
	}

	switch obj.(type) {
	case *types.Const:
		key := deadCodeObjectKey(obj)
		return key == "" || graph.usesBuildTarget(key)
	case *types.TypeName:
		key := deadCodeObjectKey(obj)
		if key == "" {
			return true
		}

		if dependent, seen := graph.targetDependent[key]; seen {
			return dependent
		}

		if _, known := graph.definitions[key]; known {
			return graph.usesBuildTarget(key)
		}

		_, scalar := obj.Type().Underlying().(*types.Basic)

		return scalar
	}

	return false
}

// SSA folds target-dependent constants into ordinary literals. Keep
// those values out of proofs even through a chain of named constants.
func (graph *deadCodeGraph) usesBuildTarget(key string) bool {
	if dependent, seen := graph.targetDependent[key]; seen {
		return dependent
	}

	source, exists := graph.definitions[key]
	if exists || strings.Contains(key, "|const|") {
		graph.targetDependent[key] = true

		if exists {
			v := source.value
			graph.targetDependent[key] = v.Type != nil &&
				astutil.TargetDependent(source.info, v.Type, graph.targetConstant) ||
				astutil.TargetDependent(source.info, v.Expr, graph.targetConstant)
		}

		return graph.targetDependent[key]
	}

	graph.targetDependent[key] = false
	for ref := range graph.edges[key] {
		if strings.HasPrefix(ref, "unsafe|") ||
			strings.Contains(ref, "|const|") && graph.usesBuildTarget(ref) {
			graph.targetDependent[key] = true
			return true
		}
	}

	return false
}

// Recheck only self-contained const groups from the standard library.
// The selected module's Go toolchain supplies both source and export data.
// A missing file, platform constraint or dependency outside the group
// leaves the value unknown. No user package is built or executed here.
type standardDefinitions map[string]map[string]portableDefinition

type portableDefinition struct {
	line   int
	value  constant.Value
	scalar *types.Basic
}

func (files standardDefinitions) fixed(pkg *Package, obj types.Object) bool {
	path := obj.Pkg().Path()

	dir := pkg.TrimmedDirs[filepath.FromSlash(path)]
	if !dir.Standard {
		return false
	}

	pos := pkg.FSet.PositionFor(obj.Pos(), false)

	filename := pkg.sourceFilename(pos.Filename)
	if filepath.Dir(filename) != dir.Dir || filepath.Ext(filename) != ".go" {
		return false
	}

	values, ok := files[filename]
	if !ok {
		values = portableDefinitions(path, filename)
		files[filename] = values
	}

	c, ok := values[obj.Name()]

	if !ok || c.line != pos.Line {
		return false
	}

	switch item := obj.(type) {
	case *types.Const:
		return c.value != nil && sameConstant(c.value, item.Val())
	case *types.TypeName:
		return c.scalar != nil && types.Identical(c.scalar, item.Type().Underlying()) &&
			obj.Pkg().Scope().Lookup(c.scalar.Name()) == nil
	}

	return false
}

func sameConstant(a, b constant.Value) bool {
	return a.Kind() == b.Kind() && constant.Compare(a, token.EQL, b)
}

func portableDefinitions(path, filename string) map[string]portableDefinition {
	files := token.NewFileSet()

	file, err := parser.ParseFile(
		files,
		filename,
		nil,
		parser.ParseComments|parser.SkipObjectResolution,
	)
	if err != nil {
		return nil
	}

	if hasBuildConstraint(file, filename) {
		return nil
	}

	out := make(map[string]portableDefinition)
	defs := scalarTypes(file, files, out)

	for _, node := range file.Decls {
		group, ok := node.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}

		isolated := &ast.File{
			Name:      file.Name,
			Package:   file.Package,
			FileStart: file.FileStart,
			FileEnd:   file.FileEnd,
			Decls:     append(defs, group),
		}

		narrow := checkGroup(path, isolated, files, "386")
		if narrow == nil {
			continue
		}

		wide := checkGroup(path, isolated, files, "amd64")
		if wide == nil {
			continue
		}

		for id := range astutil.ConstantValues(group) {
			a, ok := narrow.Lookup(id.Name).(*types.Const)

			b, found := wide.Lookup(id.Name).(*types.Const)
			if ok && found && sameConstant(a.Val(), b.Val()) {
				out[id.Name] = portableDefinition{
					line:  files.PositionFor(id.Pos(), false).Line,
					value: a.Val(),
				}
			}
		}
	}

	return out
}

func hasBuildConstraint(file *ast.File, filename string) bool {
	for _, spec := range file.Imports {
		if spec.Path.Value == `"C"` {
			return true
		}
	}

	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}

		for _, comment := range group.List {
			if constraint.IsGoBuild(comment.Text) || constraint.IsPlusBuild(comment.Text) {
				return true
			}
		}
	}

	// With no explicit constraints, only Go's file name selection
	// remains. A platform suffix cannot select both disjoint targets.
	dir, base := filepath.Split(filename)
	if strings.Contains(strings.TrimSuffix(base, "_test.go"), "_") {
		for _, target := range []build.Context{{GOOS: "linux", GOARCH: "386"}, {GOOS: "windows", GOARCH: "amd64"}} {
			// The header was parsed above. Let go/build check the
			// suffix without reopening the file on disk.
			target.OpenFile = func(string) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("package " + file.Name.Name + "\n")), nil
			}
			if ok, err := target.MatchFile(dir, base); err != nil || !ok {
				return true
			}
		}
	}

	return false
}

// Keep declared scalar types such as type Mode int. A reference to a
// variable, import or unverified declaration makes type checking fail.
func scalarTypes(
	file *ast.File,
	files *token.FileSet,
	out map[string]portableDefinition,
) []ast.Decl {
	var defs []ast.Decl

	for _, node := range file.Decls {
		group, ok := node.(*ast.GenDecl)
		if !ok || group.Tok != token.TYPE {
			continue
		}

		for _, item := range group.Specs {
			spec := item.(*ast.TypeSpec)

			base, ok := spec.Type.(*ast.Ident)
			if !ok || spec.TypeParams != nil {
				continue
			}

			typ, ok := types.Universe.Lookup(base.Name).(*types.TypeName)
			if !ok {
				continue
			}

			if basic, scalar := typ.Type().(*types.Basic); scalar {
				out[spec.Name.Name] = portableDefinition{
					line:   files.PositionFor(spec.Name.Pos(), false).Line,
					scalar: basic,
				}

				defs = append(
					defs,
					&ast.GenDecl{TokPos: group.TokPos, Tok: token.TYPE, Specs: []ast.Spec{item}},
				)
			}
		}
	}

	return defs
}

func checkGroup(path string, file *ast.File, files *token.FileSet, arch string) *types.Scope {
	cfg := types.Config{Sizes: types.SizesFor("gc", arch)}

	pkg, err := cfg.Check(path, files, []*ast.File{file}, nil)
	if err != nil {
		return nil
	}

	return pkg.Scope()
}
