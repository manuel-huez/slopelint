package deadcode

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Merge redirects references to Drop to the equivalent declaration Keep.
// Impact stays nil if the edit cannot be modeled in the closed program.
type Merge struct {
	Keep, Drop *ast.FuncDecl
	Impact     *observe.Removal
}

// Deletions evaluates guard cuts and populates each merge's impact.
// Each edit is evaluated in isolation without mutating the syntax tree.
type Deletions func([]Merge) map[token.Position]observe.Removal

// The simulation attributes the newly unreachable declarations to each proof.
// Production-dead code, test exclusions and review estimates are not cuts.
func (sim *simulation) simulateAll(
	pkgs []*Package,
	report *observe.Report,
	merges []Merge,
) map[token.Position]observe.Removal {
	results := make(map[token.Position]observe.Removal)

	for _, pkg := range pkgs {
		if pkg == nil || len(pkg.Arms) == 0 {
			continue
		}

		for _, fn := range pkg.ProductionFuncs {
			if _, generated := pkg.GeneratedDecls[fn]; generated {
				continue
			}

			sim.simulate(fieldSite{pkg: pkg, fn: fn}, results)
		}
	}

	if report != nil {
		report.Removals = slices.Collect(maps.Values(results))
		slices.SortFunc(report.Removals, func(a, b observe.Removal) int {
			return cmp.Or(cmp.Compare(b.Lines, a.Lines), cmp.Compare(a.Position, b.Position))
		})
	}

	sim.mergeAll(merges)

	return results
}

func (sim *simulation) simulate(site fieldSite, results map[token.Position]observe.Removal) {
	key := deadCodeObjectKey(site.pkg.TypesInfo.Defs[site.fn.Name])

	_, tracked := sim.graph.edges[key]
	if _, live := sim.graph.live[key]; key == "" || tracked && !live {
		return
	}

	files := site.pkg.FSet
	site.pkg.Arms.Excluded(site.fn, files, func(arm observe.Arm, skip observe.Exclusion) {
		results[files.PositionFor(arm.Pos, false)] = sim.chain(branchCut{site, key, arm, skip})
	})
}

// Keep one immutable call index for all roots. A call in a closure
// disappears only when its own source or the enclosing declaration goes.
type simulation struct {
	graph       *deadCodeGraph
	signatures  map[string]*signatureUse
	fields      map[string]bool
	original    observe.Arguments
	baseline    *observe.Constants
	owners      map[*ssa.Function]*branchOwner
	outgoing    map[*ast.FuncDecl][]directCall
	references  map[*ast.FuncDecl][]referenceRange
	testCallers deadCodeEdges
}

type branchOwner struct {
	key       string
	site      fieldSite
	routine   observe.Routine
	paramUses map[types.Object][]token.Pos
}

type directCall struct {
	call   *ssa.Call
	target *branchOwner
}

func (graph *deadCodeGraph) simulation(scan *usageScan) *simulation {
	sim := &simulation{
		graph:      graph,
		signatures: scan.signatures.functions,
		fields:     make(map[string]bool),
		original:   make(observe.Arguments),
		owners:     make(map[*ssa.Function]*branchOwner),
		outgoing:   make(map[*ast.FuncDecl][]directCall),
		references: make(map[*ast.FuncDecl][]referenceRange),
	}

	for key := range scan.sites {
		decl := graph.candidates[key]
		if field, ok := decl.node.(*ast.Field); ok && scan.independentField(decl.owner, field) {
			sim.fields[key] = true
		}
	}

	for key, sig := range sim.signatures {
		if sig.helper != nil {
			continue
		}

		decl := graph.candidates[key]
		sim.index(key, decl.pkg, graph.routine(key, sig))
	}

	// Commands and initializers can check a callee's return value even
	// though there is no complete list of calls entering these functions.
	for _, root := range graph.rootUses {
		fn, ok := root.node.(*ast.FuncDecl)
		if !ok || (fn.Name.Name != mainPkgName && fn.Name.Name != initFuncName) {
			continue
		}

		obj, ok := root.pkg.TypesInfo.Defs[fn.Name].(*types.Func)
		if !ok {
			continue
		}

		key := deadCodeObjectKey(obj)
		body := observe.Body{
			Function:        graph.calls.program.FuncValue(obj),
			Files:           root.pkg.FSet,
			Info:            root.pkg.TypesInfo,
			TargetDependent: graph.usesBuildTarget(key),
		}
		sim.index(
			key,
			root.pkg,
			observe.Routine{Body: body, Arms: root.pkg.Arms},
		)
	}

	// All-caller SSA facts can be stronger than a single join of direct
	// arguments. Already proven constants are not effects of a deletion.
	maps.Copy(sim.original, scan.signatures.inputs)
	sim.baseline = scan.signatures.constants

	return sim
}

