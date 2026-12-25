package astutil

import (
	"go/ast"
	"go/types"
)

// LiteralField returns the field of record that the literal element at index
// sets, and its value. The field is nil when the key names a field promoted
// from an embedded struct, so a literal can hold more elements than record
// has fields.
func LiteralField(record *types.Struct, index int, element ast.Expr) (*types.Var, ast.Expr) {
	pair, keyed := element.(*ast.KeyValueExpr)
	if !keyed {
		return record.Field(index), element
	}

	key, _ := pair.Key.(*ast.Ident)
	for field := range record.Fields() {
		if key != nil && field.Name() == key.Name {
			return field, pair.Value
		}
	}

	return nil, pair.Value
}
