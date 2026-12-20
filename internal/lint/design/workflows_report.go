package design

import (
	"fmt"
	"go/token"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

type workflowGroup struct {
	edit
	search *workflowSearch
	seen   map[ssa.Instruction]bool
	names  []string
	field  string
}

func (s *workflowSearch) proposal(f *workflowFamily) edit {
	first := f.members[0]
	g := workflowGroup{search: s, seen: make(map[ssa.Instruction]bool)}
	g.pkg, g.pos = first.root.owner.pkg, first.root.fn.Pos()

	g.plan = observe.Refactoring{Kind: RepeatedWorkflow, Workflow: new(observe.WorkflowPlan)}
	for _, step := range first.shared {
		g.plan.Steps = append(g.plan.Steps, step.action)
	}

	for _, edge := range f.links {
		g.plan.Workflow.Connections = append(g.plan.Workflow.Connections, edge.describe())
	}

	for _, e := range f.reuse {
		g.plan.Workflow.SharedInputs = append(g.plan.Workflow.SharedInputs, e.describe())
	}

	for i, member := range f.members {
		g.collect(member, i)
	}

	g.plan.Target = g.plan.Workflow.Members[0]
	g.plan.Tests = s.program.TestReferences(g.functions())

	parts := g.compare(f)
	if first.output != nil {
		g.outputFields(f, parts)
	}

	g.estimate(f, parts)

	return g.finish(first.shared)
}

// A callback is part of the test evidence for the declaration that
// contains it. Keep the actual callback location for the finding.
func (g *workflowGroup) functions() []*ssa.Function {
	var functions []*ssa.Function

	seen := make(map[*ssa.Function]bool)
	for ins := range g.seen {
		fn := observe.Enclosing(ins.Parent())
		if !seen[fn] {
			seen[fn] = true
			functions = append(functions, fn)
		}
	}

	return functions
}

func (g *workflowGroup) collect(l workflowLane, index int) {
	g.names = append(g.names, l.root.label())
	span := l.root.member()
	w := g.plan.Workflow

	w.Members = append(w.Members, span)
	if index > 0 {
		g.plan.Evidence = append(g.plan.Evidence, span)
	}

	for _, step := range l.path {
		if g.seen[step.ins] {
			continue
		}

		g.seen[step.ins] = true
		g.record(step)

		if site, ok := step.ins.(ssa.CallInstruction); ok {
			g.registered(site)
		}
	}
}

// Show the body bound at this site separately from the ordered steps.
// In particular an append in a visitor can be repeated or skipped.
func (g *workflowGroup) registered(site ssa.CallInstruction) {
	for _, b := range g.search.callbacks[site] {
		span := b.member()
		if paths := b.trace(); len(paths) == 1 {
			var actions []string
			for _, step := range paths[0].steps {
				actions = append(actions, step.description())
			}

			if len(actions) > 0 {
				span.Name += " can " + strings.Join(actions, ", ")
			}
		}

		g.plan.Evidence = append(g.plan.Evidence, span)
	}
}

func (g *workflowGroup) record(step *workflowStep) {
	fn := step.owner()
	// Each package owns its file set. Interpreting positions in the
	// shared SSA program's file set can point to an unrelated package.
	files := g.search.bodies[fn].owner.routine.Files

	pos := step.position()
	if !pos.IsValid() || files.File(pos) == nil {
		return
	}

	label := fn.String() + " " + step.description()
	span := observe.Lines(nil).Add(files, label, pos, pos+1)
	g.plan.Evidence = append(g.plan.Evidence, span)
}

func (step *workflowStep) description() string {
	return strings.TrimSpace(step.action + " " + step.detail)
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

func (g *workflowGroup) action(steps []*workflowStep) string {
	const examples = 3

	var calls []string

	for _, step := range steps {
		if !step.anchor {
			continue
		}

		if call, ok := step.ins.(ssa.CallInstruction); ok {
			name := call.Common().StaticCallee().Object().Name()
			if !slices.Contains(calls, name) {
				calls = append(calls, name)
			}

			if len(calls) == examples {
				break
			}
		}
	}

	members := strings.Join(g.names[:min(len(g.names), examples)], ", ")
	if len(g.names) > examples {
		members += fmt.Sprintf(" and %d more", len(g.names)-examples)
	}

	action := members + " repeat ordered steps including " + strings.Join(calls, ", ")
	if g.field != "" {
		return action + ". Check why only some implementations set " + g.field
	}

	return action
}
func (g *workflowGroup) finish(steps []*workflowStep) edit {
	w := g.plan.Workflow

	g.plan.AddedLines = len(w.Additions)
	if w.FirstStep != 0 {
		steps = steps[w.FirstStep-1 : w.LastStep]
	}

	g.plan.Action = g.action(steps)

	g.plan.Limits = []string{
		"One path per implementation, with at most one loop iteration. Registration does NOT imply execution. Check alternate exits, aliases and cleanup order.",
	}
	if w.Limit != "" {
		g.plan.Limits = append(g.plan.Limits, w.Limit)
	}

	if w.FirstStep != 0 {
		if g.field == "" && w.Limit != "" {
			g.plan.Action += ". Keep deferred cleanup with the caller"
		}

		g.plan.Limits = append(
			g.plan.Limits,
			"Retain member 1 as the template. Count each repeated line once. Each entry in workflow.additions costs one line. Verify the proposed boundary before sharing.",
		)
	}

	return g.edit
}

// Only one-line charges for repeated source are shared between plans.
// An overlap does not lower the cost of either independent proposal.
func markWorkflowOverlaps(edits []edit) {
	type line struct {
		file string
		n    int
	}

	owners := make(map[line][]*observe.WorkflowPlan)

	for _, e := range edits {
		for _, span := range e.plan.Removed {
			key := line{span.Start.Filename, span.Start.Line}
			owners[key] = append(owners[key], e.plan.Workflow)
		}
	}

	for _, plans := range owners {
		if len(plans) > 1 {
			for _, w := range plans {
				w.OverlappingLines++
			}
		}
	}
}
