package sqlcheck_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

func TestAuditItem9_ArrayElementTypeMismatchUnit(t *testing.T) {
	def := tabula.Definition{
		Name: "public.items",
		Columns: []tabula.DefinedColumn{
			{Name: "nums", GoType: "[]int64", Nullable: true},
			{Name: "tags", GoType: "[]string", Nullable: true},
		},
	}
	families := sqlcheck.DefaultTypeFamilies()

	mismatch := map[string]sqlcheck.ColumnInfo{
		"nums": {DataType: "text[]", Nullable: true},
		"tags": {DataType: "bigint[]", Nullable: true},
	}
	failures := sqlcheck.CheckSchemaColumns(def, mismatch, families)
	require.Len(t, failures, 2)

	matched := map[string]sqlcheck.ColumnInfo{
		"nums": {DataType: "bigint[]", Nullable: true},
		"tags": {DataType: "text[]", Nullable: true},
	}
	require.Empty(t, sqlcheck.CheckSchemaColumns(def, matched, families))

	legacyCustom := sqlcheck.DefaultTypeFamilies()
	legacyCustom["custom.Tags"] = []string{"ARRAY"}
	customDef := tabula.Definition{
		Name:    "public.items",
		Columns: []tabula.DefinedColumn{{Name: "tags", GoType: "custom.Tags", Nullable: true}},
	}
	require.Empty(t, sqlcheck.CheckSchemaColumns(customDef, matched, legacyCustom))
}

func TestAuditItem13_SnapshotBlankLinesRoundTrip(t *testing.T) {
	defs := []tabula.Definition{
		{
			Name: "public.items",
			Statements: map[string]string{
				"with_blank_lines": "SELECT id,\n\n  code\n\nFROM public.items\nWHERE note <> 'a\n\nb'",
				"simple":           "SELECT id FROM public.items",
			},
		},
		{
			Name: "public.notes",
			Statements: map[string]string{
				"get": "SELECT id\n\nFROM public.notes\nWHERE id = $1",
			},
		},
	}
	snap := sqlcheck.RenderAllSnapshot(defs, nil, "round-trip blank lines")
	parsed, err := sqlcheck.ParseSnapshot(snap)
	require.NoError(t, err, "rendered snapshot:\n%s", snap)
	require.Len(t, parsed, 2)
	require.Equal(t, defs[0].Statements["with_blank_lines"], parsed[0].Statements["with_blank_lines"])
	require.Equal(t, defs[0].Statements["simple"], parsed[0].Statements["simple"])
	require.Equal(t, defs[1].Statements["get"], parsed[1].Statements["get"])
}
