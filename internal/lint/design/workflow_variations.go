package design

import (
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

const (
	workflowOption   = "configuration"
	workflowArgument = "input"
	workflowBehavior = "behavior"
	workflowShape    = "field presence"
	workflowResult   = "result"
)

// A gap is the work a member does before, between or after common steps.
func (g *workflowGroup) compare(f *workflowFamily) {
	gaps := make([][]string, len(g.plan.Steps)+1)

	sources := make([]map[workflowUse]string, len(f.members))
	for i, l := range f.members {
		sources[i] = make(map[workflowUse]string, len(l.edges))
		for _, edge := range l.edges {
			sources[i][workflowUse{edge.to, edge.input}] = edge.source()
		}

		next := 0
		for _, step := range l.path {
			if next < len(l.shared) && step == l.shared[next] {
				next++
				continue
			}

			if gaps[next] == nil {
				gaps[next] = make([]string, len(f.members))
			}

			if gaps[next][i] != "" {
				gaps[next][i] += " then "
			}

			gaps[next][i] += step.owner().String() + " " + step.description()
		}
	}

	for i, values := range gaps {
		if values != nil {
			g.gap(i, values)
		}

		if i < len(g.plan.Steps) {
			g.stage(f, i, sources)
		}
	}
}

func (g *workflowGroup) gap(i int, values []string) {
	at := "before step 1"
	if i > 0 {
		at = "after step " + strconv.Itoa(i)
	}

	for n, gap := range values {
		if gap == "" {
			values[n] = "no extra step"
		}
	}

	g.variation(at, workflowBehavior, values)
}

// The values for the same input are compared across the entire family.
// Compare fields by name so reordering a literal creates no difference.
func (g *workflowGroup) stage(
	f *workflowFamily,
	col int,
	sources []map[workflowUse]string,
) {
	args := map[string][]workflowPort{}

	details := make([]string, len(f.members))

	instances := make([]string, len(f.members))
	for i, member := range f.members {
		step := member.shared[col]

		details[i] = step.detail

		instances[i] = step.typeArguments()
		for _, port := range step.ports() {
			if args[port.path] == nil {
				args[port.path] = make([]workflowPort, len(f.members))
			}

			port.producer = sources[i][workflowUse{col, port.path}]

			args[port.path][i] = port
		}
	}

	at := "step " + strconv.Itoa(col+1)

	_, result := f.members[0].shared[col].ins.(*ssa.Return)
	if result {
		g.variation(at, workflowResult, details)
	}

	for _, key := range slices.Sorted(maps.Keys(args)) {
		ports := args[key]

		values, name := describePorts(ports)

		kind := variationKind(ports)
		if result {
			kind = workflowResult
		} else if kind == workflowShape {
			kind = g.fieldKind(f, col, name, key, ports)
		}

		g.variation(at+" "+key, kind, values)
	}

	if !sameText(instances) {
		g.variation(at+" type arguments", workflowArgument, instances)
	} else if len(args) == 0 && !result {
		g.variation(at, workflowBehavior, details)
	}
}

func (step *workflowStep) typeArguments() string {
	call, ok := step.ins.(ssa.CallInstruction)
	if !ok {
		return ""
	}

	fn := call.Common().StaticCallee()
	if fn == nil || len(fn.TypeArgs()) == 0 {
		return ""
	}

	var args []string
	for _, t := range fn.TypeArgs() {
		args = append(args, stateTypeName(t))
	}

	return strings.Join(args, ", ")
}

func (step *workflowStep) argument(name string) ssa.Value {
	for _, port := range step.ports() {
		if port.argument == name {
			return port.origin
		}
	}

	return nil
}

// An inherited value is not a missing field. Only flag a top-level
// field absent from a freshly built record; comparing a whole field
// with its subfields or parts of a string cannot establish absence.
func (g *workflowGroup) fieldKind(
	f *workflowFamily,
	col int,
	name, key string,
	ports []workflowPort,
) string {
	if !f.fieldDifference(col, name, key, ports) {
		return workflowArgument
	}

	if g.field == "" {
		t := f.members[0].shared[col].argument(name).Type()

		g.field = strings.TrimPrefix(key, name)
		if named, ok := types.Unalias(t).(*types.Named); ok {
			g.field = named.Obj().Name() + g.field
		}
	}

	return workflowShape
}

func (f *workflowFamily) fieldDifference(col int, name, key string, ports []workflowPort) bool {
	field := strings.TrimPrefix(key, name)
	if !strings.HasPrefix(field, ".") || strings.ContainsAny(field[1:], ". [") ||
		!f.sameRecord(col, name) {
		return false
	}

	for i, port := range ports {
		if port.value == nil && !omitsField(f.members[i].shared[col].argument(name), field) {
			return false
		}
	}

	return true
}

func omitsField(v ssa.Value, field string) bool {
	load, ok := v.(*ssa.UnOp)
	if !ok {
		return false
	}

	alloc, ok := load.X.(*ssa.Alloc)
	if !ok {
		return false
	}

	for _, ref := range *alloc.Referrers() {
		switch r := ref.(type) {
		case *ssa.FieldAddr:
			if workflowField(alloc, r.Field) == field {
				return false
			}
		case *ssa.UnOp:
		default:
			return false
		}
	}

	return true
}

func (f *workflowFamily) sameRecord(col int, name string) bool {
	var record types.Type

	for _, member := range f.members {
		v := member.shared[col].argument(name)
		if v == nil {
			return false
		}

		t := v.Type()
		if _, ok := t.Underlying().(*types.Struct); !ok ||
			record != nil && !sameWorkflowType(record, t) {
			return false
		}

		record = t
	}

	return record != nil
}

// A separately checked package may import a different types.Package
// instance for the same declaration. Only unify non-generic package
// declarations with the same full name and underlying representation.
func sameWorkflowType(a, b types.Type) bool {
	if types.Identical(a, b) {
		return true
	}

	return packageType(a) && packageType(b) && stateTypeName(a) == stateTypeName(b) &&
		types.TypeString(a.Underlying(), nil) == types.TypeString(b.Underlying(), nil)
}

func packageType(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)

	return ok && n.TypeArgs().Len() == 0 && n.TypeParams().Len() == 0 && n.Obj().Pkg() != nil &&
		n.Obj().Parent() == n.Obj().Pkg().Scope()
}

func sameText(values []string) bool {
	return !slices.ContainsFunc(values[1:], func(s string) bool { return s != values[0] })
}

func describePorts(ports []workflowPort) ([]string, string) {
	values := make([]string, len(ports))

	var name string

	for i, p := range ports {
		values[i] = p.describe()
		if p.value != nil {
			name = p.argument
		}
	}

	return values, name
}

func variationKind(ports []workflowPort) string {
	literal := true
	behavior := false

	for _, port := range ports {
		switch port.value.(type) {
		case nil:
			return workflowShape
		case *ssa.Const:
		case *ssa.Call, *ssa.Extract, *ssa.Function, *ssa.MakeClosure:
			behavior = true
		default:
			literal = false
		}
	}

	switch {
	case behavior:
		return workflowBehavior
	case literal:
		return workflowOption
	default:
		return workflowArgument
	}
}

func (g *workflowGroup) variation(at, kind string, values []string) {
	if sameText(values) {
		return
	}

	w := g.plan.Workflow

	w.Variations = append(
		w.Variations,
		observe.WorkflowVariation{At: at, Kind: kind, Values: values},
	)
}
