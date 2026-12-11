package plan

import (
	"strings"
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
	checkScalarSummary[summaryItem](t, tabula.Global())
	checkScalarSummary[summaryScopedItem](t, tabula.ByScopeColumn())
	checkScalarSummary[summaryScopedItem](t, tabula.ByRLS())
}

func checkScalarSummary[T any](t *testing.T, relation tabula.RelationScope) {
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
	seen := 0
	for key, sql := range def.Statements {
		if strings.HasSuffix(key, ".list.data") {
			require.Contains(t, sql, `"public"."items"`)
			require.NotEmpty(t, def.StatementShapes[key].Access)
			continue
		}
		if strings.HasSuffix(key, ".list.count") || strings.HasSuffix(key, ".list.exists") {
			seen++
			require.NotContains(t, sql, `"public"."items"`)
			require.Empty(t, def.StatementShapes[key].Access)
			require.Empty(t, def.StatementShapes[key].Inputs)
		}
	}
	require.Equal(t, 2, seen)
}