func (sim *simulation) index(key string, pkg *Package, r observe.Routine) {
	if r.Function == nil || r.TargetDependent || r.Function.TypeParams().Len() != 0 ||
		r.Function.Signature.RecvTypeParams().Len() != 0 {
		return
	}

	fn, ok := r.Function.Syntax().(*ast.FuncDecl)
	if _, generated := pkg.GeneratedDecls[fn]; !ok || generated {
		return
	}

	target := &branchOwner{key: key, site: fieldSite{pkg: pkg, fn: fn}, routine: r}
	sim.owners[r.Function] = target
	maps.Copy(sim.original, r.CallInputs(nil))

	for _, site := range r.Calls {
		if site.Test {
			continue
		}

		owner := observe.Enclosing(site.Call.Parent())

		if fn, ok := owner.Syntax().(*ast.FuncDecl); ok {
			sim.outgoing[fn] = append(sim.outgoing[fn], directCall{site.Call, target})
		}
	}
}

func (sim *simulation) mergeAll(merges []Merge) {
	if len(merges) == 0 {
		return
	}

	byDecl := make(map[*ast.FuncDecl]*branchOwner, len(sim.owners))
	for _, owner := range sim.owners {
		byDecl[owner.site.fn] = owner
	}

	for i, pair := range merges {
		merges[i].Impact = sim.merge(byDecl[pair.Keep], byDecl[pair.Drop])
	}
}

// Only redirect complete, direct call sets. The ordinary graph already
// excludes generated, generic, target-dependent and production-dead bodies
// from this index. A function value can escape to an unknown caller.
func (sim *simulation) merge(keep, drop *branchOwner) *observe.Removal {
	if keep == nil || drop == nil || keep == drop || !keep.canReplace(drop) {
		return nil
	}

	c := sim.newCascade()
	c.keep = keep.key
	c.original = make(observe.Arguments)
	c.redirect = func(obj *types.Func) observe.Body {
		body := sim.graph.sourceBody(obj)
		if body.Function == drop.routine.Function {
			return keep.routine.Body
		}

		return body
	}

	// All incoming calls, including tests, now reach Keep. Only Drop's
	// outgoing edges disappear. Its own body counts once even in a cycle.
	c.unused[drop.key] = true
	c.lost[drop.key] = sim.graph.edges[drop.key]
	fn := drop.site.fn
	lines := make(sourceLines)
	span := lines.add(drop.site.pkg.FSet, fn.Name.Name, fn.Pos(), fn.End())
	root := observe.Removal{Position: span.Position, Kind: "merge", Statements: span}
	dirty := make(map[*branchOwner]struct{})
	c.dropCalls(fn, observe.Exclusion{}, dirty)
	c.dependents(&root, lines, dirty)
	c.recheck(dirty, nil)
	result := c.finish(root, lines, drop.site.pkg.MaxStates)

	return &result
}

func (keep *branchOwner) canReplace(drop *branchOwner) bool {
	a, b := keep.routine, drop.routine
	if a.CompileOnlyUse || b.CompileOnlyUse || len(a.Calls) == 0 || len(b.Calls) == 0 ||
		a.Function.Signature.Recv() != nil || b.Function.Signature.Recv() != nil ||
		!types.Identical(a.Function.Signature, b.Function.Signature) {
		return false
	}

	for _, site := range b.Calls {
		if !keep.visible(site) {
			return false
		}
	}

	return true
}

