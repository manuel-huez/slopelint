package smells

import (
	"fmt"
	"go/ast"
	"go/types"

	"github.com/manuel-huez/slopelint/internal/lint/astutil"
)

// apiCheck reports overbuilt function signatures: predicate names without
// bool results, (value, ok, error) results, and unused
// private parameters.
type apiCheck struct {
	ruleEnv
}

func (l apiCheck) checkPredicateSignatures() {
	for _, file := range l.pkg.Files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !IsPredicateName(fn.Name.Name) {
				continue
			}

			obj, ok := funcDeclObject(l.pkg.TypesInfo, fn)
			if !ok {
				continue
			}

			sig, ok := obj.Type().(*types.Signature)
			if !ok || isPredicateSignature(sig) {
				continue
			}

			l.report(
				fn.Name.Pos(),
				"predicate_signature",
				fmt.Sprintf(
					`predicate-like function %q should return bool or (bool, error)`,
					fn.Name.Name,
				),
			)
		}
	}
}

func isPredicateSignature(sig *types.Signature) bool {
	results := sig.Results()
	if results == nil || results.Len() == 0 || results.Len() > 2 {
		return false
	}

	if !isBoolType(results.At(0).Type()) {
		return false
	}

	return results.Len() == 1 || isErrorType(results.At(1).Type())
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
