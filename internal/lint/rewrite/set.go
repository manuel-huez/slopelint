package rewrite

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

// CheckSet checks a proposal and its loaded reverse dependencies. Supply one
// compiled target per import path, including any in-package tests. Only edited
// targets appear in the result, once each, in import path order. Supply one
// importer for unchanged dependencies if the targets were loaded separately.
func CheckSet(
	pkgs []Package,
	edits map[*types.Package][]Edit,
	external types.Importer,
) ([]*Result, error) {
	loaded := make(map[string]Package)
	users := make(map[string][]string)

	for _, p := range pkgs {
		if p.TypesPkg == nil {
			return nil, errors.New("missing package types")
		}

		path := p.TypesPkg.Path()
		if _, ok := loaded[path]; ok {
			return nil, fmt.Errorf("multiple compiled targets for %q", path)
		}

		loaded[path] = p

		for _, dep := range p.TypesPkg.Imports() {
			users[dep.Path()] = append(users[dep.Path()], path)
		}
	}

	var roots []string

	for pkg := range edits {
		if pkg == nil || loaded[pkg.Path()].TypesPkg != pkg {
			return nil, errors.New("edited package is not a loaded target")
		}

		roots = append(roots, pkg.Path())
	}

	if len(roots) == 0 {
		return nil, errors.New("no packages to edit")
	}

	b := batch{
		units:   make(map[string]*unit),
		checked: make(map[string]*Result),
	}

	paths := dependents(users, roots)

	// A single target already has one coherent set of imported objects.
	if len(paths) > 1 {
		b.loaded = loaded
		b.external = external
	}

	for _, path := range paths {
		if _, err := b.prepare(loaded[path], edits); err != nil {
			return nil, err
		}
	}

	return b.checkTargets(paths, users)
}

func dependents(users map[string][]string, roots []string) []string {
	seen := make(map[string]bool)

	for len(roots) > 0 {
		path := roots[0]
		roots = roots[1:]

		if !seen[path] {
			seen[path] = true
			roots = append(roots, users[path]...)
		}
	}

	return slices.Sorted(maps.Keys(seen))
}

type unit struct {
	original Package
	allowed  imports
	syntax   *Result
	prod     []*ast.File
	edited   bool
}

func (b batch) prepare(p Package, edits map[*types.Package][]Edit) (*unit, error) {
	path := p.TypesPkg.Path()
	if u := b.units[path]; u != nil {
		return u, nil
	}

	if !p.TypesPkg.Complete() || p.FSet == nil || len(p.Files) == 0 {
		return nil, errors.New("need complete typed packages")
	}

	changes, edited := edits[p.TypesPkg]
	r := &Result{Package: p}

	if edited {
		var err error

		r, err = p.Measure(changes)
		if err != nil {
			return nil, err
		}
	}

	prod, err := r.productionFiles()
	if err != nil {
		return nil, err
	}

	u := &unit{original: p, allowed: make(imports), syntax: r, prod: prod, edited: edited}
	for _, dep := range p.TypesPkg.Imports() {
		u.allowed[dep.Path()] = dep
	}

	b.units[path] = u

	return u, nil
}

func (p Package) productionFiles() ([]*ast.File, error) {
	var prod []*ast.File

	for _, f := range p.Files {
		if f == nil || p.FSet.File(f.FileStart) == nil {
			return nil, errors.New("missing compiled Go file")
		}

		if !strings.HasSuffix(p.FSet.File(f.FileStart).Name(), "_test.go") {
			prod = append(prod, f)
		}
	}

	return prod, nil
}

type batch struct {
	loaded   map[string]Package
	units    map[string]*unit
	checked  map[string]*Result
	external types.Importer
}

func (b batch) checkTargets(paths []string, users map[string][]string) ([]*Result, error) {
	tested := make(map[string]*Result)

	var results []*Result

	for _, path := range paths {
		u := b.units[path]

		var (
			r   *Result
			err error
		)

		if len(u.prod) > 0 {
			r, err = b.production(path)
			if err != nil {
				return nil, err
			}
		}

		if len(u.prod) < len(u.syntax.Files) {
			view, err := b.testView(path, tested, users)
			if err != nil {
				return nil, err
			}

			r, err = view.check(u, u.syntax.Files)
			if err != nil {
				return nil, err
			}

			tested[path] = r
		}

		if u.edited {
			results = append(results, r)
		}
	}

	return results, nil
}

// External tests import the augmented package. Recheck intermediaries against
// the same variant so named types match along every import path.
func (b batch) testView(
	path string,
	tested map[string]*Result,
	users map[string][]string,
) (batch, error) {
	base, ok := strings.CutSuffix(path, "_test")
	if !ok || len(b.units[path].prod) > 0 || b.loaded[base].TypesPkg == nil {
		return b, nil
	}

	view := b
	view.units = maps.Clone(b.units)

	// Another import can affect an external test while the package under
	// test is unchanged. Its production exports omit the test declarations.
	u, err := view.prepare(b.loaded[base], nil)
	if err != nil {
		return batch{}, err
	}

	if len(u.prod) == len(u.syntax.Files) {
		return b, nil
	}

	if tested[base] == nil {
		tested[base], err = b.check(u, u.syntax.Files)
		if err != nil {
			return batch{}, err
		}
	}

	view.checked = maps.Clone(b.checked)

	for _, user := range dependents(users, []string{base}) {
		delete(view.checked, user)

		if _, err := view.prepare(b.loaded[user], nil); err != nil {
			return batch{}, err
		}
	}

	view.checked[base] = tested[base]

	return view, nil
}

