package deadcode

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
)

const (
	initFuncName = "init"
	mainPkgName  = "main"
)

// Finding is one dead-code diagnostic with its source file set.
type Finding struct {
	Pos     token.Pos
	Guard   token.Position
	Kind    string
	Message string
	FSet    *token.FileSet
}

// Package contains the package data needed by dead-code reachability.
type Package struct {
	Callers         observe.Callers
	Arms            observe.FixedArms
	MaxStates       int
	Files           []*ast.File
	ImportPath      string
	Name            string
	FSet            *token.FileSet
	TypesPkg        *types.Package
	TypesInfo       *types.Info
	ProductionDecls []ast.Decl
	ProductionFuncs []*ast.FuncDecl
	// GeneratedDecls includes tests. Generated callers can require a
	// signature even when no hand-written callers use it.
	GeneratedDecls map[ast.Decl]struct{}
	// TestDecls holds the decls of test files. A field they set is not
	// reported as never set.
	TestDecls []ast.Decl
	// TrimmedDirs maps -trimpath directories in export-data positions to
	// package directories on disk. Nil when positions are already absolute.
	TrimmedDirs map[string]SourceDir
}

// SourceDir identifies the dependency selected by go list, including
// whether its source belongs to the selected Go standard library.
type SourceDir struct {
	Dir      string
	Standard bool
}

// sourceFilename maps a -trimpath position filename to its file on disk.
func (pkg *Package) sourceFilename(filename string) string {
	if filename == "" || filepath.IsAbs(filename) {
		return filename
	}

	if dir, ok := pkg.TrimmedDirs[filepath.Dir(filename)]; ok {
		return filepath.Join(dir.Dir, filepath.Base(filename))
	}

	return filename
}

type packageLinter struct {
	pkg *Package
}

func newPackageLinter(pkg *Package) *packageLinter {
	return &packageLinter{pkg: pkg}
}

func (l *packageLinter) forEachProductionDecl(fn func(ast.Decl)) {
	for _, decl := range l.pkg.ProductionDecls {
		fn(decl)
	}
}

func (l *packageLinter) forEachProductionFunc(fn func(*ast.FuncDecl)) {
	for _, decl := range l.pkg.ProductionFuncs {
		fn(decl)
	}
}
