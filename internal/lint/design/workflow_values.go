package design

import (
	"fmt"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// A port selects one argument, result or field in a value passed between
// operations. Keep tuple slots and field paths separate. A common callee
// alone says nothing about which result reached the next operation.
type workflowPort struct {
	producer       string
	path, argument string
	value          ssa.Value
	origin         ssa.Value
	root           ssa.Value
	selection      []int
	concrete       types.Type
}

func (p workflowPort) describe() string {
	value := p.label()
	if p.concrete != nil {
		return value + " as " + stateTypeName(p.concrete)
	}

	return value
}
func (p workflowPort) label() string {
	if p.value == nil {
		return "no explicit value observed"
	}

	if p.producer != "" {
		return "from " + p.producer
	}

	if c, ok := p.value.(*ssa.Const); ok {
		return constantLabel(c) + " (" + c.Type().String() + ")"
	}

	if _, param := p.root.(*ssa.Parameter); param && len(p.selection) > 0 {
		return workflowValue(p.root) + selectionName(p.root.Type(), p.selection)
	}

	if x, ok := p.value.(*ssa.Extract); ok {
		return fmt.Sprintf("%s result %d", workflowValue(p.value), x.Index+1)
	}

	return workflowValue(p.value)
}

// Only follow checked, unambiguous snapshots of records and fresh array
// literals. An unresolved value stays an input to the proposed helper.
type portList struct {
	ports    []workflowPort
	left     int
	name     string
	origin   ssa.Value
	consumer ssa.Instruction
}

// Wrapping a value in an interface or a representation-preserving
// type change keeps its origin. A numeric conversion is different.
func unpackValue(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return v
		}
	}
}

func (l *portList) argument(name string, value ssa.Value) {
	l.name, l.origin = name, value
	start := len(l.ports)
	l.input(name, value, l.consumer)

	if l.left < 0 {
		// Never compare two partial records as if the missing fields were absent.
		l.ports = append(
			l.ports[:start],
			workflowPort{path: name, argument: name, value: value, origin: value},
		)
	}
}

func (l *portList) input(path string, v ssa.Value, use ssa.Instruction) {
	l.left--
	if l.left < 0 {
		return
	}

	box, _ := v.(*ssa.MakeInterface)

	v = unpackValue(v)
	switch x := v.(type) {
	case *ssa.UnOp:
		if l.loaded(path, x, use) {
			return
		}
	case *ssa.Slice:
		if wholeSlice(x) && l.record(path, x.X, x, use) {
			return
		}
	case *ssa.BinOp:
		if x.Op == token.ADD && types.Identical(x.Type(), types.Typ[types.String]) {
			l.input(path+" left", x.X, x)
			l.input(path+" right", x.Y, x)

			return
		}
	}

	p := workflowPort{path: path, value: v, argument: l.name, origin: l.origin}
	if box != nil && !types.Identical(box.X.Type(), v.Type()) {
		p.concrete = box.X.Type()
	}

	l.ports = append(l.ports, p)
}

func wholeSlice(x *ssa.Slice) bool { return x.Low == nil && x.High == nil && x.Max == nil }

func (l *portList) loaded(path string, x *ssa.UnOp, use ssa.Instruction) bool {
	if x.Op != token.MUL {
		return false
	}

	if v, _ := observe.CapturedValue(x); v != nil {
		l.input(path, v, nil)
		return true
	}

	return l.record(path, x.X, x, use)
}

func (l *portList) record(path string, root ssa.Value, at, use ssa.Instruction) bool {
	if !observe.ExclusiveResult(root, at, use) {
		return false
	}

	stores := observe.ResultStores(root, at)
	if len(stores) == 0 || len(stores) > l.left {
		return false
	}

	for _, store := range stores {
		port := path + storagePath(store.Addr)
		if initial := observe.AddressedResult(store); initial != nil {
			l.input(port+" by address", initial, nil)
		} else {
			l.input(port, store.Val, store)
		}
	}

	return true
}

