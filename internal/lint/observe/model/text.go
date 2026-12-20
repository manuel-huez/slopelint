package model

import (
	"go/constant"
	"go/token"
	"strconv"
	"strings"

	"github.com/go-air/gini/z"
	"golang.org/x/tools/go/ssa"
)

// Only equality with literal text needs modeling. A distinct class per
// literal, plus "other", covers every string without bounding its length.
// Class equality cannot establish equal backing storage. Preserve the
// original identity tag for effects and returns.
type literals map[string]uint64

func (p *program) stringValue(v value, k *ssa.Const) value {
	if k == nil {
		v.text = p.variable(shortBits)
		return v
	}

	// Equal constant results in two bodies may use different SSA nodes.
	// Only closed comparisons can share the value without exposing storage.
	text := constant.StringVal(k.Value)
	if prior, ok := p.constants[text]; ok {
		return prior
	}

	v.text = p.class(text)
	if p.constants != nil {
		p.constants[text] = v
	}

	return v
}

func (p *program) class(text string) word {
	if p.texts == nil {
		p.texts = make(literals)
	}

	id, ok := p.texts[text]
	if !ok {
		id = uint64(len(p.texts)) + 1
		if id >= 1<<shortBits {
			p.invalid = true
		}

		p.texts[text] = id
	}

	return p.literal(id, shortBits)
}

func (p *program) matchesText(v value, text string) z.Lit {
	match := p.different(v.size, p.literal(uint64(len(text)), p.intBits)).Not()
	if text == "" {
		return match
	}

	return p.And(match, p.different(v.text, p.class(text)).Not())
}

func (f *frame) textComparison(x *ssa.BinOp, a, b value) word {
	k, ok := x.Y.(*ssa.Const)
	if !ok {
		k, ok = x.X.(*ssa.Const)
		a = b
	}

	if !ok || k.Value == nil || k.Value.Kind() != constant.String || a.text == nil {
		return nil
	}

	equal := f.program.matchesText(a, constant.StringVal(k.Value))
	if x.Op == token.NEQ {
		equal = equal.Not()
	}

	return word{equal}
}

const maxExampleSize = 64

// Realize the chosen class as actual bytes. If no unlisted example
// can be supplied, withhold the witness.
func (m *comparison) quoted(v value, read func(z.Lit) bool) (string, bool) {
	n := v.size.read(read)
	if n > maxExampleSize {
		return "", false
	}

	if n == 0 {
		return `""`, true
	}

	code := v.text.read(read)
	for text, id := range m.program.texts {
		if id == code && uint64(len(text)) == n {
			return strconv.Quote(text), true
		}
	}

	for _, part := range []string{"x", "a", "0", " "} {
		s := strings.Repeat(part, int(n))
		if m.program.texts[s] == 0 {
			return strconv.Quote(s), true
		}
	}

	return "", false
}
