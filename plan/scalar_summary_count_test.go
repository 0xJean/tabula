package plan

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

func TestScalarSummaryExactCountWithoutFrom(t *testing.T) {
	type item struct {
		ID   int64  `db:"id,key"`
		Code string `db:"code"`
	}
	type outRow struct {
		Total *int64 `db:"total"`
	}
	for _, exact := range []bool{false, true} {
		reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
		tbl := tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{Name: "public.items", RelationScope: tabula.Global()})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_summary"})
		inner := MapTable(tbl).As("i")
		total := ScalarSubquery(SelectValue(CountAll()).From(inner))
		query := Select(Project(Output(out, "total", Int8()), total)).WithList(ReadListSpec{
			Pages:      RowPages{Unpaged: true},
			ExactCount: exact,
		})
		_, err := TryDefineRead(out, "summary", query)
		require.NoError(t, err, "ExactCount=%v", exact)
		statements := out.Definition().Statements
		require.Contains(t, statements["summary.global.list.data"], `"public"."items"`)
		count, ok := statements["summary.global.list.count"]
		require.Equal(t, exact, ok)
		if exact {
			require.NotContains(t, count, `"public"."items"`)
			require.Empty(t, out.Definition().StatementShapes["summary.global.list.count"].Access)
		}
	}
}

func TestScalarSummaryCountAndExistsWithoutFromScoped(t *testing.T) {
	type scopeID string
	type item struct {
		ID    int64   `db:"id,key"`
		Group scopeID `db:"group_id,scope"`
		Code  string  `db:"code"`
	}
	type outRow struct {
		Total *int64 `db:"total"`
	}
	for _, relation := range []tabula.RelationScope{tabula.ByScopeColumn(), tabula.ByRLS()} {
		reg := tabula.NewRegistry(tabula.RegistryConfig[scopeID]{ScopeID: func(s scopeID) any { return string(s) }})
		tbl := tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{Name: "public.items", RelationScope: relation})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_summary"})
		inner := MapTable(tbl, ColumnType("group_id", tabula.CatalogType[scopeID]("pg_catalog", "text", nil))).As("i")
		total := ScalarSubquery(SelectValue(CountAll()).From(inner))
		query := Select(Project(Output(out, "total", Int8()), total)).WithList(ReadListSpec{
			Pages:      RowPages{Unpaged: true},
			ExactCount: true,
			WithExists: true,
		})
		_, err := TryDefineRead(out, "summary", query)
		require.NoError(t, err)
		def := out.Definition()
		seen := map[string]int{}
		for key, sql := range def.Statements {
			shape := def.StatementShapes[key]
			switch {
			case strings.HasSuffix(key, ".list.data"):
				seen["data"]++
				require.Contains(t, sql, `"public"."items"`)
				require.NotEmpty(t, shape.Access)
				if relation == tabula.ByScopeColumn() {
					require.Contains(t, sql, "$1")
				}
			case strings.HasSuffix(key, ".list.count"), strings.HasSuffix(key, ".list.exists"):
				seen[key[strings.LastIndex(key, ".")+1:]]++
				require.NotContains(t, sql, `"public"."items"`)
				require.NotContains(t, sql, "$1")
				require.Empty(t, shape.Access)
				require.Empty(t, shape.ForceRLS)
				require.Empty(t, shape.Inputs)
			}
		}
		require.Equal(t, map[string]int{"data": 1, "count": 1, "exists": 1}, seen)
	}
}
