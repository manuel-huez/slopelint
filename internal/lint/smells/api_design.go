package smells

import (
	"fmt"
	"go/ast"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
	"github.com/manuel-huez/slopelint/internal/lint/outline"
)

const (
	optionsOverkillMaxUses = 2
)

// apiCheck reports overbuilt function signatures: (value, ok, error) results
// and unused private parameters.
type apiCheck struct {
	ruleEnv
}

const (
	optionalResultTripleResultCount = 3
	optionalResultTripleValueIndex  = 0
	optionalResultTripleOKIndex     = 1
	optionalResultTripleErrorIndex  = 2
)

func (l apiCheck) checkOptionalResultTriples() {
	for _, fn := range l.pkg.ProductionFuncs {
		obj, ok := privateFuncObject(l.pkg.TypesInfo, fn)
		if !ok {
			continue
		}

		sig, ok := obj.Type().(*types.Signature)
		if !ok || !signatureReturnsValueOKError(sig) {
			continue
		}

		l.report(
			fn.Name.Pos(),
			"optional_result_triple",
			fmt.Sprintf(
				`private function %q returns (value, ok, error)`,
				fn.Name.Name,
			),
		)
	}
}

func signatureReturnsValueOKError(sig *types.Signature) bool {
	results := sig.Results()
	if results == nil || results.Len() != optionalResultTripleResultCount {
		return false
	}

	return !isBoolType(results.At(optionalResultTripleValueIndex).Type()) &&
		isBoolType(results.At(optionalResultTripleOKIndex).Type()) &&
		isErrorType(results.At(optionalResultTripleErrorIndex).Type())
}

func (l apiCheck) checkUnusedPrivateParams() {
	fixed := signatureFixed(l.pkg)

	for _, fn := range l.pkg.ProductionFuncs {
		obj, ok := funcDeclObject(l.pkg.TypesInfo, fn)
		if fn.Body == nil || ast.IsExported(fn.Name.Name) || !ok || fixed(obj) {
			continue
		}

		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				if name.Name == "_" {
					continue
				}

				obj := l.pkg.TypesInfo.ObjectOf(name)
				if obj == nil || astutil.UsesObject(fn.Body, obj, l.pkg.TypesInfo) {
					continue
				}

				l.report(
					name.Pos(),
					"unused_private_param",
					fmt.Sprintf(
						`private function %q does not use parameter %q`,
						fn.Name.Name,
						name.Name,
					),
				)
			}
		}
	}
}

// optionsOverkillCheck reports private constructors that take functional
// options but have at most two production uses.
type optionsOverkillCheck struct {
	ruleEnv
}

func (l optionsOverkillCheck) check() {
	useCounts := l.productionPackageFuncUseCounts()

	for _, fn := range l.pkg.ProductionFuncs {
		obj, ok := privateFuncWithFunctionalOptions(l.pkg.TypesInfo, fn, useCounts)
		if !ok {
			continue
		}

		l.report(
			fn.Name.Pos(),
			"api_overkill",
			fmt.Sprintf(
				`private API %q uses functional options for %d production uses`,
				fn.Name.Name,
				useCounts[FuncObjectKey(obj)],
			),
		)
	}
}

func privateFuncWithFunctionalOptions(
	info *types.Info,
	fn *ast.FuncDecl,
	useCounts map[string]int,
) (*types.Func, bool) {
	if fn.Recv != nil || fn.Doc != nil || !privateConstructorName(fn.Name.Name) {
		return nil, false
	}

	obj, ok := privateFuncObject(info, fn)
	if !ok {
		return nil, false
	}

	count := useCounts[FuncObjectKey(obj)]
	if count == 0 || count > optionsOverkillMaxUses {
		return nil, false
	}

	if !funcHasFunctionalOptionParam(info, fn.Type.Params) {
		return nil, false
	}

	return obj, true
}

func privateConstructorName(name string) bool {
	words := outline.Words(name)
	if len(words) == 0 {
		return false
	}

	return words[0] == "new" || words[0] == "build"
}

func funcHasFunctionalOptionParam(info *types.Info, fields *ast.FieldList) bool {
	for _, field := range fields.List {
		ellipsis, ok := field.Type.(*ast.Ellipsis)
		if !ok {
			continue
		}

		if typeIsFunctionSignature(info.TypeOf(ellipsis.Elt)) {
			return true
		}
	}

	return false
}

func typeIsFunctionSignature(typ types.Type) bool {
	if typ == nil {
		return false
	}

	if _, ok := types.Unalias(typ).Underlying().(*types.Signature); ok {
		return true
	}

	return false
}
