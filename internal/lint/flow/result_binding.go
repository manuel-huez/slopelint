package flow

import (
	"go/ast"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type boundContract struct {
	sym    symbol
	value  Scalar
	wantEq bool
	why    evidence
}

// A binding is immutable after normalization. Cloned states share its slices.
type resultBinding struct {
	roots      []string
	whenTrue   []boundContract
	whenFalse  []boundContract
	whenNil    []boundContract
	whenNonNil []boundContract
}

func bindingHash(b resultBinding) string {
	var sb strings.Builder

	for _, root := range b.roots {
		sb.WriteString(root)
		sb.WriteByte(',')
	}

	sb.WriteByte('|')
	appendBoundContractsHash(&sb, b.whenTrue)
	sb.WriteByte('|')
	appendBoundContractsHash(&sb, b.whenFalse)
	sb.WriteByte('|')
	appendBoundContractsHash(&sb, b.whenNil)
	sb.WriteByte('|')
	appendBoundContractsHash(&sb, b.whenNonNil)

	return sb.String()
}

func appendBoundContractsHash(sb *strings.Builder, contracts []boundContract) {
	for _, contract := range contracts {
		sb.WriteString(contract.sym.key)
		sb.WriteByte(':')
		sb.WriteString(contract.value.key())
		sb.WriteByte(':')
		sb.WriteString(strconv.FormatBool(contract.wantEq))
		sb.WriteByte(':')
		sb.WriteString(contract.why.text)
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(int(contract.why.pos)))
		sb.WriteByte(';')
	}
}

func (b resultBinding) contractsForScalar(value Scalar, wantEq bool) []boundContract {
	switch value.Kind {
	case ScalarBool:
		if (value.Text == boolTrueText) == wantEq {
			return b.whenTrue
		}

		return b.whenFalse
	case ScalarNil:
		if wantEq {
			return b.whenNil
		}

		return b.whenNonNil
	case ScalarInvalid, ScalarInt, ScalarString:
		// Only boolean results and nilness have conditional contracts.
	}

	return nil
}

func (b boundContract) apply(st state) (state, bool) {
	if b.wantEq {
		return setExact(st, b.sym, b.value, b.why)
	}

	return addNot(st, b.sym, b.value, b.why)
}

// A result established at assignment carries the same guarantees as
// one established by a later branch.
func (b boundContract) refine(st state) (state, bool) {
	next, ok := b.apply(st)
	if !ok {
		return state{}, false
	}

	binding := st.bindings[b.sym.key]
	for _, implied := range binding.contractsForScalar(b.value, b.wantEq) {
		next, ok = implied.apply(next)
		if !ok {
			return state{}, false
		}
	}

	return next, true
}

func bindingAffectedByPrefix(binding resultBinding, prefix string) bool {
	for _, root := range binding.roots {
		if isSameOrChild(root, prefix) || isSameOrChild(prefix, root) {
			return true
		}
	}

	return false
}

func removeBindingsForPrefix(st *state, prefix string) {
	for key, binding := range st.bindings {
		if isSameOrChild(key, prefix) || bindingAffectedByPrefix(binding, prefix) {
			delete(st.bindings, key)
		}
	}
}

func normalizeResultBinding(binding resultBinding) resultBinding {
	slices.Sort(binding.roots)
	binding.roots = slices.Compact(binding.roots)
	binding.whenTrue = normalizeBoundContracts(binding.whenTrue)
	binding.whenFalse = normalizeBoundContracts(binding.whenFalse)
	binding.whenNil = normalizeBoundContracts(binding.whenNil)
	binding.whenNonNil = normalizeBoundContracts(binding.whenNonNil)

	return binding
}

func normalizeBoundContracts(contracts []boundContract) []boundContract {
	if len(contracts) == 0 {
		return nil
	}

	sort.Slice(contracts, func(i, j int) bool {
		return boundContractKey(contracts[i]) < boundContractKey(contracts[j])
	})

	out := contracts[:0]

	var prev string

	for _, contract := range contracts {
		key := boundContractKey(contract)
		if len(out) != 0 && key == prev {
			continue
		}

		out = append(out, contract)
		prev = key
	}

	return out
}

func boundContractKey(contract boundContract) string {
	return contract.sym.key + "|" + contract.value.key() + "|" +
		strconv.FormatBool(contract.wantEq) + "|" + contract.why.text + "|" +
		strconv.Itoa(int(contract.why.pos))
}

func (c *callFacts) bindingForCall(
	call *ast.CallExpr,
	resultIndex int,
) (resultBinding, bool) {
	result, ok := c.forCall(call).Results[resultIndex]
	if !ok || resultSummaryEmpty(result) {
		return resultBinding{}, false
	}

	// A sibling call may change fields or lengths. Independent local
	// values survive if bindContract ruled out writes to their roots.
	clean := inputsHaveNoEffects(c.q, call)
	binding := resultBinding{}
	add := func(dst *[]boundContract, contracts []GuardContract) {
		for _, contract := range contracts {
			bound, ok := c.q.bindContract(call, contract)
			if !ok || !clean && bound.sym.key != bound.sym.root {
				continue
			}

			binding.roots = append(binding.roots, bound.sym.root)
			*dst = append(*dst, bound)
		}
	}
	add(&binding.whenTrue, result.WhenTrue)
	add(&binding.whenFalse, result.WhenFalse)
	add(&binding.whenNil, result.WhenNil)
	add(&binding.whenNonNil, result.WhenNonNil)

	return normalizeResultBinding(binding), len(binding.roots) > 0
}

// If a particular return value requires an input fact that the caller
// rules out, the opposite result is certain on every normal return.
// Only reason from the value itself, never the contents of a pointer,
// a map or a channel that the callee might have changed.
func (b resultBinding) inferResult(st state, dst symbol, callName string) state {
	value := nilScalar
	if isBoolType(dst.typ) {
		value = Scalar{Kind: ScalarBool, Text: boolTrueText}
	}

	for _, equal := range []bool{true, false} {
		for _, required := range b.contractsForScalar(value, equal) {
			if required.sym.key != required.sym.root {
				continue
			}

			known, _ := truthSymbolScalar(st, required.sym, required.value, required.wantEq)
			if known != triFalse {
				continue
			}

			why := evidence{
				pos: required.why.pos,
				text: callName + " gives " + equalityText(dst, value, !equal) +
					" when " + equalityText(required.sym, required.value, !required.wantEq),
			}

			result := boundContract{sym: dst, value: value, wantEq: !equal, why: why}
			if next, ok := result.refine(st); ok {
				return next
			}
		}
	}

	return st
}

func equalityText(sym symbol, value Scalar, equal bool) string {
	if !equal {
		return relationText(sym, "!=", value)
	}

	return relationText(sym, "==", value)
}
