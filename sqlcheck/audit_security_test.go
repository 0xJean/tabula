package sqlcheck_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

func TestAuditItem4_RestrictedColumnsTrailingDotReturning(t *testing.T) {
	defs := []tabula.Definition{
		{
			Name: "public.items",
			Statements: map[string]string{
				"update_trailing_dot": `UPDATE public.items SET amount = 1. RETURNING secret_hash`,
				"delete_trailing_dot": `DELETE FROM public.items WHERE amount = 0. RETURNING secret_hash`,
			},
		},
	}
	rules := []sqlcheck.RestrictedColumnRule{
		{Relation: "public.items", Column: "secret_hash"},
	}
	violations := sqlcheck.CheckRestrictedSelectColumns(defs, rules)
	require.Len(t, violations, 2)
}
