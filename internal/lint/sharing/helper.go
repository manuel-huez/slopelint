package sharing

import (
	"go/ast"
	"go/format"
	"go/types"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/manuel-huez/slopelint/internal/lint/rewrite"
)

const (
	maxTypes      = 4
	maxVariations = 5
)

// A parameter can stand for a value already bound by the caller, a
// constant or a particular function. Never lift evaluation of a variable
// expression, including a field selector, out of its original branch.
type argument struct {
	name, typ string
	actual    []string
	bindings  []binding
}

type helper struct {
	parameters
	search       *Search
	members      []*pattern
	name, result string
	args         []argument
	inputs       int
}

func (h *helper) header() string {
	params := make([]string, len(h.args))
	for i, a := range h.args {
		params[i] = a.name + " " + a.typ
	}

	return "func " + h.name + h.types(-1) + "(" + strings.Join(params, ", ") + ")" + h.result + " "
}

func (h *helper) wrapper(index int) rewrite.Edit {
	args := make([]string, len(h.args))
	for i, a := range h.args {
		args[i] = a.actual[index]
	}

	call := h.name + h.types(index) + "(" + strings.Join(args, ", ") + ")"

	m := h.members[index]
	if m.site.Start.IsValid() {
		return rewrite.Edit{Start: m.site.Start, End: m.site.End, Text: m.prefix + call}
	}

	m.prefix = "{\n\t"
	if m.signature.Results().Len() > 0 {
		m.prefix += "return "
	}

	return rewrite.Edit{Start: m.fn.Body.Pos(), End: m.fn.Body.End(), Text: m.prefix + call + "\n}"}
}

// Prefer the operation shared by all callers over the first caller's
// specific type, as in readCount/readScore or csvReader/jsonReader.
func (h *helper) commonName() string {
	first := h.members[0].fn.Name.Name

	var common string

	for i, r := range first {
		if i != 0 && !unicode.IsUpper(r) && !unicode.IsDigit(r) {
			continue
		}

		if len(first[i:]) > len(common) &&
			!slices.ContainsFunc(h.members[1:], func(m *pattern) bool {
				return !strings.HasSuffix(m.fn.Name.Name, first[i:])
			}) {
			common = first[i:]
		}

		if i > len(common) && !slices.ContainsFunc(h.members[1:], func(m *pattern) bool {
			return !strings.HasPrefix(m.fn.Name.Name, first[:i])
		}) {
			common = first[:i]
		}
	}

	if common == "" {
		common = first
	}

	r, n := utf8.DecodeRuneInString(common)

	return "shared" + string(unicode.ToUpper(r)) + common[n:]
}

func (h *helper) substitute(index int) string {
	first := h.members[0].atoms[index]
	ts := make(column, len(h.members))

	arg := argument{
		actual:   make([]string, len(h.members)),
		bindings: make([]binding, len(h.members)),
	}
	for i, m := range h.members {
		a := m.atoms[index]
		if a.role != first.role || a.typ == nil || a.folded {
			return ""
		}

		ts[i], arg.actual[i], arg.bindings[i] = a.typ, m.body[a.from:a.to], a.binding
	}

	if first.role == typeRole {
		return h.unify(ts)
	}

	for _, prev := range h.args[h.inputs:] {
		if first.role == functionRole && slices.Equal(prev.bindings, arg.bindings) {
			return prev.name
		}
	}

	if !h.introduce(first.role, ts, &arg) {
		return ""
	}

	h.args = append(h.args, arg)

	return arg.name
}

func (h *helper) introduce(role string, ts column, arg *argument) bool {
	switch role {
	case functionRole:
		arg.name = h.fresh("apply")
		arg.typ = h.callback(ts)
	case literalRole, constantRole:
		b, ok := ts[0].Underlying().(*types.Basic)
		if !ok || b.Info()&types.IsUntyped != 0 || !ts.fixed() {
			return false
		}

		arg.name = h.fresh("value")
		arg.typ = h.parameters.name(ts[0])
	default:
		return false
	}

	return arg.typ != ""
}

func (h *helper) body() string {
	first := h.members[0]

	var code strings.Builder

	pos := 0

	for i, a := range first.atoms {
		if !slices.ContainsFunc(
			h.members[1:],
			func(m *pattern) bool { return m.atoms[i].binding != a.binding },
		) {
			continue
		}

		name := h.substitute(i)
		if name == "" {
			return ""
		}

		code.WriteString(first.body[pos:a.from])
		code.WriteString(name)

		pos = a.to
	}

	code.WriteString(first.body[pos:])

	body := code.String()

	if len(first.outputs) > 0 {
		var names []string
		for out := range first.signature.Results().Variables() {
			names = append(names, out.Name())
		}

		body = strings.TrimSuffix(body, "}") + "\nreturn " + strings.Join(names, ", ") + "\n}"
	}

	return body
}

func formatted(s string) string {
	out, err := format.Source([]byte(s))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

func (h *helper) changes(p rewrite.Package) []rewrite.Edit {
	h.pkg = p.TypesPkg

	sigs := make(signatures, len(h.members))
	for i, m := range h.members {
		sigs[i] = m.signature

		h.qualifiers = append(h.qualifiers, qualifier(p.TypesInfo, p.File(m.fn.Pos()), p.TypesPkg))
		for n := range ast.Preorder(m.fn) {
			if id, ok := n.(*ast.Ident); ok {
				h.used[id.Name] = true
			}
		}
	}

	first := h.members[0]
	h.name = h.fresh(h.commonName())
	h.inputs = len(first.inputs)

	for i, input := range first.inputs {
		ts := make(column, len(h.members))

		args := make([]string, len(h.members))
		for j, m := range h.members {
			ts[j] = m.inputs[i].Type()
			args[j] = m.inputs[i].Name()
		}

		h.args = append(h.args, argument{name: input.Name(), typ: h.unify(ts), actual: args})
	}

	h.result = h.returns(sigs)

	body := h.body()
	if body == "" || len(h.vars) > maxTypes || len(h.args) > h.search.ParamLimit ||
		len(h.args)-h.inputs > maxVariations {
		return nil
	}

	h.constraints(p.TypesInfo)

	code := formatted(h.header() + body)
	if code == "" {
		return nil
	}

	edits := make([]rewrite.Edit, 0, len(h.members)+1)
	for i := range h.members {
		edits = append(edits, h.wrapper(i))
	}

	end := rewrite.End(p.File(first.fn.Pos()))

	return append(edits, rewrite.Edit{Start: end, End: end, Text: "\n\n" + code})
}
