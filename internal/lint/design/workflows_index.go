package design

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

// Registration and invocation have different ordering. A callback owns
// its own paths, even when the caller schedules it more than once.
type callbackUse struct {
	site ssa.CallInstruction
	arg  int
}

func (u callbackUse) String() string {
	if u.arg >= 0 {
		return fmt.Sprintf("callback argument %d of %s", u.arg+1, workflowCallName(u.site.Common()))
	}

	switch u.site.(type) {
	case *ssa.Defer:
		return "deferred callback"
	case *ssa.Go:
		return "goroutine"
	}

	return "direct callback"
}

func (b *workflowBody) key() string {
	if b.fn.Parent() != nil {
		return b.fn.String()
	}

	return b.owner.key
}

func (s *workflowSearch) index(
	d *declarations,
	functions []*function,
) map[*ast.FuncDecl]*workflowBody {
	s.clients = make(map[string][]*workflowBody)
	s.callbacks = make(map[ssa.CallInstruction][]*workflowBody)
	decls := make(map[*ast.FuncDecl]*workflowBody)

	for _, owner := range functions {
		fn := owner.routine.Function
		s.declare(owner, fn)
		decls[owner.fn] = s.bodies[fn]
	}

	for fn, b := range s.bodies {
		labels := make(map[string]bool)

		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				if site, ok := ins.(ssa.CallInstruction); ok {
					s.link(d, b, site, labels)
				}
			}
		}

		for label := range labels {
			s.clients[label] = append(s.clients[label], b)
		}
	}

	return decls
}

func (s *workflowSearch) declare(owner *function, fn *ssa.Function) {
	if len(fn.Blocks) > 0 && len(fn.Blocks) <= workflowBlocks && fn.Syntax() != nil {
		s.bodies[fn] = &workflowBody{owner: owner, fn: fn}
	}

	for _, nested := range fn.AnonFuncs {
		s.declare(owner, nested)
	}
}

func (s *workflowSearch) nestedWrite(fn *ssa.Function, pos token.Pos) *workflowBody {
	for _, child := range fn.AnonFuncs {
		if n := child.Syntax(); n != nil && n.Pos() <= pos && pos < n.End() {
			return s.nestedWrite(child, pos)
		}
	}

	return s.bodies[fn]
}

// Keep the declaration identity of generic and effectful calls even
// when a return summary cannot safely expand their bodies.
func (s *workflowSearch) link(
	d *declarations,
	b *workflowBody,
	site ssa.CallInstruction,
	labels map[string]bool,
) {
	c := site.Common()
	s.register(d, site)

	target := c.StaticCallee()
	if target == nil {
		return
	}

	if child := s.bodies[target]; child != nil && target.Parent() != nil {
		child.uses = append(child.uses, callbackUse{site, -1})
	}

	if call, ok := site.(*ssa.Call); ok {
		if target.Parent() == nil {
			target = s.program.Scenarios.Callee(call)
		}

		if callee := s.bodies[target]; callee != nil && callee != b {
			b.addCall(call, callee)
		}
	}

	name := d.operation(c.StaticCallee())
	if name == "" {
		return
	}

	if b.operations == nil {
		b.operations = make(map[ssa.CallInstruction]string)
	}

	b.operations[site] = name
	labels[name] = true
}

func (s *workflowSearch) register(d *declarations, site ssa.CallInstruction) {
	for i, arg := range site.Common().Args {
		target := s.bodies[d.callback(unpackValue(arg))]
		if target == nil {
			continue
		}

		use := callbackUse{site, i}
		if !s.mayUse(use, s.program.Scenarios.OpenReturns(), workflowDepth) {
			continue
		}

		target.uses = append(target.uses, use)
		s.callbacks[site] = append(s.callbacks[site], target)
	}
}

// Ignore a callback passed only to an unused parameter or to a
// statically disabled arm. A stored or escaping value stays a possible
// registration. Its body is never spliced into the registration site.
func (s *workflowSearch) mayUse(use callbackUse, parent observe.ReturnPath, depth int) bool {
	call, ok := use.site.(*ssa.Call)
	if !ok || depth == 0 {
		return true
	}

	fn := s.program.Scenarios.Callee(call)
	if fn == nil || use.arg >= len(fn.Params) {
		return true
	}

	path, ok := parent.Enter(call, fn)
	if !ok {
		return true
	}

	return s.forwarded(path, fn.Params[use.arg], depth)
}

func (s *workflowSearch) forwarded(path observe.ReturnPath, param *ssa.Parameter, depth int) bool {
	for _, ref := range *param.Referrers() {
		if !path.Reaches(ref.Block()) {
			continue
		}

		forward, ok := ref.(*ssa.Call)
		if !ok || forward.Call.Value == param {
			return true
		}

		for i, arg := range forward.Call.Args {
			if arg == param && s.mayUse(callbackUse{forward, i}, path, depth-1) {
				return true
			}
		}
	}

	return false
}