// A caller must be able to name the survivor without moving declarations
// or introducing an import. Check for local shadowing at the actual call.
func (keep *branchOwner) visible(site observe.CallSite) bool {
	caller := observe.Enclosing(site.Call.Parent()).Package()
	if caller == nil {
		return false
	}

	pos := site.Call.Pos()
	pkg := caller.Pkg.Scope()

	scope := pkg.Innermost(pos)
	if scope == nil {
		return false
	}

	name := keep.site.fn.Name
	if _, obj := scope.LookupParent(name.Name, pos); deadCodeObjectKey(obj) == keep.key {
		return true
	}

	if !name.IsExported() {
		return false
	}

	file := scope
	for file.Parent() != pkg {
		file = file.Parent()
	}

	for _, alias := range file.Names() {
		imported, ok := file.Lookup(alias).(*types.PkgName)
		if ok && imported.Imported().Path() == keep.site.pkg.ImportPath {
			_, obj := scope.LookupParent(alias, pos)
			return obj == imported
		}
	}

	return false
}

type branchCut struct {
	site fieldSite
	key  string
	arm  observe.Arm
	skip observe.Exclusion
}

type guardSite struct {
	owner *branchOwner
	pos   token.Pos
}

// Each root gets its own accumulated edits. Source references determine
// which declarations can disappear. Individual call sites determine
// which arguments become fixed, even when the caller still uses the callee.
type cascade struct {
	sim      *simulation
	keep     string
	redirect observe.Lookup
	original observe.Arguments
	skipped  map[*ast.FuncDecl][]observe.Exclusion
	lost     deadCodeEdges
	unused   map[string]bool
	testOnly map[string]struct{}
	removed  map[*ssa.Call]bool
	inputs   observe.Arguments
	affected map[*branchOwner]bool
	fixed    map[*types.Var]string
	pending  []branchCut
	queued   map[guardSite]bool
}

func (sim *simulation) newCascade() *cascade {
	return &cascade{
		sim:      sim,
		original: sim.original,
		skipped:  make(map[*ast.FuncDecl][]observe.Exclusion),
		lost:     make(deadCodeEdges),
		unused:   make(map[string]bool),
		testOnly: make(map[string]struct{}),
		removed:  make(map[*ssa.Call]bool),
		inputs:   make(observe.Arguments),
		affected: make(map[*branchOwner]bool),
		fixed:    make(map[*types.Var]string),
		queued:   make(map[guardSite]bool),
	}
}

func (sim *simulation) chain(root branchCut) observe.Removal {
	c := sim.newCascade()
	lines := make(sourceLines)
	result := c.apply(root, lines)

	return c.finish(result, lines, root.site.pkg.MaxStates)
}

func (c *cascade) finish(result observe.Removal, lines sourceLines, limit int) observe.Removal {
	for len(c.pending) > 0 {
		next := c.pending[0]

		c.pending = c.pending[1:]
		if c.unused[next.key] || c.overlaps(next) {
			continue
		}

		if len(result.Cascade)+1 >= limit {
			result.Truncated = true
			break
		}

		added := make(sourceLines)
		result.Cascade = append(result.Cascade, c.apply(next, added))
		maps.Copy(lines, added)
	}

	result.Lines = len(lines)
	c.signatureChanges(&result)
	c.testDependencies(&result)

	return result
}

func (c *cascade) overlaps(next branchCut) bool {
	for _, prior := range c.skipped[next.site.fn] {
		if prior.Start <= next.arm.Pos && next.arm.Pos < prior.End ||
			prior.Start <= next.skip.Start && next.skip.End <= prior.End {
			return true
		}
	}

	return false
}

func (c *cascade) apply(cut branchCut, lines sourceLines) observe.Removal {
	files := cut.site.pkg.FSet
	skip := cut.skip
	result := observe.Removal{
		Position: files.PositionFor(cut.arm.Pos, false).String(),
		Kind:     cut.arm.Kind, Keep: cut.arm.Keep,
		Statements: lines.add(files, "", skip.Start, skip.End),
	}
	dirty := make(map[*branchOwner]struct{})
	c.dropCalls(cut.site.fn, skip, dirty)

	if c.dropEdges(cut) {
		c.dependents(&result, lines, dirty)
	}

	fn, _ := cut.site.pkg.TypesInfo.Defs[cut.site.fn.Name].(*types.Func)
	c.recheck(dirty, c.sim.owners[c.sim.graph.calls.program.FuncValue(fn)])

	result.Lines = len(lines)

	return result
}

