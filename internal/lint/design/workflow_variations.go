package design

import (
	"fmt"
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

// Keep local work in its original order, including calls to helpers
// expanded during the comparison. Those calls need no second adapter.
type workflowGap struct {
	text        string
	local, stop bool
}

func (l workflowLane) gaps() map[int]workflowGap {
	gaps := map[int]workflowGap{}

	next := 0
	for _, step := range l.path {
		if next < len(l.shared) && step == l.shared[next] {
			next++
			continue
		}

		gap := gaps[next]
		if gap.text != "" {
			gap.text += " then "
		}

		gap.text += step.owner().String() + " " + step.description()
		gap.local = gap.local || step.exit == nil
		gap.stop = gap.stop || step.checksError() || step.earlyExit()
		gaps[next] = gap
	}

	return gaps
}

func (g *workflowGroup) compare(f *workflowFamily) []workflowPart {
	parts := make([]workflowPart, len(g.plan.Steps))

	gaps := make([][]workflowGap, len(parts)+1)

	sources := make([]map[workflowUse]string, len(f.members))
	for i, l := range f.members {
		sources[i] = make(map[workflowUse]string, len(l.edges))
		for _, edge := range l.edges {
			sources[i][workflowUse{edge.to, edge.input}] = edge.source()
		}

		for stage, value := range l.gaps() {
			if gaps[stage] == nil {
				gaps[stage] = make([]workflowGap, len(f.members))
			}

			gaps[stage][i] = value
		}
	}

	for i := range gaps {
		var before []string
		if gaps[i] != nil {
			before = g.gap(i, gaps[i])
		}

		if i < len(parts) {
			parts[i] = g.stage(f, i, sources)
			parts[i].before = before
			parts[i].stop = slices.ContainsFunc(
				gaps[i],
				func(gap workflowGap) bool { return gap.stop },
			)
		}
	}

	f.bindInputs(parts)

	return parts
}

// A common input is paid for once. A common address still requires a
// read at each original use, so pass the location instead of its value.
func (f *workflowFamily) bindInputs(parts []workflowPart) {
	for _, link := range f.reuse {
		a, b := link.first, link.second

		prev, next := parts[a.step].params, parts[b.step].params
		if link.reload {
			delete(prev, a.path)
			delete(next, b.path)

			if f.classes[a].first == a {
				part := &parts[a.step]
				part.body = append(
					part.body,
					fmt.Sprintf(
						"Accept %s of step %d by reference and read it at each use",
						a.path,
						a.step+1,
					),
				)
			}

			continue
		}

		if _, ok := prev[a.path]; !ok {
			continue
		}

		if _, ok := next[b.path]; ok {
			next[b.path] = a.step
		}
	}
}

func (g *workflowGroup) gap(i int, gaps []workflowGap) []string {
	at := "before step 1"
	if i > 0 {
		at = "after step " + strconv.Itoa(i)
	}

	values := make([]string, len(gaps))

	var adapters []string

	for n, gap := range gaps {
		values[n] = gap.text
		if gap.text == "" {
			values[n] = "no extra step"
		}

		if gap.local {
			adapters = append(adapters, g.names[n])
		}
	}

	g.variation(at, workflowBehavior, values)

	if len(adapters) == 0 {
		return nil
	}

	add := workflowHook("the work "+at, adapters)
	if len(adapters) < len(g.names) {
		add = append(
			add,
			"Check for a callback before the optional work "+at,
			"Close the callback check",
		)
	}

	return add
}

// Wrap existing local statements in a callback. Retain the statements
// themselves, charge for the two delimiters, parameter and invocation.
func workflowHook(at string, callers []string) []string {
	lines := []string{"Accept a callback for " + at, "Invoke the callback for " + at}
	for _, name := range callers {
		lines = append(lines, "Open the callback in "+name, "Close the callback in "+name)
	}

	return lines
}

// The values for the same input are compared across the entire family.
// Sorting by the port, rather than the order of stores in a literal,
// keeps field reordering out of the differences.
func (g *workflowGroup) stage(
	f *workflowFamily,
	col int,
	sources []map[workflowUse]string,
) workflowPart {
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
	if result && !sameText(details) {
		g.variation(at, workflowResult, details)
	}

	if len(args) != 0 || !sameText(instances) {
		part := g.inputs(f, col, args, result)
		if !sameText(instances) {
			g.variation(at+" type arguments", workflowArgument, instances)
			part.body = append(part.body, "Specify type arguments for "+at)
		}

		return part
	}

	if !result && !sameText(details) {
		g.variation(at, workflowBehavior, details)
		return workflowPart{body: []string{"Pass the differing behavior at " + at}}
	}

	return workflowPart{}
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

type workflowChange struct {
	dynamic bool
	count   int
	path    string
}

func (g *workflowGroup) inputs(
	f *workflowFamily,
	col int,
	args map[string][]workflowPort,
	result bool,
) workflowPart {
	at := "step " + strconv.Itoa(col+1)
	varying := map[string]workflowChange{}

	for _, key := range slices.Sorted(maps.Keys(args)) {
		ports := args[key]

		values, name, usesResult := describePorts(ports)
		if !sameText(values) {
			kind := variationKind(ports)
			if result {
				kind = workflowResult
			} else if kind == workflowShape {
				kind = g.fieldKind(f, col, name, key, ports)
			}

			g.variation(at+" "+key, kind, values)
		} else if _, input := f.classes[workflowUse{col, key}]; !input || usesResult {
			continue
		}

		if !result {
			change := varying[name]
			change.dynamic = change.dynamic || usesResult
			change.count++
			change.path = key
			varying[name] = change
		}
	}

	part := workflowPart{params: map[string]int{}}

	for _, name := range slices.Sorted(maps.Keys(varying)) {
		if actions := g.parameter(f, col, name, varying[name]); len(actions) > 0 {
			part.body = append(part.body, actions...)
		} else {
			part.params[name] = -1
		}
	}

	return part
}

// A caller may supply a base record when all implementations use that
// type. Fill its shared fields in order. An input built using an earlier
// result and different record types needs a builder in each caller.
func (g *workflowGroup) parameter(
	f *workflowFamily,
	col int,
	name string,
	change workflowChange,
) []string {
	at := name + " of step " + strconv.Itoa(col+1)

	// A varying field derived from an earlier step cannot be supplied
	// by the caller before entering the shared routine.
	if change.dynamic {
		return workflowHook(at, g.names)
	}

	var writes []string

	for _, link := range f.links {
		if link.to == col && link.argument == name {
			writes = append(
				writes,
				"Build "+link.input+" from "+link.source(),
			)
		}
	}

	if len(writes) == 0 {
		return nil
	}

	if !f.sameRecord(col, name) {
		return workflowHook(at, g.names)
	}

	if change.count == 1 && strings.HasPrefix(change.path, name+".") {
		return []string{
			"Supply " + change.path + " of step " + strconv.Itoa(
				col+1,
			) + " in the existing literal",
		}
	}

	return append([]string{"Accept a base record for " + at}, writes...)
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

func describePorts(ports []workflowPort) ([]string, string, bool) {
	values := make([]string, len(ports))

	var name string

	usesResult := false
	for i, p := range ports {
		usesResult = usesResult || p.producer != ""

		values[i] = p.describe()
		if p.value != nil {
			name = p.argument
		}
	}

	return values, name, usesResult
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
	w := g.plan.Workflow

	w.Variations = append(
		w.Variations,
		observe.WorkflowVariation{At: at, Kind: kind, Values: values},
	)
	for i, value := range values {
		g.plan.Differences = append(
			g.plan.Differences,
			fmt.Sprintf("%s, %s: %s", at, g.names[i], value),
		)
	}
}