// ResultStores can return leaves several levels below the root.
func storagePath(addr ssa.Value) string {
	switch value := addr.(type) {
	case *ssa.FieldAddr:
		return storagePath(value.X) + workflowField(value.X, value.Field)
	case *ssa.IndexAddr:
		return storagePath(value.X) + "[" + workflowValue(value.Index) + "]"
	default:
		return ""
	}
}

func (step *workflowStep) ports() []workflowPort {
	if step.inputs != nil {
		return step.inputs
	}

	l := portList{consumer: step.ins, left: workflowSteps, ports: []workflowPort{}}

	switch x := step.ins.(type) {
	case ssa.CallInstruction:
		for i, arg := range x.Common().Args {
			l.argument("argument "+strconv.Itoa(i+1), arg)
		}
	case *ssa.Return:
		for i, result := range x.Results {
			l.argument("result "+strconv.Itoa(i+1), result)
		}
	case *ssa.Store:
		l.argument("value", x.Val)
	}

	for i, p := range l.ports {
		l.ports[i].root, l.ports[i].selection = workflowOrigin(p.value)
	}

	step.inputs = l.ports

	return step.inputs
}

// A link survives a comparison only when both sides pass the same
// numbered result to the same input of the later operation.
type workflowLink struct {
	from, to, slot          int
	input, output, argument string
}

// A helper contributes only the exit selected for this path. If it
// occurs more than once, a formal alone cannot identify its caller.
type workflowBindings struct {
	arguments map[ssa.Value]ssa.Value
	results   map[*ssa.Call][]ssa.Value
	calls     map[*ssa.Function]int
}

func (l workflowLane) bindings() workflowBindings {
	var b workflowBindings

	for _, step := range l.path {
		if step.exit == nil {
			continue
		}

		call := step.ins.(*ssa.Call)

		if b.results == nil {
			b.results = make(map[*ssa.Call][]ssa.Value)
			b.calls = make(map[*ssa.Function]int)
			b.arguments = make(map[ssa.Value]ssa.Value)
		}

		b.calls[step.exit.Parent()]++

		b.results[call] = step.exit.Results
		for i, param := range step.exit.Parent().Params {
			if _, seen := b.arguments[param]; seen || i >= len(call.Call.Args) {
				b.arguments[param] = nil
			} else {
				b.arguments[param] = call.Call.Args[i]
			}
		}
	}

	return b
}

// A field read may require tracing the writes to an entire record.
// Resolve the local part just once, independently of the caller path.
func workflowOrigin(v ssa.Value, selected ...int) (ssa.Value, []int) {
	v = unpackValue(v)
	switch v.(type) {
	case *ssa.UnOp, *ssa.Field, *ssa.Index:
		root, path := observe.ValueOrigin(v, selected...)
		if root == nil && len(selected) == 0 {
			return v, nil
		}

		return unpackValue(root), path
	}

	if len(selected) != 0 {
		return observe.ValueOrigin(v, selected...)
	}

	return v, nil
}

type workflowOperand struct {
	root      ssa.Value
	selection string
	slot      int
	address   bool
}

// A field can be read repeatedly while constructing one result.
// The same pointer and field identify a location, not a stable value.
// Use only for input grouping, never to forward a producer's result.
func (v workflowOperand) recordInput() workflowOperand {
	read, ok := v.root.(*ssa.UnOp)
	if !ok || read.Op != token.MUL || v.selection != "" {
		return v
	}

	field, ok := read.X.(*ssa.FieldAddr)
	if !ok {
		return v
	}

	path := workflowField(field.X, field.Field)
	if path == "" {
		return v
	}

	return workflowOperand{root: field.X, selection: path, address: true}
}

func (b workflowBindings) source(p workflowPort) workflowOperand {
	v, path := p.root, p.selection
	for range workflowSteps {
		if v == nil || b.calls[v.Parent()] > 1 {
			return workflowOperand{}
		}

		switch v.(type) {
		case *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
			return workflowOperand{}
		}

		next := b.arguments[v]
		if next == nil {
			call, slot := observe.ResultCallSlot(v)
			if call == nil {
				return workflowOperand{root: v, selection: selectionName(v.Type(), path)}
			}

			outputs := b.results[call]
			if slot >= len(outputs) {
				return workflowOperand{
					root:      call,
					selection: selectionName(v.Type(), path),
					slot:      slot,
				}
			}

			next = outputs[slot]
		}

		v, path = workflowOrigin(next, path...)
	}

	return workflowOperand{}
}

