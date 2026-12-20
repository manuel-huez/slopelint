package design

import (
	"go/types"
	"maps"
	"slices"

	"github.com/manuel-huez/slopelint/internal/lint/deadcode"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/ssa"
)

type invocation struct {
	contract types.Type
	method   *types.Func
	sites    []observe.Span
}

func (d *index) invoke(owner *function, call ssa.CallInstruction) {
	c := call.Common()

	contract, ok := types.Unalias(c.Value.Type()).(*types.Named)
	if !ok || !call.Pos().IsValid() {
		return
	}

	key := contract.String() + "." + c.Method.Name()

	item := d.calls[key]
	if item == nil {
		item = &invocation{contract: contract, method: c.Method}
		d.calls[key] = item
	}

	at := call.Pos()
	site := observe.Lines(nil).Add(owner.pkg.FSet, owner.name(), at, at+1)
	item.sites = append(item.sites, site)
}

func (owner *function) name() string {
	if owner.fn.Recv != nil {
		return owner.key
	}

	return owner.fn.Name.Name
}

// An invocation, the complete interface and the method signature must
// agree. Unrelated methods with the same spelling are not a family.
func (d *index) families(routes map[*function][]observe.StateRoute) []observe.StateFamily {
	names := make(map[string]int)

	for owner := range routes {
		if owner.fn.Recv != nil {
			names[owner.fn.Name.Name]++
		}
	}

	var out []observe.StateFamily

	for _, key := range slices.Sorted(maps.Keys(d.calls)) {
		call := d.calls[key]
		if names[call.method.Name()] <= 1 {
			continue
		}

		group := call.describe(key, d.functions, routes)
		if group.Consumers > 1 {
			out = append(out, group)
		}
	}

	return out
}

func (call *invocation) describe(
	key string,
	functions []*function,
	routes map[*function][]observe.StateRoute,
) observe.StateFamily {
	family := observe.StateFamily{Method: key, Invocations: call.sites}

	var fallbacks []observe.Span

	for _, owner := range functions {
		if owner.fn.Recv == nil || owner.fn.Name.Name != call.method.Name() {
			continue
		}

		method := owner.routine.Function.Object().(*types.Func)
		if !deadcode.Implements(method, call.method, call.contract) {
			continue
		}

		family.Implementations = append(
			family.Implementations,
			spanOf(owner.pkg, owner.fn, owner.key),
		)
		if len(routes[owner]) == 0 {
			continue
		}

		family.Consumers++

		for _, route := range routes[owner] {
			if route.Switch {
				family.Switches++
			}

			if route.Fallback != nil {
				fallbacks = append(fallbacks, *route.Fallback)
			}
		}
	}

	family.ScopeLines = countLines(family.Implementations)
	family.FallbackLines = countLines(fallbacks)

	return family
}
