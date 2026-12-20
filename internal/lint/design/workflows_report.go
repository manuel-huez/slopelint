package design

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

type workflowGroup struct {
	edit
	bodies   map[*ssa.Function]*workflowBody
	names    []string
	members  map[*workflowBody]bool
	evidence map[ssa.Instruction]bool
	hooks    map[int]bool
}

func (s *workflowSearch) proposals(matches []*workflowMatch) []edit {
	covered := make(map[*ssa.Function]*workflowGroup)
	groups := make(map[string]*workflowGroup)

	var ordered []*workflowGroup

	for _, m := range matches {
		var steps []string

		for _, row := range m.rows {
			if row.common() {
				steps = append(steps, row.a.action)
			}
		}

		key := strings.Join(steps, "\n")

		group := groups[key]
		if m.overlaps(covered, group) {
			continue
		}

		if group == nil {
			group = s.newWorkflowGroup(m.left, steps)
			groups[key] = group
			ordered = append(ordered, group)
		}

		group.add(m.left, m)
		group.add(m.right, m)

		for _, row := range m.rows {
			if row.common() {
				covered[row.a.ins.Parent()] = group
				covered[row.b.ins.Parent()] = group
			}
		}
	}

	edits := make([]edit, 0, len(ordered))
	for _, g := range ordered {
		var functions []*ssa.Function

		seen := make(map[*ssa.Function]bool)

		for ins := range g.evidence {
			fn := ins.Parent()
			if !seen[fn] {
				seen[fn] = true
				functions = append(functions, fn)
			}
		}

		g.plan.Tests = s.program.TestReferences(functions)
		edits = append(edits, g.finish())
	}

	return edits
}

func (m *workflowMatch) overlaps(
	covered map[*ssa.Function]*workflowGroup,
	group *workflowGroup,
) bool {
	for _, row := range m.rows {
		if !row.common() {
			continue
		}

		for _, step := range []*workflowStep{row.a, row.b} {
			if previous := covered[step.ins.Parent()]; previous != nil && previous != group {
				return true
			}
		}
	}

	return false
}

func (s *workflowSearch) newWorkflowGroup(root *workflowBody, steps []string) *workflowGroup {
	site := root.owner
	g := &workflowGroup{
		bodies:   s.bodies,
		members:  make(map[*workflowBody]bool),
		evidence: make(map[ssa.Instruction]bool),
		hooks:    make(map[int]bool),
	}
	g.pkg, g.pos = site.pkg, site.fn.Name.Pos()
	g.plan = observe.Refactoring{
		Kind:   RepeatedWorkflow,
		Target: spanOf(site.pkg, site.fn, root.owner.routine.Function.String()),
		Steps:  steps,
	}

	return g
}

func (g *workflowGroup) add(body *workflowBody, m *workflowMatch) {
	if g.members[body] {
		return
	}

	g.members[body] = true
	fn := body.owner.routine.Function

	qualifier := body.owner.pkg.TypesPkg.Name()
	if recv := fn.Signature.Recv(); recv != nil {
		qualifier = types.TypeString(
			recv.Type(),
			func(pkg *types.Package) string { return pkg.Name() },
		)
	}

	g.names = append(g.names, qualifier+"."+fn.Name())
	if len(g.names) > 1 {
		site := body.owner
		g.plan.Evidence = append(g.plan.Evidence, spanOf(site.pkg, site.fn, fn.String()))
	}

	stage := 0

	for _, row := range m.rows {
		if body == m.right {
			row.a, row.b = row.b, row.a
		}

		if row.a == nil {
			continue
		}

		if row.common() {
			stage++
		}

		g.record(row, stage)
	}
}

func (g *workflowGroup) record(row workflowRow, stage int) {
	step := row.a
	if g.evidence[step.ins] {
		return
	}

	g.evidence[step.ins] = true
	fn := step.ins.Parent()
	description := strings.TrimSpace(step.action + " " + step.detail)
	label := fn.String() + " " + description

	// SSA instructions retain positions in the source package's own
	// file set. The shared program's file set can describe another file.
	files := g.bodies[fn].owner.routine.Files
	if pos := step.position(); pos.IsValid() && files.File(pos) != nil {
		span := observe.Lines(nil).Add(files, label, pos, pos+1)

		g.plan.Evidence = append(g.plan.Evidence, span)
		if row.common() && len(g.names) > 1 && step.anchor {
			switch step.ins.(type) {
			case *ssa.Call, *ssa.Store:
				g.plan.Removed = append(g.plan.Removed, span)
			}
		}
	}

	if !row.common() {
		position := "before step 1"
		if stage > 0 {
			position = fmt.Sprintf("after step %d", stage)
		}

		g.plan.Differences = append(g.plan.Differences, position+", "+label)
		if row.b == nil {
			g.hooks[stage] = true
		}
	} else if step.detail != row.b.detail {
		g.plan.Differences = append(g.plan.Differences, fmt.Sprintf("at step %d, %s", stage, label))
	}
}

func (step *workflowStep) position() token.Pos {
	switch ins := step.ins.(type) {
	case *ssa.If:
		if result, ok := ins.Cond.(*ssa.Extract); ok {
			return result.Tuple.Pos()
		}

		return ins.Cond.Pos()
	case *ssa.Store:
		return ins.Addr.Pos()
	default:
		return ins.Pos()
	}
}

func (g *workflowGroup) finish() edit {
	// Keep the first implementation. Charge a shared function header
	// and closing brace, each caller, and one adapter per distinct gap.
	const signatureLines = 2

	g.plan.AddedLines = signatureLines + len(g.names) + len(g.hooks)

	// Keep the diagnostic short. The report retains fully qualified names
	// and every operation, including repeated calls.
	const examples = 3

	var calls []string

	for _, step := range g.plan.Steps {
		if name, ok := strings.CutPrefix(step, "call "); ok {
			name = name[strings.LastIndexByte(name, '.')+1:]
			if !slices.Contains(calls, name) {
				calls = append(calls, name)
				if len(calls) == examples {
					break
				}
			}
		}
	}

	members := strings.Join(g.names[:min(len(g.names), examples)], ", ")
	if len(g.names) > examples {
		members += fmt.Sprintf(" and %d more", len(g.names)-examples)
	}

	g.plan.Action = members + " repeat ordered steps including " +
		strings.Join(calls, ", ") + ". Compare state changes, callbacks and failure handling"
	g.plan.Limits = []string{
		"Shows one path through each implementation and at most one loop iteration. Check callback effects and error ordering.",
		"Counts one source line per repeated call or store beyond the first implementation. Adds a helper boundary, callers and adapters for gaps.",
	}

	return g.edit
}
