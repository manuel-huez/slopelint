package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Matching an entire path can pair an earlier, unrelated call with
// a field initializer. Include complete literals on the same observed
// paths as candidates with their own boundaries. Use the same alignment,
// data flow tests and family selection as for full functions.
func (s *workflowSearch) recordMatches(
	matches []*workflowMatch,
	pair workflowPair,
) []*workflowMatch {
	for _, a := range pair.left.records {
		for _, b := range pair.right.records {
			if !a.matches(b) {
				continue
			}

			m := &workflowMatch{workflowPair: pair}
			if s.align(m, a.steps, b.steps, 0) && m.score == len(a.steps) &&
				newFamily(m.aligned()) != nil {
				matches = append(matches, m)
			}
		}
	}

	return matches
}

func (b *workflowBody) indexRecords() {
	if len(b.anchors) < workflowStages {
		return
	}

	seen := map[*ast.CompositeLit]bool{}

	for _, p := range b.paths {
		for i, s := range p.steps {
			if s.container() == nil || seen[s.literal] {
				continue
			}

			seen[s.literal] = true

			end := i + 1
			for end < len(p.steps) && p.steps[end].container() == s.literal && p.steps[end].ins.Block() == s.ins.Block() {
				end++
			}

			if end-i >= workflowStages {
				if record := b.record(s.literal, p.steps[i:end]); record != nil {
					b.records = append(b.records, record)
				}
			}
		}
	}
}

func (s *workflowStep) container() *ast.CompositeLit {
	call, ok := s.ins.(*ssa.Call)
	if !ok || !s.anchor {
		return nil
	}

	s.locate(call)

	return s.literal
}

func (step *workflowStep) locate(site ssa.CallInstruction) {
	if step.call != nil {
		return
	}

	pos := site.Common().Pos()

	ast.PreorderStack(step.owner().Syntax(), nil, func(n ast.Node, stack []ast.Node) bool {
		if pos < n.Pos() || pos >= n.End() {
			return false
		}

		call, ok := n.(*ast.CallExpr)
		if !ok || call.Lparen != pos {
			return true
		}

		step.call = call

		for i, node := range slices.Backward(stack) {
			switch node.(type) {
			case *ast.KeyValueExpr:
				if i > 0 {
					step.literal, _ = stack[i-1].(*ast.CompositeLit)
				}

				step.statement = node

				return false
			case ast.Stmt:
				step.statement = node
				return false
			}
		}

		return false
	})
}

// A keyed literal can be a whole shared operation inside otherwise
// unrelated callers. The same calls must build the same fields of the
// same named type. The other fields must be values a caller can pass.
type workflowOutput struct {
	typ     *types.Named
	steps   []*workflowStep
	literal *ast.CompositeLit
	fields  []string // indexed by step, empty for an intermediate result
	options map[string]outputValue
}

type outputValue struct {
	label    string
	variable bool
}

func (o *workflowOutput) matches(other *workflowOutput) bool {
	if o == nil || other == nil {
		return o == other
	}

	return sameWorkflowType(o.typ, other.typ) && slices.Equal(o.fields, other.fields)
}

// A caller can also do shared work before or after a literal.
// Keep the destination check when comparing those longer paths.
func (r workflowRow) differentOutputs() bool {
	a, b := r.a.output, r.b.output
	return a != nil && b != nil && (r.a.outputIndex != r.b.outputIndex || !a.matches(b))
}

func (l workflowLane) constructor() workflowLane {
	var o *workflowOutput

	i := 0

	for _, s := range l.shared {
		if !s.anchor {
			continue
		}

		if o == nil {
			o = s.output
		}

		if o == nil || s.owner() != l.root.fn || i >= len(o.steps) || o.steps[i] != s {
			return workflowLane{}
		}

		i++
	}

	if o == nil || i != len(o.steps) {
		return workflowLane{}
	}

	return workflowLane{root: l.root, path: o.steps, shared: o.steps, output: o}
}

func (b *workflowBody) record(literal *ast.CompositeLit, steps []*workflowStep) *workflowOutput {
	info := b.owner.pkg.TypesInfo

	t, ok := types.Unalias(info.TypeOf(literal)).(*types.Named)
	if !ok {
		return nil
	}

	if _, ok := t.Underlying().(*types.Struct); !ok {
		return nil
	}

	output := &workflowOutput{
		typ: t, literal: literal, steps: steps,
		fields:  make([]string, len(steps)),
		options: map[string]outputValue{},
	}

	calls := map[*ast.CallExpr]int{}
	for i, step := range steps {
		calls[step.call] = i
	}

	for _, elt := range literal.Elts {
		if !output.field(elt, info, calls) {
			return nil
		}
	}

	if !output.complete(calls) {
		return nil
	}

	for i, step := range steps {
		step.output = output
		step.outputIndex = i
	}

	return output
}

// Every call must be accounted for. A hidden computation or a nested
// callback prevents treating the literal as a single movable result.
func (o *workflowOutput) complete(calls map[*ast.CallExpr]int) bool {
	for node := range ast.Preorder(o.literal) {
		switch n := node.(type) {
		case *ast.CallExpr:
			if _, known := calls[n]; !known {
				return false
			}
		case *ast.FuncLit:
			return false
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				return false
			}
		}
	}

	return true
}

func (o *workflowOutput) field(elt ast.Expr, info *types.Info, calls map[*ast.CallExpr]int) bool {
	pair, ok := elt.(*ast.KeyValueExpr)
	if !ok {
		return false
	}

	field := pair.Key.(*ast.Ident).Name

	v := ast.Unparen(pair.Value)
	if c, ok := v.(*ast.CallExpr); ok {
		i, known := calls[c]
		if !known {
			return false
		}

		o.fields[i] = field

		return true
	}

	if c := info.Types[v].Value; c != nil {
		o.options[field] = outputValue{
			label: c.ExactString() + " (" + stateTypeName(info.TypeOf(v)) + ")",
		}

		return true
	}

	id, ok := v.(*ast.Ident)
	if !ok {
		return false
	}

	if _, ok := info.Uses[id].(*types.Var); !ok {
		return false
	}

	o.options[field] = outputValue{
		label:    id.Name + " (" + stateTypeName(info.TypeOf(v)) + ")",
		variable: true,
	}

	return true
}

func (g *workflowGroup) outputFields(f *workflowFamily) {
	o := f.members[0].output
	record := o.typ.Obj().Name()
	w := g.plan.Workflow

	for i, name := range o.fields {
		if name != "" {
			w.Connections = append(
				w.Connections,
				fmt.Sprintf("step %d result 1 sets %s.%s", i+1, record, name),
			)
		}
	}

	fields := map[string]outputValue{}
	for _, member := range f.members {
		maps.Copy(fields, member.output.options)
	}

	for _, field := range slices.Sorted(maps.Keys(fields)) {
		full := record + "." + field

		kind, values := f.outputValues(field)
		g.variation(full, kind, values)

		if kind == workflowShape && g.field == "" {
			g.field = full
		}
	}
}

func (f *workflowFamily) outputValues(field string) (string, []string) {
	kind := workflowOption

	values := make([]string, len(f.members))
	for i, member := range f.members {
		value, present := member.output.options[field]

		values[i] = value.label
		if !present {
			kind = workflowShape
			values[i] = "omitted (zero value)"
		} else if value.variable && kind != workflowShape {
			kind = workflowArgument
		}
	}

	return kind, values
}
