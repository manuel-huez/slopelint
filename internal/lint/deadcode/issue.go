package deadcode

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
)

func (graph *deadCodeGraph) findings(live map[string]struct{}) []Finding {
	dead := make(map[string]deadCodeDecl)

	for obj, decl := range graph.candidates {
		if _, ok := live[obj]; ok {
			continue
		}

		dead[obj] = decl
	}

	dead = graph.unreachableSubgraphRoots(dead)

	ordered := make([]deadCodeDecl, 0, len(dead))
	for _, decl := range dead {
		ordered = append(ordered, decl)
	}

	sort.Slice(ordered, func(i, j int) bool {
		return compareDeadCodeDecl(ordered[i], ordered[j])
	})

	findings := make([]Finding, 0, len(ordered))
	for _, decl := range ordered {
		findings = append(findings, decl.issue())
	}

	return findings
}

func (graph *deadCodeGraph) unreachableSubgraphRoots(
	dead map[string]deadCodeDecl,
) map[string]deadCodeDecl {
	edges := graph.unreachableSubgraphEdges(dead)
	finished := deadCodeFinishOrder(dead, edges)
	components, componentDecls := deadCodeComponents(finished, edges.reversed())

	return deadCodeSourceComponents(dead, edges, components, componentDecls)
}

type deadCodeEdges map[string]map[string]struct{}

func (graph *deadCodeGraph) unreachableSubgraphEdges(
	dead map[string]deadCodeDecl,
) deadCodeEdges {
	edges := make(deadCodeEdges, len(dead))

	for from := range dead {
		for to := range graph.edges[from] {
			if _, ok := dead[to]; ok {
				edges.add(from, to)
			}
		}
	}

	// A dead type owns dead fields and methods even though type reachability must
	// not keep each member live. Ownership only suppresses diagnostic cascades.
	for key, decl := range dead {
		if _, ok := dead[decl.owner]; ok {
			edges.add(decl.owner, key)
		}
	}

	return edges
}

func (edges deadCodeEdges) add(from string, to string) {
	if from == "" || to == "" || from == to {
		return
	}

	if edges[from] == nil {
		edges[from] = make(map[string]struct{})
	}

	edges[from][to] = struct{}{}
}

func (edges deadCodeEdges) reversed() deadCodeEdges {
	reverse := make(deadCodeEdges, len(edges))

	for from, nextKeys := range edges {
		for to := range nextKeys {
			reverse.add(to, from)
		}
	}

	return reverse
}

func deadCodeFinishOrder(
	dead map[string]deadCodeDecl,
	edges deadCodeEdges,
) []string {
	visited := make(map[string]struct{}, len(dead))
	finished := make([]string, 0, len(dead))

	var visit func(string)

	visit = func(key string) {
		if _, ok := visited[key]; ok {
			return
		}

		visited[key] = struct{}{}
		for next := range edges[key] {
			visit(next)
		}

		finished = append(finished, key)
	}

	for key := range dead {
		visit(key)
	}

	return finished
}

func deadCodeComponents(
	finished []string,
	reverse deadCodeEdges,
) (map[string]int, [][]string) {
	components := make(map[string]int, len(finished))
	componentDecls := make([][]string, 0)

	var assign func(string, int)

	assign = func(key string, component int) {
		if _, ok := components[key]; ok {
			return
		}

		components[key] = component
		componentDecls[component] = append(componentDecls[component], key)

		for previous := range reverse[key] {
			assign(previous, component)
		}
	}

	for _, key := range slices.Backward(finished) {
		if _, ok := components[key]; ok {
			continue
		}

		component := len(componentDecls)
		componentDecls = append(componentDecls, nil)

		assign(key, component)
	}

	return components, componentDecls
}

func deadCodeSourceComponents(
	dead map[string]deadCodeDecl,
	edges deadCodeEdges,
	components map[string]int,
	componentDecls [][]string,
) map[string]deadCodeDecl {
	incoming := make([]bool, len(componentDecls))

	for from, nextKeys := range edges {
		fromComponent := components[from]
		for to := range nextKeys {
			toComponent := components[to]
			if fromComponent != toComponent {
				incoming[toComponent] = true
			}
		}
	}

	roots := make(map[string]deadCodeDecl)

	for component, keys := range componentDecls {
		if incoming[component] {
			continue
		}

		representative := keys[0]
		for _, key := range keys[1:] {
			if compareDeadCodeDecl(dead[key], dead[representative]) {
				representative = key
			}
		}

		roots[representative] = dead[representative]
	}

	return roots
}

func (decl deadCodeDecl) issue() Finding {
	message := fmt.Sprintf(
		`private %s %q is never used by production code`,
		decl.kind,
		decl.name,
	)

	if decl.exported {
		message = fmt.Sprintf(
			`exported %s %q is unreachable from repo entrypoints`,
			decl.kind,
			decl.name,
		)
	}

	return Finding{
		Pos:     decl.pos,
		Kind:    "dead_code",
		Message: message,
		FSet:    decl.pkg.FSet,
	}
}

func compareDeadCodeDecl(left, right deadCodeDecl) bool {
	leftPos := left.pkg.FSet.Position(left.pos)
	rightPos := right.pkg.FSet.Position(right.pos)

	if leftPos.Filename != rightPos.Filename {
		return leftPos.Filename < rightPos.Filename
	}

	if leftPos.Line != rightPos.Line {
		return leftPos.Line < rightPos.Line
	}

	if leftPos.Column != rightPos.Column {
		return leftPos.Column < rightPos.Column
	}

	return left.name < right.name
}

