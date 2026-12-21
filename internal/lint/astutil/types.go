package astutil

import "go/types"

// Packages resolves declarations loaded both as export data and from source.
type Packages map[string]*types.Package

// IsInteger includes named types with an integer underlying type.
func IsInteger(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

// PackageType reports whether a named type is declared at package scope.
func PackageType(t *types.Named) bool {
	o := t.Obj()
	return o.Pkg() != nil && o.Parent() == o.Pkg().Scope()
}

// Export data can supply distinct go/types objects for one package
// declaration. Keep aliases, local declarations and instantiations apart.
func (p Packages) Named(t types.Type) *types.Named {
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}

	o := named.Obj()
	if !PackageType(named) || named.TypeArgs().Len() > 0 {
		return named
	}

	pkg := p[o.Pkg().Path()]
	if pkg == nil || pkg == o.Pkg() {
		return named
	}

	if original, ok := pkg.Scope().Lookup(o.Name()).(*types.TypeName); ok {
		if resolved, ok := original.Type().(*types.Named); ok {
			return resolved
		}
	}

	return named
}

// Count each occurrence since a short alias chain can double its
// printed size at each level. Stop at named types. Local definitions
// in a generic body can vary by call.
func StateShape(t types.Type, packageOnly bool) bool {
	const maxExpandedNodes = 256

	budget := shapeBudget{remaining: maxExpandedNodes, packageOnly: packageOnly}

	return budget.allows(t)
}

type shapeBudget struct {
	remaining   int
	packageOnly bool
}

func (b *shapeBudget) allows(t types.Type) bool {
	b.remaining--
	if b.remaining < 0 {
		return false
	}

	switch x := types.Unalias(t).(type) {
	case *types.Basic:
		return true
	case *types.Map:
		return b.allows(x.Key()) && b.allows(x.Elem())
	case interface{ Elem() types.Type }:
		return b.allows(x.Elem())
	case *types.Named:
		if b.packageOnly && !PackageType(x) {
			return false
		}

		for arg := range x.TypeArgs().Types() {
			if !b.allows(arg) {
				return false
			}
		}

		return true
	default:
		return b.unnamed(x)
	}
}

func (b *shapeBudget) unnamed(t types.Type) bool {
	switch x := t.(type) {
	case *types.Struct:
		for field := range x.Fields() {
			if !b.allows(field.Type()) {
				return false
			}
		}

		return true
	case *types.Signature:
		return b.tuple(x.Params()) && b.tuple(x.Results())
	case *types.Interface:
		return x.Empty()
	}

	return false
}

func (b *shapeBudget) tuple(t *types.Tuple) bool {
	for v := range t.Variables() {
		if !b.allows(v.Type()) {
			return false
		}
	}

	return true
}

// The typeutil map checks Go type identity, including nested aliases
// and local declarations. Resolve copied package identities before lookup.
func (p Packages) Canonical(t types.Type) types.Type {
	raw := types.Unalias(t)
	switch x := raw.(type) {
	case *types.Pointer:
		return types.NewPointer(p.Canonical(x.Elem()))
	case *types.Slice:
		return types.NewSlice(p.Canonical(x.Elem()))
	case *types.Array:
		return types.NewArray(p.Canonical(x.Elem()), x.Len())
	case *types.Map:
		return types.NewMap(p.Canonical(x.Key()), p.Canonical(x.Elem()))
	case *types.Chan:
		return types.NewChan(x.Dir(), p.Canonical(x.Elem()))
	case *types.Named:
		return p.Named(x)
	}

	return raw
}