func selectionName(t types.Type, indices []int) string {
	var name strings.Builder

	for _, i := range indices {
		switch shape := t.Underlying().(type) {
		case *types.Struct:
			f := shape.Field(i)
			name.WriteString("." + f.Name())
			t = f.Type()
		case *types.Array:
			name.WriteString("[" + strconv.Itoa(i) + "]")

			t = shape.Elem()
		case *types.Slice:
			name.WriteString("[" + strconv.Itoa(i) + "]")

			t = shape.Elem()
		}
	}

	return name.String()
}

// The same non-constant input can tie a precondition to the operation
// that supplies a result. Keep this distinct from passing a result.
type workflowUse struct {
	step int
	path string
}

type workflowReuse struct {
	first, second workflowUse
	reload        bool
}

func (e workflowReuse) describe() string {
	detail := "use the same input"
	if e.reload {
		detail = "share a source but require separate reads"
	}

	return fmt.Sprintf(
		"step %d %s and step %d %s %s",
		e.first.step+1,
		e.first.path,
		e.second.step+1,
		e.second.path, detail,
	)
}

// Each class is identified by its first input. Refine the partition
// for each new member, rather than intersecting adjacent pairs. If
// only one member reuses a value in the middle, its first and last
// uses can still be common to all members.
type workflowInputGroup struct {
	first  workflowUse
	reload bool
}

type workflowClasses map[workflowUse]workflowInputGroup
type workflowClass struct {
	previous workflowInputGroup
	operand  workflowOperand
}

type workflowPartition struct {
	previous, classes workflowClasses
	seen              map[workflowClass]workflowUse
	reuse             []workflowReuse
}

func (p *workflowPartition) add(use workflowUse, operand workflowOperand) {
	prior, exists := p.previous[use]
	if p.previous != nil && !exists {
		return
	}

	key := workflowClass{prior, operand}

	p.classes[use] = workflowInputGroup{use, prior.reload || operand.address}
	if last, ok := p.seen[key]; ok {
		p.classes[use] = p.classes[last]
		if last.step != use.step {
			p.reuse = append(p.reuse, workflowReuse{last, use, p.classes[use].reload})
		}
	}

	p.seen[key] = use
}

func (l *workflowLane) traceInputs(previous workflowClasses) (workflowClasses, []workflowReuse) {
	partition := workflowPartition{
		previous: previous,
		classes:  workflowClasses{},
		seen:     map[workflowClass]workflowUse{},
	}
	incoming := map[ssa.Value]int{}
	bindings := l.bindings()

	l.edges = nil
	for i, step := range l.shared {
		if !step.anchor {
			continue
		}

		for _, port := range step.ports() {
			operand := bindings.source(port)
			if operand.root == nil {
				continue
			}

			if j, known := incoming[operand.root]; known && l.shared[j].ins != step.ins {
				l.edges = append(
					l.edges,
					workflowLink{
						from:     j,
						to:       i,
						slot:     operand.slot,
						input:    port.path,
						output:   operand.selection,
						argument: port.argument,
					},
				)
			}

			if _, call := step.ins.(ssa.CallInstruction); call {
				if l.output != nil && port.path == port.argument {
					operand = operand.recordInput()
				}

				partition.add(workflowUse{i, port.path}, operand)
			}
		}

		if call, ok := step.ins.(*ssa.Call); ok {
			incoming[call] = i
		}
	}

	return partition.classes, partition.reuse
}

func (edge workflowLink) source() string {
	return fmt.Sprintf("step %d result %d%s", edge.from+1, edge.slot+1, edge.output)
}

func (edge workflowLink) describe() string {
	return fmt.Sprintf("%s feeds step %d %s", edge.source(), edge.to+1, edge.input)
}