func (b batch) production(path string) (*Result, error) {
	if checked, ok := b.checked[path]; ok {
		if checked == nil {
			return nil, fmt.Errorf("import cycle through %q", path)
		}

		return checked, nil
	}

	u := b.units[path]
	if len(u.prod) == 0 {
		return nil, fmt.Errorf("no production files in %q", path)
	}

	b.checked[path] = nil

	r, err := b.check(u, u.prod)
	if err != nil {
		return nil, err
	}

	b.checked[path] = r

	return r, nil
}

func (b batch) check(u *unit, files []*ast.File) (*Result, error) {
	r := *u.syntax
	r.Files = files
	r.TypesInfo = nil

	// Dependents need only a successful check and the new exported objects.
	if u.edited && len(files) == len(u.syntax.Files) {
		r.TypesInfo = &types.Info{
			Types:        make(map[ast.Expr]types.TypeAndValue),
			Defs:         make(map[*ast.Ident]types.Object),
			Uses:         make(map[*ast.Ident]types.Object),
			Implicits:    make(map[ast.Node]types.Object),
			Selections:   make(map[*ast.SelectorExpr]*types.Selection),
			Instances:    make(map[*ast.Ident]types.Instance),
			Scopes:       make(map[ast.Node]*types.Scope),
			FileVersions: make(map[*ast.File]string),
		}
	} else if u.edited {
		r.TypesInfo = new(types.Info) // production-only InitOrder
	}

	original := u.original.TypesPkg
	conf := types.Config{
		GoVersion: original.GoVersion(),
		Importer:  batchImporter{b, u.allowed},
	}

	pkg, err := conf.Check(original.Path(), r.FSet, files, r.TypesInfo)
	if err != nil {
		return nil, err
	}

	r.TypesPkg = pkg

	if u.edited {
		if err := u.checkInitialization(r.Package); err != nil {
			return nil, err
		}
	}

	return &r, nil
}

// References in a function body, even in a dead branch, can change the order
// in which package variable initializers run through calls to that function.
func (u *unit) checkInitialization(after Package) error {
	before := u.original
	if before.TypesInfo != nil && len(before.TypesInfo.InitOrder) == 0 &&
		len(after.TypesInfo.InitOrder) == 0 {
		return nil
	}

	if len(after.Files) < len(before.Files) {
		// An in-package test method can hide a promoted production method,
		// so filtering test variables out of the full order is insufficient.
		prod, err := before.productionFiles()
		if err != nil {
			return err
		}

		before.Files = prod
		before.TypesInfo = nil
	}

	if before.TypesInfo == nil {
		before.TypesInfo = new(types.Info)

		conf := types.Config{GoVersion: before.TypesPkg.GoVersion(), Importer: u.allowed}
		if _, err := conf.Check(
			before.TypesPkg.Path(),
			before.FSet,
			before.Files,
			before.TypesInfo,
		); err != nil {
			return err
		}
	}

	if !slices.Equal(before.initializers(), after.initializers()) {
		return fmt.Errorf(
			"rewrite changes variable initialization order in %q",
			before.TypesPkg.Path(),
		)
	}

	return nil
}

type initializedVariable struct {
	name        string
	slot, arity int
}

// Declaration slots distinguish repeated blank identifiers even when edits
// move their byte offsets. Keep multi-valued initializers grouped together.
func (p Package) initializers() []initializedVariable {
	slots := make(map[token.Pos]int)

	for _, file := range p.Files {
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if !ok || group.Tok != token.VAR {
				continue
			}

			for _, spec := range group.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					slots[id.Pos()] = len(slots)
				}
			}
		}
	}

	var order []initializedVariable

	for _, init := range p.TypesInfo.InitOrder {
		for _, lhs := range init.Lhs {
			order = append(order, initializedVariable{lhs.Name(), slots[lhs.Pos()], len(init.Lhs)})
		}
	}

	return order
}

type batchImporter struct {
	batch
	allowed imports
}

func (i batchImporter) Import(path string) (*types.Package, error) {
	dep, err := i.allowed.Import(path)
	if err != nil {
		return nil, err
	}

	if i.units[path] != nil {
		fresh, err := i.production(path)
		if err != nil {
			return nil, err
		}

		return fresh.TypesPkg, nil
	}

	if i.external == nil {
		return dep, nil
	}

	// Both maps and slices, for example, need the same iter.Seq in their signatures.
	return i.external.Import(path)
}
