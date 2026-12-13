package plan

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

type summaryScope string

type summaryItem struct {
	ID int64 `db:"id,key"`
}

type summaryScopedItem struct {
	ID    int64        `db:"id,key"`
	Group summaryScope `db:"group_id,scope"`
}

func TestScalarSummaryCountAndExistsWithoutFrom(t *testing.T) {
	checkScalarSummary[summaryItem](t, "global", tabula.Global())
	checkScalarSummary[summaryScopedItem](t, "scoped", tabula.ByScopeColumn())
	checkScalarSummary[summaryScopedItem](t, "rls", tabula.ByRLS())
}

func checkScalarSummary[T any](t *testing.T, scope string, relation tabula.RelationScope) {
	t.Helper()
	type outRow struct {
		Total *int64 `db:"total"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[summaryScope]{ScopeID: func(s summaryScope) any { return string(s) }})
	tbl := tabula.DefinePlanSource(reg, tabula.TableSpec[T, int64]{Name: "public.items", RelationScope: relation})
	out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_summary"})
	var types []ColumnMapping
	if relation != tabula.Global() {
		types = append(types, ColumnType("group_id", tabula.CatalogType[summaryScope]("pg_catalog", "text", nil)))
	}
	inner := MapTable(tbl, types...).As("i")
	total := ScalarSubquery(SelectValue(CountAll()).From(inner))
	_, err := TryDefineRead(out, "summary", Select(Project(Output(out, "total", Int8()), total)).WithList(ReadListSpec{
		Pages:      RowPages{Unpaged: true},
		ExactCount: true,
		WithExists: true,
	}))
	require.NoError(t, err)
	def := out.Definition()
	const table = `"public"."items"`
	prefix := "summary." + scope + ".list."
	data := def.Statements[prefix+"data"]
	shape := def.StatementShapes[prefix+"data"]
	require.Contains(t, data, table)
	require.Contains(t, shape.Access, tabula.ShapeAccess{Relation: table, Command: "SELECT"})
	if relation == tabula.ByScopeColumn() {
		require.Contains(t, data, `"group_id" OPERATOR(pg_catalog.=) CAST($1 AS "pg_catalog"."text")`)
		require.Equal(t, []tabula.ShapeInput{{Name: "scope", Type: typeID(Text()).Qualified(), Scope: true}}, shape.Inputs)
	} else {
		require.Empty(t, shape.Inputs)
	}
	if relation == tabula.ByRLS() {
		require.Equal(t, []string{table}, shape.ForceRLS)
	} else {
		require.Empty(t, shape.ForceRLS)
	}
	require.Equal(t, `SELECT pg_catalog.count(*) AS "count"`, def.Statements[prefix+"count"])
	require.Equal(t, `SELECT EXISTS (SELECT 1) AS "exists"`, def.Statements[prefix+"exists"])
	for _, key := range []string{prefix + "count", prefix + "exists"} {
		require.Contains(t, def.StatementShapes, key)
		summary := def.StatementShapes[key]
		require.Empty(t, summary.Access)
		require.Empty(t, summary.PhysicalColumns)
		require.Empty(t, summary.AnyColumnSelect)
		require.Empty(t, summary.Inputs)
		require.Empty(t, summary.ForceRLS)
	}
}
