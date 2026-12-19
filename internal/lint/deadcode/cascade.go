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

// Keep one immutable call index for all roots. A call in a closure
// disappears only when its own source or the enclosing declaration goes.
type simulation struct {
	graph      *deadCodeGraph
	original   observe.Arguments
	baseline   *observe.Constants
	owners     map[*ssa.Function]*branchOwner
	outgoing   map[*ast.FuncDecl][]directCall
	references map[*ast.FuncDecl][]referenceRange
}

type branchOwner struct {
	key     string
	site    fieldSite
	routine observe.Routine
}

type directCall struct {
	call   *ssa.Call
	target *branchOwner
}

func (graph *deadCodeGraph) simulation(signatures *signatureScan) *simulation {
	sim := &simulation{
		graph:      graph,
		original:   make(observe.Arguments),
		owners:     make(map[*ssa.Function]*branchOwner),
		outgoing:   make(map[*ast.FuncDecl][]directCall),
		references: make(map[*ast.FuncDecl][]referenceRange),
	}

	for key, sig := range signatures.functions {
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
			Info:            root.pkg.TypesInfo,
			TargetDependent: graph.usesBuildTarget(key),
		}
		sim.index(
			key,
			root.pkg,
			observe.Routine{Body: body, Files: root.pkg.FSet, Arms: root.pkg.Arms},
		)
	}

	sim.baseline = observe.NewConstants(graph.sourceBody, sim.original)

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

	target := &branchOwner{key, fieldSite{pkg: pkg, fn: fn}, r}
	sim.owners[r.Function] = target
	maps.Copy(sim.original, r.CallInputs(nil))

	for _, site := range r.Calls {
		if site.Test || len(site.Direct) == 0 {
			continue
		}

		owner := site.Call.Parent()
		for owner.Parent() != nil {
			owner = owner.Parent()
		}

		if fn, ok := owner.Syntax().(*ast.FuncDecl); ok {
			sim.outgoing[fn] = append(sim.outgoing[fn], directCall{site.Call, target})
		}
	}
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
	sim     *simulation
	skipped map[*ast.FuncDecl][]observe.Exclusion
	lost    deadCodeEdges
	unused  map[string]bool
	removed map[*ssa.Call]bool
	inputs  observe.Arguments
	pending []branchCut
	queued  map[guardSite]bool
}

func (sim *simulation) chain(root branchCut) observe.Removal {
	c := cascade{
		sim:     sim,
		skipped: make(map[*ast.FuncDecl][]observe.Exclusion),
		lost:    make(deadCodeEdges),
		unused:  make(map[string]bool),
		removed: make(map[*ssa.Call]bool),
		inputs:  make(observe.Arguments),
		queued:  make(map[guardSite]bool),
	}
	lines := make(sourceLines)
	result := c.apply(root, lines)

	for len(c.pending) > 0 {
		next := c.pending[0]

		c.pending = c.pending[1:]
		if c.unused[next.key] || c.overlaps(next) {
			continue
		}

		if len(result.Cascade)+1 >= root.site.pkg.MaxStates {
			result.Truncated = true
			break
		}

		added := make(sourceLines)
		result.Cascade = append(result.Cascade, c.apply(next, added))
		maps.Copy(lines, added)
	}

	result.Lines = len(lines)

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
		changed, tests := c.sim.graph.newlyUnused(c.lost)
		changed = slices.DeleteFunc(changed, func(decl deadCodeDecl) bool {
			return c.unused[deadCodeObjectKey(decl.obj)]
		})
		includeDependents(&result, lines, changed, tests)

		for _, decl := range changed {
			key := deadCodeObjectKey(decl.obj)

			c.unused[key] = true
			if _, retained := tests[key]; !retained {
				if fn, ok := decl.node.(*ast.FuncDecl); ok {
					c.dropCalls(fn, observe.Exclusion{}, dirty)
				}
			}
		}
	}

	fn, _ := cut.site.pkg.TypesInfo.Defs[cut.site.fn.Name].(*types.Func)
	c.recheck(dirty, c.sim.owners[c.sim.graph.calls.program.FuncValue(fn)])

	result.Lines = len(lines)

	return result
}

func (c *cascade) dropCalls(
	fn *ast.FuncDecl,
	skip observe.Exclusion,
	dirty map[*branchOwner]struct{},
) {
	for _, site := range c.sim.outgoing[fn] {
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
		refs = c.sim.graph.referenceRanges(cut.site, cut.key, prior)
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

// Follow changed inputs through direct forwarding calls. Each successful
// join fixes at least one previously unknown parameter, including in cycles.
func (c *cascade) recheck(dirty map[*branchOwner]struct{}, edited *branchOwner) {
	var changed []*branchOwner
	if edited != nil {
		changed = append(changed, edited)
	}

	for len(dirty) > 0 {
		owners := slices.SortedFunc(maps.Keys(dirty), func(a, b *branchOwner) int {
			return cmp.Compare(a.key, b.key)
		})
		clear(dirty)

		for _, owner := range owners {
			if c.unused[owner.key] ||
				!owner.routine.RefineInputs(c.inputs, c.sim.original, c.removed) {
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
	constants := c.sim.baseline.After(c.inputs, c.skipped)
	seen := make(map[*branchOwner]bool)

	for len(changed) > 0 {
		owner := changed[0]
		changed = changed[1:]

		if seen[owner] || c.unused[owner.key] {
			continue
		}

		seen[owner] = true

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
		if !fixed {
			continue
		}

		for _, site := range owner.routine.Calls {
			caller := c.sim.owners[site.Call.Parent()]
			if caller != nil && !site.Test && !c.removed[site.Call] {
				changed = append(changed, caller)
			}
		}
	}
}