func (c *cascade) dependents(
	out *observe.Removal,
	lines sourceLines,
	dirty map[*branchOwner]struct{},
) {
	changed, tests := c.sim.graph.newlyUnused(c.lost, c.sim.fields, c.keep)
	for _, key := range changed {
		if c.unused[key] {
			continue
		}

		c.unused[key] = true
		decl := c.sim.graph.candidates[key]
		start, end := decl.node.Pos(), decl.node.End()

		if _, retained := tests[key]; retained {
			c.testOnly[key] = struct{}{}

			out.TestOnly = append(
				out.TestOnly,
				sourceLines(nil).add(decl.pkg.FSet, decl.name, start, end),
			)

			continue
		}

		out.Unused = append(out.Unused, lines.add(decl.pkg.FSet, decl.name, start, end))
		if fn, ok := decl.node.(*ast.FuncDecl); ok {
			c.dropCalls(fn, observe.Exclusion{}, dirty)
		}
	}
}

func (c *cascade) dropCalls(
	fn *ast.FuncDecl,
	skip observe.Exclusion,
	dirty map[*branchOwner]struct{},
) {
	for _, site := range c.sim.outgoing[fn] {
		// A surviving call can lose its last consumer in the skipped arm.
		if site.target.routine.Function.Signature.Results().Len() != 0 {
			c.affected[site.target] = true
		}

		pos := site.call.Pos()
		if !skip.Start.IsValid() || skip.Start <= pos && pos < skip.End {
			c.removed[site.call] = true
			dirty[site.target] = struct{}{}
		}
	}
}

func (c *cascade) dropEdges(cut branchCut) bool {
	fn := cut.site.fn
	prior := c.skipped[fn]

	refs, indexed := c.sim.references[fn]
	if !indexed || len(prior) > 0 {
		refs = c.sim.graph.referenceRanges(cut.site.pkg, fn, cut.key, prior)
		if len(prior) == 0 {
			c.sim.references[fn] = refs
		}
	}

	c.skipped[fn] = append(prior, cut.skip)

	dropped := droppedReferences(refs, cut.skip)
	if len(dropped) == 0 {
		return false
	}

	// References outside candidate declarations (main, init) are roots.
	// referenceRanges includes only the ones with a unique source owner.
	owner := cut.key
	if _, tracked := c.sim.graph.edges[owner]; !tracked {
		owner = ""
	}

	if c.lost[owner] == nil {
		c.lost[owner] = dropped
	} else {
		maps.Copy(c.lost[owner], dropped)
	}

	return true
}

// The survivor gains callers absent from its original call list. Neither
// that list nor a removed declaration can prove a signature change.
func (c *cascade) canRefine(owner *branchOwner) bool {
	return !c.unused[owner.key] && owner.key != c.keep
}

// The survivor gains new callers. Rebuild input facts through direct
// forwarding calls without using its pre-edit constants.
func (c *cascade) forwardingInputs(dirty map[*branchOwner]struct{}) {
	c.walkCallers(slices.Collect(maps.Keys(dirty)), func(owner *branchOwner) bool {
		maps.Copy(c.original, owner.routine.CallInputs(nil))
		return true
	}, func(site observe.CallSite) *branchOwner {
		for _, arg := range site.Call.Call.Args {
			if _, ok := arg.(*ssa.Parameter); ok {
				return c.sim.owners[site.Call.Parent()]
			}
		}

		return nil
	})
}

// Keep cyclic call chains from serving as their own proof. Each pass
// decides which incoming edges can carry its facts.
func (c *cascade) walkCallers(
	queue []*branchOwner,
	visit func(*branchOwner) bool,
	via func(observe.CallSite) *branchOwner,
) {
	seen := make(map[*branchOwner]bool)

	for len(queue) > 0 {
		owner := queue[0]
		queue = queue[1:]

		if seen[owner] || !c.canRefine(owner) {
			continue
		}

		seen[owner] = true
		if visit(owner) {
			for _, site := range owner.routine.Calls {
				if next := via(site); next != nil && !seen[next] {
					queue = append(queue, next)
				}
			}
		}
	}
}