func (d *declarations) operation(target *ssa.Function) string {
	obj, _ := target.Object().(*types.Func)
	if obj == nil || obj.Pkg() == nil || d.Packages[obj.Pkg().Path()] == nil {
		return ""
	}

	return obj.Origin().FullName()
}

func (b *workflowBody) addCall(call *ssa.Call, target *workflowBody) {
	if b.calls == nil {
		b.calls = make(map[*ssa.Call]*workflowBody)
	}

	b.calls[call] = target
	target.addCaller(b)
}

func (b *workflowBody) addCaller(caller *workflowBody) {
	if b.parents == nil {
		b.parents = make(map[*workflowBody]bool)
	}

	b.parents[caller] = true
}

// The enclosing declaration owns test references and its original file set.
func (b *workflowBody) member() observe.Span {
	label := b.fn.String()

	var sites []string
	for _, u := range b.uses {
		sites = append(sites, u.String())
	}

	if len(sites) > 0 {
		slices.Sort(sites)
		label += " (" + strings.Join(slices.Compact(sites), ", ") + ")"
	}

	return spanOf(b.owner.pkg, b.fn.Syntax(), label)
}

func (b *workflowBody) label() string {
	if b.fn.Parent() != nil {
		fn := b.owner.routine.Function

		return (&workflowBody{owner: b.owner, fn: fn}).label() + fmt.Sprintf(
			" callback at line %d",
			b.owner.routine.Files.PositionFor(b.fn.Pos(), false).Line,
		)
	}

	qualifier := b.owner.pkg.TypesPkg.Name()
	if recv := b.fn.Signature.Recv(); recv != nil {
		qualifier = types.TypeString(
			recv.Type(),
			func(pkg *types.Package) string { return pkg.Name() },
		)
	}

	return qualifier + "." + b.fn.Name()
}

func (s *workflowSearch) possible(b *workflowBody) bool {
	for fn := b.fn; fn.Parent() != nil; fn = fn.Parent() {
		owner := s.bodies[fn]
		if owner == nil || !slices.ContainsFunc(owner.uses, func(u callbackUse) bool {
			return observe.Enclosing(u.site.Parent()) == b.owner.routine.Function
		}) {
			return false
		}
	}

	return true
}

// A popular operation cannot seed all pairs of its callers. A typed edge
// into a particular argument or record field is a more selective index.
// Only inspect callers affected by the fanout cap.
type workflowConnection struct {
	producer, consumer, input, output string
	slot                              int
}

func (s *workflowSearch) linkedClients(pairs map[workflowPair]bool) {
	groups := map[workflowConnection][]*workflowBody{}

	indexed := map[*workflowBody]bool{}

	for _, clients := range s.clients {
		if len(clients) <= workflowFanout {
			continue
		}

		for _, b := range clients {
			if !indexed[b] && len(b.operations) >= workflowStages {
				s.indexConnections(b, groups)
				indexed[b] = true
			}
		}
	}

	for edge, clients := range groups {
		if len(clients) <= workflowFanout {
			meet(nil, pairs, clients, 1)
			continue
		}

		edge.siblings(pairs, clients)
	}
}

// Require a third operation as well as a shared data dependency.
// One representative for the whole edge can hide unrelated families.
func (edge workflowConnection) siblings(pairs map[workflowPair]bool, clients []*workflowBody) {
	slices.SortFunc(
		clients,
		func(a, b *workflowBody) int { return strings.Compare(a.key(), b.key()) },
	)

	groups := map[string][]*workflowBody{}

	for _, body := range clients {
		for _, label := range body.operations {
			if label == edge.producer || label == edge.consumer {
				continue
			}

			group := groups[label]
			if len(group) == 0 || group[len(group)-1] != body {
				groups[label] = append(group, body)
			}
		}
	}

	for _, group := range groups {
		if len(group) <= workflowFanout {
			meet(nil, pairs, group, 1)
			continue
		}

		for _, other := range group[1:] {
			pairs[orderedWorkflow(group[0], other)] = true
		}
	}
}

func (s *workflowSearch) indexConnections(
	b *workflowBody,
	groups map[workflowConnection][]*workflowBody,
) {
	seen := map[workflowConnection]bool{}

	for call, label := range b.operations {
		if len(s.clients[label]) <= 1 {
			continue
		}

		step := workflowStep{ins: call}
		for _, port := range step.ports() {
			operand := (workflowBindings{}).source(port)
			producer, _ := operand.root.(*ssa.Call)

			source := b.operations[producer]
			if source == "" || source == label ||
				len(s.clients[source]) <= workflowFanout &&
					len(s.clients[label]) <= workflowFanout {
				continue
			}

			key := workflowConnection{source, label, port.path, operand.selection, operand.slot}
			if !seen[key] {
				seen[key] = true
				groups[key] = append(groups[key], b)
			}
		}
	}
}