// fieldFindings reports live fields that no code sets, that production code
// never reads, or that production code uses in one function only. Outside
// closed-world mode, other packages can read the types the exported API
// reaches as a whole.
func (graph *deadCodeGraph) fieldFindings(
	pkgs []*Package,
	live map[string]struct{},
	mode deadCodeMode,
) []Finding {
	scan := scanFields(pkgs)
	findings := make([]Finding, 0)

	if mode == deadCodePrivate {
		for _, pkg := range pkgs {
			if pkg != nil {
				scan.exposeAPI(pkg.TypesPkg)
			}
		}
	}

	for key, decl := range graph.candidates {
		if _, ok := live[key]; !ok || decl.kind != "field" {
			continue
		}

		if finding, ok := scan.fieldFinding(decl, scan.sites[key]); ok {
			findings = append(findings, finding)
		}
	}

	return findings
}

func (scan *fieldScan) fieldFinding(decl deadCodeDecl, sites []fieldSite) (Finding, bool) {
	use, set := fieldUses(sites)
	_, readAll := scan.readAll[decl.owner]
	_, writeAll := scan.writeAll[decl.owner]
	_, overwritten := scan.overwritten[decl.owner]

	switch {
	case !set && use&fieldRead != 0 && !writeAll:
		return decl.fieldIssue("dead_code", "is never set, so it is always the zero value"), true
	case use&fieldRead == 0 && use&fieldAssign != 0 && !readAll:
		return decl.fieldIssue("dead_code", "is set but never read by production code"), true
	case readAll || writeAll || overwritten:
		return Finding{}, false
	}

	fn := localFieldFunc(sites)
	if fn == nil {
		return Finding{}, false
	}

	return decl.fieldIssue(
		"local_field",
		fmt.Sprintf("is used only in %s, which sets it before reading it", fn.Name.Name),
	), true
}

func (decl deadCodeDecl) fieldIssue(kind string, message string) Finding {
	return Finding{
		Pos:     decl.pos,
		Kind:    kind,
		Message: fmt.Sprintf("field %q %s", decl.name, message),
		FSet:    decl.pkg.FSet,
	}
}

// fieldUses joins what production code does at sites. Reads that only build
// the field's own next value, as in x.f = append(x.f, v), are not reads. set
// reports whether any code, tests included, may set the field.
func fieldUses(sites []fieldSite) (use fieldUse, set bool) {
	for _, site := range sites {
		set = set || site.use&fieldSet != 0

		if !site.test && !site.self {
			use |= site.use
		}
	}

	return use, set
}

// localFieldFunc returns the function that holds every site when its first
// site sets the field from a value that does not read it, and the later sites
// follow in the same block on the same variable, outside closures. The value
// then never outlives one call, so a local variable can hold it. A recursive
// call could see another call's value, so none may follow.
func localFieldFunc(sites []fieldSite) *ast.FuncDecl {
	sites = slices.DeleteFunc(slices.Clone(sites), func(site fieldSite) bool { return site.test })
	if len(sites) == 0 {
		return nil
	}

	slices.SortFunc(sites, func(left, right fieldSite) int {
		return int(left.pos() - right.pos())
	})

	first := sites[0]
	if first.fn == nil || first.stmt == nil || first.scope == nil {
		return nil
	}

	base := selectorBase(first)
	if base == nil || laterChangesBase(first, base) {
		return nil
	}

	for _, site := range sites[1:] {
		if !first.leadsTo(site, base) {
			return nil
		}
	}

	return first.fn
}

// leadsTo reports whether site reads or writes the field of base later in
// the block of first, the statement that sets it.
func (first fieldSite) leadsTo(site fieldSite, base *types.Var) bool {
	return site.fn == first.fn && site.sel != nil && selectorBase(site) == base &&
		site.pos() > first.stmt.End() && site.pos() < first.scope.End() && !site.inClosure
}

func (site fieldSite) pos() token.Pos {
	if site.sel == nil {
		return token.NoPos
	}

	return site.sel.Pos()
}

func selectorBase(site fieldSite) *types.Var {
	ident, ok := ast.Unparen(site.sel.X).(*ast.Ident)
	if !ok {
		return nil
	}

	base, _ := site.pkg.TypesInfo.Uses[ident].(*types.Var)

	return base
}

// laterChangesBase reports whether, after the first site's statement, its
// block assigns or takes the address of base or calls the function itself.
func laterChangesBase(first fieldSite, base *types.Var) bool {
	info := first.pkg.TypesInfo
	self := info.Defs[first.fn.Name]
	changed := false

	ast.Inspect(first.scope, func(n ast.Node) bool {
		if changed || n == nil || n.End() <= first.stmt.End() {
			return false
		}

		switch n := n.(type) {
		case *ast.Ident:
			changed = self != nil && info.Uses[n] == self
		case *ast.AssignStmt:
			changed = slices.ContainsFunc(n.Lhs, func(lhs ast.Expr) bool {
				return identUses(info, lhs, base)
			})
		case *ast.UnaryExpr:
			changed = n.Op == token.AND && identUses(info, n.X, base)
		}

		return !changed
	})

	return changed
}

func identUses(info *types.Info, expr ast.Expr, obj types.Object) bool {
	ident, ok := ast.Unparen(expr).(*ast.Ident)

	return ok && info.Uses[ident] == obj
}