// Follow changed inputs through direct forwarding calls. Each successful
// join fixes at least one previously unknown parameter, including in cycles.
func (c *cascade) recheck(dirty map[*branchOwner]struct{}, edited *branchOwner) {
	if c.keep != "" {
		c.forwardingInputs(dirty)
	}

	var changed []*branchOwner
	if edited != nil {
		changed = append(changed, edited)
	}

	for len(dirty) > 0 {
		owners := slices.SortedFunc(maps.Keys(dirty), compareOwner)
		clear(dirty)

		for _, owner := range owners {
			if !c.canRefine(owner) ||
				!owner.routine.RefineInputs(c.inputs, c.original, c.removed) {
				continue
			}

			changed = append(changed, owner)

			for _, next := range c.sim.outgoing[owner.site.fn] {
				if !c.removed[next.call] {
					dirty[next.target] = struct{}{}
				}
			}
		}
	}

	if len(changed) > 0 {
		c.recheckResults(changed)
	}
}

// All newly fixed inputs are known before evaluating exits. Reuse this
// immutable set across callers. Never use a recursive edge as its own proof.
func (c *cascade) recheckResults(changed []*branchOwner) {
	constants := c.sim.baseline.After(c.inputs, c.skipped, c.redirect)
	c.walkCallers(changed, func(owner *branchOwner) bool {
		c.affected[owner] = true

		fixed := constants.Consequences(
			owner.routine,
			func(arm observe.Arm, skip observe.Exclusion) {
				key := guardSite{owner, arm.Pos}
				if !c.queued[key] {
					c.queued[key] = true
					c.pending = append(c.pending, branchCut{owner.site, owner.key, arm, skip})
				}
			},
		)
		for _, slot := range fixed {
			result := owner.routine.Function.Signature.Results().At(slot)
			c.fixed[result] = constants.Fixed(owner.routine.Body, slot)
		}

		return len(fixed) > 0
	}, func(site observe.CallSite) *branchOwner {
		if site.Test || c.removed[site.Call] {
			return nil
		}

		return c.sim.owners[observe.Enclosing(site.Call.Parent())]
	})
}

// Wait until the last edit. An intermediate fixed input may itself lose
// its last use, or a later cut may remove the entire function.
func (c *cascade) signatureChanges(result *observe.Removal) {
	var out []observe.SignatureChange

	unused := make(map[*types.Var]bool)

	discarded := c.discardedResults()
	for _, owner := range slices.SortedFunc(maps.Keys(c.affected), compareOwner) {
		sig := owner.routine.Function.Signature
		skips := c.skipped[owner.site.fn]

		for i := range sig.Params().Len() {
			param := sig.Params().At(i)
			if owner.unusedParameter(param, skips) {
				unused[param] = true
				out = append(out, owner.change(param, i, "unused_parameter", ""))
			} else if value, fixed := c.inputs.Fixed(param); fixed {
				if _, prior := c.sim.original.Fixed(param); !prior {
					out = append(out, owner.change(param, i, "fixed_parameter", value.Text()))
				}
			}
		}

		for i := range sig.Results().Len() {
			result := sig.Results().At(i)
			if discarded[result] {
				out = append(out, owner.change(result, i, "unused_result", ""))
			} else if value := c.fixed[result]; value != "" {
				out = append(out, owner.change(result, i, "fixed_result", value))
			}
		}
	}

	result.Signatures = out
	result.RepeatedTests = c.sim.graph.tests.recheck(unused)
}

func compareOwner(a, b *branchOwner) int {
	return cmp.Compare(a.key, b.key)
}

func (o *branchOwner) change(slot *types.Var, i int, kind, value string) observe.SignatureChange {
	return observe.SignatureChange{
		Function: o.site.fn.Name.Name,
		Position: o.routine.Files.PositionFor(slot.Pos(), false).String(),
		Kind:     kind, Index: i + 1, Name: slot.Name(), Value: value,
	}
}

// Index source uses once across all roots, including captures in closures.
// The condition and its initializer still run when one arm is removed.
func (o *branchOwner) unusedParameter(param *types.Var, skips []observe.Exclusion) bool {
	if len(skips) == 0 {
		return false
	}

	if o.paramUses == nil {
		o.indexParameters()
	}

	uses := o.paramUses[param]
	for _, pos := range uses {
		if !slices.ContainsFunc(skips, func(cut observe.Exclusion) bool {
			return cut.Start <= pos && pos < cut.End
		}) {
			return false
		}
	}

	return len(uses) != 0
}

func (o *branchOwner) indexParameters() {
	o.paramUses = make(map[types.Object][]token.Pos)

	for param := range o.routine.Function.Signature.Params().Variables() {
		o.paramUses[param] = nil
	}

	for node := range ast.Preorder(o.site.fn.Body) {
		id, ok := node.(*ast.Ident)
		if !ok {
			continue
		}

		obj := o.routine.Info.Uses[id]
		if _, tracked := o.paramUses[obj]; tracked {
			o.paramUses[obj] = append(o.paramUses[obj], id.Pos())
		}
	}
}

