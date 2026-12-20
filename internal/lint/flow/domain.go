package flow

import (
	"bytes"
	"fmt"
	"go/constant"
	"go/format"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

type triState uint8

const (
	triUnknown triState = iota
	triFalse
	triTrue
)

func triWhy(value bool, why evidence) (triState, *evidence) {
	if value {
		return triTrue, &why
	}

	return triFalse, &why
}

type ScalarKind uint8

const (
	ScalarInvalid ScalarKind = iota
	ScalarNil
	ScalarBool
	ScalarString
	ScalarInt
)

type Scalar struct {
	Kind ScalarKind
	Text string
}

func (s Scalar) key() string {
	return fmt.Sprintf("%d:%s", s.Kind, s.Text)
}

func (s Scalar) String() string {
	switch s.Kind {
	case ScalarInvalid:
		return "<unknown>"
	case ScalarNil:
		return nilText
	case ScalarBool:
		return s.Text
	case ScalarString:
		return fmt.Sprintf("%q", s.Text)
	case ScalarInt:
		return s.Text
	default:
		return "<unknown>"
	}
}

type evidence struct {
	pos     token.Pos
	text    string
	callers string
}

type exactFact struct {
	value Scalar
	why   evidence
}

type fact struct {
	exact *exactFact
	not   map[Scalar]evidence
	// The original argument is immutable, even when the variable holding
	// it can be reassigned. A write drops this link just like an exact fact.
	input *term
}

// Diagnostics use the first piece of evidence for the same fact.
func (f fact) same(other fact) bool {
	if f.exact != other.exact &&
		(f.exact == nil || other.exact == nil || f.exact.value != other.exact.value) {
		return false
	}

	return f.input == other.input &&
		maps.EqualFunc(f.not, other.not, func(evidence, evidence) bool { return true })
}

func (f fact) empty() bool {
	return f.input == nil && f.exact == nil && len(f.not) == 0
}

type state struct {
	facts    map[string]fact
	aliases  map[string]map[string]struct{}
	bindings map[string]resultBinding
	order    assumptions
}

func newState() state {
	return state{
		facts:    make(map[string]fact),
		aliases:  make(map[string]map[string]struct{}),
		bindings: make(map[string]resultBinding),
	}
}

// Facts and result bindings are immutable once stored. Each branch owns
// its maps and the mutable alias edges. Even a join with no common bindings
// must allow a later assignment to establish a new one.
func (s state) clone() state {
	out := state{
		facts:    make(map[string]fact, len(s.facts)),
		aliases:  make(map[string]map[string]struct{}, len(s.aliases)),
		bindings: make(map[string]resultBinding, len(s.bindings)),
		order:    s.order,
	}
	maps.Copy(out.facts, s.facts)
	maps.Copy(out.bindings, s.bindings)

	for key, peers := range s.aliases {
		out.aliases[key] = maps.Clone(peers)
	}

	return out
}

// Compare the typed values directly. A delimiter in a string literal
// must never make that value equal to several different alternatives.
func (s state) same(other state) bool {
	return maps.EqualFunc(s.facts, other.facts, fact.same) &&
		maps.EqualFunc(s.aliases, other.aliases, maps.Equal) &&
		maps.EqualFunc(s.bindings, other.bindings, resultBinding.same) &&
		slices.EqualFunc(
			s.order,
			other.order,
			func(a, b assumption) bool { return a.comparison == b.comparison },
		)
}

type symbol struct {
	key  string
	root string
	name string
	typ  types.Type
	// nilLen marks len(x) where x is a slice, map or channel, so len(x) != 0
	// proves x != nil.
	nilLen bool
}

func symbolForObject(obj types.Object) symbol {
	pkgPath := ""
	if obj.Pkg() != nil {
		pkgPath = obj.Pkg().Path()
	}

	root := fmt.Sprintf("%s:%s:%d", pkgPath, obj.Name(), obj.Pos())

	return symbol{
		key:  root,
		root: root,
		name: obj.Name(),
		typ:  obj.Type(),
	}
}

func (s symbol) child(field string, typ types.Type) symbol {
	return symbol{
		key:  s.key + "|" + field,
		root: s.root,
		name: s.name + "." + field,
		typ:  typ,
	}
}

func isSameOrChild(key, prefix string) bool {
	return key == prefix || strings.HasPrefix(key, prefix+"|")
}

func renderNode(fset *token.FileSet, node any) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "<expr>"
	}

	return buf.String()
}

func scalarFromConstantValue(v constant.Value) (Scalar, bool) {
	switch v.Kind() {
	case constant.Unknown:
		return Scalar{}, false
	case constant.Bool:
		if constant.BoolVal(v) {
			return Scalar{Kind: ScalarBool, Text: boolTrueText}, true
		}

		return Scalar{Kind: ScalarBool, Text: boolFalseText}, true
	case constant.String:
		return Scalar{Kind: ScalarString, Text: constant.StringVal(v)}, true
	case constant.Int:
		return Scalar{Kind: ScalarInt, Text: v.ExactString()}, true
	case constant.Float, constant.Complex:
		return Scalar{Kind: ScalarInvalid}, false
	default:
		return Scalar{}, false
	}
}

func zeroScalarOfType(t types.Type) (Scalar, bool) {
	t = types.Unalias(t)
	switch tt := t.(type) {
	case *types.Basic:
		info := tt.Info()
		switch {
		case info&types.IsBoolean != 0:
			return Scalar{Kind: ScalarBool, Text: boolFalseText}, true
		case info&types.IsString != 0:
			return Scalar{Kind: ScalarString, Text: ""}, true
		case info&types.IsInteger != 0:
			return Scalar{Kind: ScalarInt, Text: "0"}, true
		default:
			return Scalar{}, false
		}
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature:
		return Scalar{Kind: ScalarNil, Text: nilText}, true
	case *types.Interface:
		return Scalar{Kind: ScalarNil, Text: nilText}, true
	case *types.Named:
		return zeroScalarOfType(tt.Underlying())
	default:
		return Scalar{}, false
	}
}

func isBoolType(t types.Type) bool {
	t = types.Unalias(t)
	if named, ok := t.(*types.Named); ok {
		t = named.Underlying()
	}

	basic, ok := t.(*types.Basic)

	return ok && basic.Info()&types.IsBoolean != 0
}

func isPointerLike(t types.Type) bool {
	t = types.Unalias(t)
	switch tt := t.(type) {
	case *types.Named:
		return isPointerLike(tt.Underlying())
	case *types.Pointer, *types.Map, *types.Slice, *types.Interface, *types.Signature, *types.Chan:
		return true
	default:
		return false
	}
}
