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
	key := sim.graph.liveFunction(site)
	if key == "" {
		return
	}

	files := site.pkg.FSet
	site.pkg.Arms.Excluded(site.fn, files, func(arm observe.Arm, skip observe.Exclusion) {
		pos := files.PositionFor(arm.Pos, false)
		results[pos] = sim.newCascade().chain(branchCut{site, key, arm, skip})
	})
}

type callFacts struct {
	original observe.Arguments
	baseline *observe.Constants
}

// Keep one immutable call index for all roots. A call in a closure
// disappears only when its own source or the enclosing declaration goes.
type simulation struct {
	callFacts
	graph       *deadCodeGraph
	signatures  map[string]*signatureUse
	fields      map[string]bool
	production  *callFacts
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

// Source references differ from runtime reachability. Fields belong
// to their type. Every surviving method needs its receiver, including
// an alias that the compiler resolves to a different named type.
func (sim *simulation) indexDependencies() {
	graph := sim.graph
	graph.dependencies = maps.Clone(graph.edges)
	methods := make(deadCodeEdges)

	for key, decl := range graph.candidates {
		switch n := decl.node.(type) {
		case *ast.Field:
			// The enclosing TypeSpec already contains every field reference.
			delete(graph.dependencies, key)
		case *ast.FuncDecl:
			if n.Recv == nil {
				continue
			}

			// A private method with a complete direct call set needs no
			// synthetic use from its type. Keep unknown dispatch, interface
			// requirements, method values and exported methods protected.
			if !sim.directMethod(decl.obj.(*types.Func)) {
				methods.add(decl.owner, key)
			}

			if receiver := decl.pkg.receiverName(n); receiver != "" {
				graph.dependencies[key] = maps.Clone(graph.dependencies[key])
				graph.dependencies.add(key, receiver)
			}
		}
	}

	graph.dependencies.includeMembers(methods)

	// A retained test reference can be unevaluated. Its declaration
	// still has to compile with the original dependencies, including
	// those inside a guard removed only from production.
	roots := graph.tests.required
	for key := range graph.tests.references {
		roots[key] = struct{}{}
	}

	graph.tests.required = graph.dependencies.reachable(roots)

	graph.reverse = graph.dependencies.reversed()
	for _, root := range graph.rootUses {
		if fn, ok := root.node.(*ast.FuncDecl); ok && fn.Recv != nil {
			graph.reverse.add(
				root.pkg.receiverName(fn),
				deadCodeObjectKey(root.pkg.TypesInfo.Defs[fn.Name]),
			)
		}
	}
}

func (sim *simulation) directMethod(fn *types.Func) bool {
	if fn.Exported() {
		return false
	}

	method := sim.owners[sim.graph.calls.program.FuncValue(fn)]

	return method != nil && !method.routine.CompileOnlyUse &&
		slices.ContainsFunc(method.routine.Calls, func(site observe.CallSite) bool {
			return site.Production
		})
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

type inputEdit struct {
	cuts       []branchCut
	kind       string
	largest    observe.Exclusion
	exposed    sourceLines
	dependency string
}

// Each root gets its own accumulated edits. Source references determine
// which declarations can disappear. Individual call sites determine
// which arguments become fixed, even when the caller still uses the callee.
type cascade struct {
	callFacts
	sim          *simulation
	keep         string
	redirect     observe.Lookup
	skipped      map[*ast.FuncDecl][]observe.Exclusion
	lost         deadCodeEdges
	droppedRoots map[string]int
	unused       map[string]bool
	testRefs     map[string]struct{}
	input        *inputEdit
	field        observe.ZeroField
	removed      map[*ssa.Call]bool
	inputs       observe.Arguments
	affected     map[*branchOwner]bool
	fixed        map[*types.Var]string
	pending      []branchCut
	queued       map[guardSite]bool
}

func (sim *simulation) newCascade() *cascade {
	return &cascade{
		sim:       sim,
		callFacts: sim.callFacts,
		skipped:   make(map[*ast.FuncDecl][]observe.Exclusion),
		lost:      make(deadCodeEdges),
		unused:    make(map[string]bool),
		testRefs:  make(map[string]struct{}),
		removed:   make(map[*ssa.Call]bool),
		inputs:    make(observe.Arguments),
		affected:  make(map[*branchOwner]bool),
		fixed:     make(map[*types.Var]string),
		queued:    make(map[guardSite]bool),
	}
}

func (c *cascade) testDependency(decl deadCodeDecl) observe.Span {
	var lines sourceLines
	if c.input != nil {
		lines = c.input.exposed
		if c.input.dependency == "" {
			c.input.dependency = decl.name
		}
	}

	return lines.add(decl.pkg.FSet, decl.name, decl.node.Pos(), decl.node.End())
}

func (c *cascade) fieldImpact(impact observe.InputImpact, limit int) *observe.Removal {
	lines := make(sourceLines)
	root := observe.Removal{Position: impact.Position, Kind: impact.Kind}

	if len(c.pending) > 0 {
		cut := c.pending[0]
		c.pending = c.pending[1:]
		root = c.apply(cut, lines)
	}

	result := c.finish(root, lines, limit)
	if result.Lines == 0 && len(result.Signatures) == 0 {
		return nil
	}

	// A later edit can leave a whole declaration exclusively in tests.
	// Its inner cuts must not also count as production savings.
	for line := range c.input.exposed {
		delete(lines, line)
	}

	result.Lines = len(lines)
	maps.Copy(c.input.exposed, lines)

	return &result
}

func (c *cascade) chain(root branchCut) observe.Removal {
	lines := make(sourceLines)
	result := c.apply(root, lines)

	return c.finish(result, lines, root.site.pkg.MaxStates)
}

func (c *cascade) finish(root observe.Removal, lines sourceLines, limit int) observe.Removal {
	steps := []observe.Removal{root}
	truncated := false

	for len(c.pending) > 0 {
		next := c.pending[0]

		c.pending = c.pending[1:]
		if c.unused[next.key] || c.overlaps(next) {
			continue
		}

		if len(steps) >= limit {
			truncated = true
			break
		}

		added := make(sourceLines)
		steps = append(steps, c.apply(next, added))
		maps.Copy(lines, added)
	}

	if c.input != nil && len(c.input.cuts) > 0 {
		steps = c.liveSteps(steps)
	}

	result := steps[0]
	result.Cascade = steps[1:]
	result.Truncated = truncated
	result.Lines = len(lines)
	c.signatureChanges(&result)
	c.testDependencies(&result)

	return result
}

// A cut earlier in source order can sit inside a function that a later
// cut removes entirely. Preserve its downstream declarations, but report
// only the outer edit. At least one edited production root must survive.
func (c *cascade) liveSteps(steps []observe.Removal) []observe.Removal {
	var unused, retained []observe.Span

	live := steps[:0]
	for i, cut := range c.input.cuts {
		step := steps[i]
		if c.unused[cut.key] {
			unused = append(unused, step.Unused...)
			retained = append(retained, step.TestOnly...)

			continue
		}

		if cut.arm.Kind == c.input.kind && cut.skip.Lines > c.input.largest.Lines {
			c.input.largest = cut.skip
		}

		live = append(live, step)
	}

	live[0].Unused = append(live[0].Unused, unused...)
	live[0].TestOnly = append(live[0].TestOnly, retained...)

	return live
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
	if c.input != nil {
		c.input.cuts = append(c.input.cuts, cut)
	}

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

	var edited []*branchOwner
	if owner := c.sim.owners[c.sim.graph.calls.program.FuncValue(fn)]; owner != nil {
		edited = append(edited, owner)
	}

	c.recheck(dirty, edited)

	result.Lines = len(lines)

	return result
}

func (c *cascade) dependents(
	out *observe.Removal,
	lines sourceLines,
	dirty map[*branchOwner]struct{},
) {
	changed, tests := c.newlyUnused()
	for _, key := range changed {
		if c.unused[key] {
			continue
		}

		c.unused[key] = true
		decl := c.sim.graph.candidates[key]
		start, end := decl.node.Pos(), decl.node.End()

		if _, retained := tests[key]; retained {
			c.testRefs[key] = struct{}{}

			out.TestOnly = append(out.TestOnly, c.testDependency(decl))

			// A field assumption concerns production calls only. A test
			// can retain the declaration without preserving those calls.
			if c.input == nil {
				continue
			}
		} else {
			out.Unused = append(out.Unused, lines.add(decl.pkg.FSet, decl.name, start, end))
		}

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

	owner := cut.key
	if _, tracked := c.sim.graph.edges[owner]; !tracked {
		owner = ""

		if c.droppedRoots == nil {
			c.droppedRoots = make(map[string]int)
		}

		for key := range dropped {
			c.droppedRoots[key]++
			if c.droppedRoots[key] < len(c.sim.graph.rootOwners[key]) {
				delete(dropped, key)
			}
		}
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
	return !c.unused[owner.key] && owner.key != c.keep &&
		(c.input != nil || !owner.routine.TargetDependent)
}

// The survivor gains new callers. Rebuild input facts through direct
// forwarding calls without using its pre-edit constants.
func (c *cascade) forwardingInputs(dirty map[*branchOwner]struct{}) {
	c.walkCallers(slices.Collect(maps.Keys(dirty)), func(owner *branchOwner) bool {
		maps.Copy(c.original, owner.routine.CallInputs(nil, nil))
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
func (c *cascade) recheck(dirty map[*branchOwner]struct{}, changed []*branchOwner) {
	if c.keep != "" {
		c.forwardingInputs(dirty)
	}

	// Finish each wave of direct forwarding before asking which returns
	// are now fixed. Revisit callers only when a result actually changed.
	facts := c.baseline.After(c.inputs, c.skipped, c.redirect, c.field)
	for len(dirty) > 0 || len(changed) > 0 {
		changed = c.refineCalls(dirty, changed, facts)
		if len(changed) == 0 {
			return
		}

		facts = c.baseline.After(c.inputs, c.skipped, c.redirect, c.field)
		c.recheckResults(changed, dirty, facts)
		changed = nil
	}
}

func (c *cascade) refineCalls(
	dirty map[*branchOwner]struct{}, changed []*branchOwner, facts *observe.Constants,
) []*branchOwner {
	for len(dirty) > 0 {
		owners := slices.SortedFunc(maps.Keys(dirty), compareOwner)
		clear(dirty)

		for _, owner := range owners {
			if !c.canRefine(owner) {
				continue
			}

			routine := owner.routine
			if c.input != nil {
				routine = owner.productionRoutine()
			}

			if !routine.RefineInputs(c.inputs, c.original, c.removed, facts) {
				continue
			}

			changed = append(changed, owner)

			c.revisitCalls(owner.site.fn, dirty)
		}
	}

	return changed
}

func (c *cascade) revisitCalls(fn *ast.FuncDecl, dirty map[*branchOwner]struct{}) {
	for _, next := range c.sim.outgoing[fn] {
		if !c.removed[next.call] {
			dirty[next.target] = struct{}{}
		}
	}
}

// A newly fixed return can constrain the caller's own guards, its
// results, or the arguments it passes on to another function.
func (c *cascade) recheckResults(
	changed []*branchOwner,
	dirty map[*branchOwner]struct{},
	constants *observe.Constants,
) {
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

		caller := c.sim.owners[observe.Enclosing(site.Call.Parent())]
		if caller != nil {
			c.revisitCalls(caller.site.fn, dirty)
		}

		return caller
	})
}

// Wait until the last edit. An intermediate fixed input may itself lose
// its last use, or a later cut may remove the entire function.
func (c *cascade) signatureChanges(result *observe.Removal) {
	var out []observe.SignatureChange

	unused := make(map[*types.Var]bool)

	discarded := c.discardedResults()
	for _, owner := range slices.SortedFunc(maps.Keys(c.affected), compareOwner) {
		before := len(out)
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

		if c.input != nil && len(out) > before {
			c.testRefs[owner.key] = struct{}{}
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
		edits:  c.baseline.After(c.inputs, c.skipped, c.redirect, c.field),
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
		if c.input != nil && !site.Production {
			continue
		}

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
	if len(c.testRefs) == 0 {
		return
	}

	sim := c.sim
	if sim.testCallers == nil {
		sim.indexTestCallers()
	}

	for _, key := range slices.Sorted(maps.Keys(sim.testCallers.reachable(c.testRefs))) {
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