// A call can survive its last consumer. Propagate newly discarded outputs
// through return values only after every caller has been checked.
func (c *cascade) discardedResults() map[*types.Var]bool {
	results := resultChanges{
		before: make(observe.Uses),
		after:  make(observe.Uses),
		edits:  c.sim.baseline.After(c.inputs, c.skipped, c.redirect),
		unused: make(map[*types.Var]bool),
	}
	pending := maps.Clone(c.affected)

	for len(pending) > 0 {
		owners := pending
		pending = make(map[*branchOwner]bool)

		for owner := range owners {
			if owner.routine.CompileOnlyUse || !c.canRefine(owner) ||
				!slices.ContainsFunc(owner.routine.Calls, func(site observe.CallSite) bool {
					return site.Production && !c.removed[site.Call]
				}) {
				delete(c.affected, owner)
				continue
			}

			if results.propagate(c, owner) {
				for _, site := range c.sim.outgoing[owner.site.fn] {
					pending[site.target] = true
					c.affected[site.target] = true
				}
			}
		}
	}

	return results.unused
}

type resultChanges struct {
	before, after observe.Uses
	edits         *observe.Constants
	unused        map[*types.Var]bool
}

func (r resultChanges) propagate(c *cascade, owner *branchOwner) bool {
	changed := false

	for index, use := range c.sim.signatures[owner.key].slots {
		result := owner.routine.Function.Signature.Results().At(index)
		if !use.observed || r.unused[result] || protectedResult(result.Type(), 0) {
			continue
		}

		if r.discarded(c, owner, index) {
			r.unused[result] = true
			changed = true
		}
	}

	return changed
}

func (r resultChanges) discarded(c *cascade, owner *branchOwner, index int) bool {
	changed := false

	for _, site := range owner.routine.Calls {
		call := site.Call
		fn, _ := observe.Enclosing(call.Parent()).Syntax().(*ast.FuncDecl)

		skips := c.skipped[fn]
		if !changed && (c.removed[call] || len(skips) > 0) {
			out, known := r.before.ReturnedThrough(call, index, nil)
			changed = !known || len(out) > 0
		}

		if c.removed[call] {
			continue
		}

		out, known := r.after.ReturnedThrough(call, index, r.edits)
		if !known {
			return false
		}

		for _, dst := range out {
			if !r.unused[call.Parent().Signature.Results().At(dst)] {
				return false
			}

			changed = true
		}
	}

	return changed
}

// Follow references backwards through test source only. Reaching the
// affected production branch via a surviving entry point is not evidence
// that a test depends on any of the declarations that lose production use.
func (c *cascade) testDependencies(out *observe.Removal) {
	if len(c.testOnly) == 0 {
		return
	}

	sim := c.sim
	if sim.testCallers == nil {
		sim.indexTestCallers()
	}

	for _, key := range slices.Sorted(maps.Keys(sim.testCallers.reachable(c.testOnly))) {
		body, ok := sim.graph.tests.sources[key]
		if !ok {
			continue
		}

		site := body.site
		fn := site.fn

		span := sourceLines(nil).add(site.pkg.FSet, fn.Name.Name, fn.Pos(), fn.End())
		if body.entry {
			out.Tests = append(out.Tests, span)
		} else {
			out.TestHelpers = append(out.TestHelpers, span)
		}
	}
}

func (sim *simulation) indexTestCallers() {
	entries := make(map[string]struct{})
	tests := sim.graph.tests

	edges := make(deadCodeEdges, len(tests.sources))
	for key, body := range tests.sources {
		if body.entry {
			entries[key] = struct{}{}
		}

		edges[key] = tests.edges[key]
		if len(body.required) > 0 {
			edges[key] = maps.Clone(edges[key])
			maps.Copy(edges[key], body.required)
		}
	}

	sim.testCallers = make(deadCodeEdges)

	for key := range edges.reachable(entries) {
		if _, ok := sim.testCallers[key]; !ok {
			sim.testCallers[key] = nil
		}

		for target := range edges[key] {
			sim.testCallers.add(target, key)
		}
	}
}
