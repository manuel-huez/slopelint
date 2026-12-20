package model

import (
	"go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Example is an input to the function, independent of whether a caller
// supplies it. Argument and result order include the receiver, if any.
type Example struct {
	IntBits   int      `json:"intBits"`
	Arguments []string `json:"arguments"`
	Before    []string `json:"before"`
	After     []string `json:"after"`
}

func (m *comparison) example(assumptions []z.Lit, diff differences) *Example {
	p := m.program

	fn := p.query.Function
	if !p.query.Examples || len(fn.FreeVars) != 0 || len(m.original.results) == 0 ||
		p.opaque == p.T {
		return nil
	}

	for i := range m.original.results {
		if p.width(fn.Signature.Results().At(i).Type()) == 0 && m.original.results[i].text == nil {
			return nil
		}
	}

	if read := diff.concrete(p.opaque); read != nil {
		if example := m.describe(read); example != nil {
			return example
		}
	}

	if m.solve(assumptions, p.opaque.Not()) != 1 {
		return nil
	}

	return m.describe(m.assignment())
}

func (m *comparison) describe(read func(z.Lit) bool) *Example {
	if read == nil {
		return nil
	}

	fn := m.program.query.Function

	e := &Example{IntBits: m.program.intBits}
	for _, param := range fn.Params {
		s, ok := m.input(param, read)
		if !ok {
			return nil
		}

		e.Arguments = append(e.Arguments, s)
	}

	for i, x := range m.original.results {
		t := fn.Signature.Results().At(i).Type()
		before, bok := m.argument(x, t, read)

		after, aok := m.argument(m.changed.results[i], t, read)
		if !bok || !aok {
			return nil
		}

		e.Before = append(e.Before, before)
		e.After = append(e.After, after)
	}

	if slices.Equal(e.Before, e.After) {
		return nil
	}

	return e
}

// A by-value struct needs only its projected fields. All omitted fields
// can take their zero value on this path, since no other reads occurred.
func (m *comparison) input(param *ssa.Parameter, read func(z.Lit) bool) (string, bool) {
	t := param.Type()

	record, ok := t.Underlying().(*types.Struct)
	if !ok {
		return m.argument(m.program.symbols[param], t, read)
	}

	var fields []string
	for _, projection := range m.program.fields {
		if projection.arg != param {
			continue
		}

		field := record.Field(projection.field)

		x, known := m.argument(projection.value, field.Type(), read)
		if !known {
			return "", false
		}

		fields = append(fields, field.Name()+": "+x)
	}

	return types.TypeString(t, (*types.Package).Name) + "{" + strings.Join(fields, ", ") + "}", true
}

func (m *comparison) assignment() func(z.Lit) bool {
	p := m.program
	// The solver only sees gates that can affect the decision. Recompute
	// every argument and result from this one consistent input assignment.
	values := make([]bool, p.Len())
	for _, i := range p.InPos(nil) {
		if i <= int(m.solver.MaxVar()) {
			values[i] = m.solver.Value(p.At(i))
		}
	}

	p.Eval(values)

	read := func(l z.Lit) bool { return values[l.Var()] == l.IsPos() }
	if read(p.opaque) || !read(m.difference) {
		return nil
	}

	return read
}

func (m *comparison) argument(v value, t types.Type, read func(z.Lit) bool) (string, bool) {
	if m.program.width(t) > 0 {
		return v.data.format(read, t), true
	}

	if nilable(t) && v.data.read(read) == 0 {
		return "nil", true
	}

	if v.text != nil {
		return m.quoted(v, read)
	}

	// These values are used only for nil checks. A read of their
	// contents, dynamic lengths or identities would be an opaque event.
	switch typ := t.Underlying().(type) {
	case *types.Pointer:
		return "new(" + types.TypeString(typ.Elem(), (*types.Package).Name) + ")", true
	case *types.Map, *types.Chan:
		return "make(" + types.TypeString(t, (*types.Package).Name) + ")", true
	case *types.Slice:
		n := v.size.read(read)
		if n <= maxExampleSize {
			name := types.TypeString(t, (*types.Package).Name)
			return "make(" + name + ", " + strconv.FormatUint(n, 10) + ")", true
		}
	}

	return "", false
}
