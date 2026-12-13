package plan

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

type summaryScope string

type summaryItem struct {
	ID int64 `db:"id,key"`
}

type summaryScopedItem struct {
	ID    int64        `db:"id,key"`
	Group summaryScope `db:"group_id,scope"`
}

var relationFreeSummaries = []string{
	`SELECT pg_catalog.count(*) AS "count"`,
	`SELECT EXISTS (SELECT 1) AS "exists"`,
	`SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*)) AS "groups"`,
}

func TestRelationFreeSummaryBindsWithData(t *testing.T) {
	const table = `"public"."items"`
	for _, form := range []string{"plain", "aggregate"} {
		aggregate := form == "aggregate"
		for scope, def := range map[string]tabula.Definition{
			"global": summaryRead[summaryItem](t, "public.items", tabula.Global(), aggregate),
			"scoped": summaryRead[summaryScopedItem](t, "public.items", tabula.ByScopeColumn(), aggregate),
			"rls":    summaryRead[summaryScopedItem](t, "public.items", tabula.ByRLS(), aggregate),
		} {
			t.Run(form+"/"+scope, func(t *testing.T) {
				prefix := "summary." + scope + ".list."
				data := def.StatementShapes[prefix+"data"]
				require.Contains(t, data.Access, tabula.ShapeAccess{Relation: table, Command: "SELECT"})
				require.Equal(t, scope == "scoped", slices.ContainsFunc(data.Inputs, func(in tabula.ShapeInput) bool { return in.Scope }))
				if scope == "rls" {
					require.Equal(t, []string{table}, data.ForceRLS)
				} else {
					require.Empty(t, data.ForceRLS)
				}
				summaries := []string{prefix + "count"}
				if !aggregate {
					summaries = append(summaries, prefix+"exists")
				}
				for _, key := range summaries {
					require.Contains(t, relationFreeSummaries, def.Statements[key], key)
					shape := def.StatementShapes[key]
					require.True(t, shape.RelationFreeSummary, key)
					require.Empty(t, shape.Access, key)
					require.Empty(t, shape.Inputs, key)
					require.Empty(t, shape.ForceRLS, key)
				}

				work := bindSummary(t, def, "reader", !aggregate)
				require.Len(t, work["reader"], len(summaries)+1)
				for _, stmt := range work["reader"] {
					if stmt.SQL == def.Statements[prefix+"data"] {
						require.False(t, stmt.NoAccess)
						require.Equal(t, []sqlcheck.PolicyAccess{{Table: table, Command: "SELECT"}}, stmt.Access)
					} else {
						require.True(t, stmt.NoAccess, stmt.Name)
						require.Empty(t, stmt.Access, stmt.Name)
					}
				}
				parsed, err := sqlcheck.ParseSnapshot(sqlcheck.RenderSnapshot([]tabula.Definition{def}))
				require.NoError(t, err)
				require.Len(t, parsed, 1)
				require.Equal(t, work, bindSummary(t, parsed[0], "reader", !aggregate))
			})
		}
	}
}

func summaryRead[T any](t *testing.T, table string, relation tabula.RelationScope, aggregate bool) tabula.Definition {
	t.Helper()
	type outRow struct {
		Total *int64 `db:"total"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[summaryScope]{ScopeID: func(s summaryScope) any { return string(s) }})
	tbl := tabula.DefinePlanSource(reg, tabula.TableSpec[T, int64]{Name: table, RelationScope: relation})
	out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_summary"})
	var types []ColumnMapping
	if relation != tabula.Global() {
		types = append(types, ColumnType("group_id", tabula.CatalogType[summaryScope]("pg_catalog", "text", nil)))
	}
	total := ScalarSubquery(SelectValue(CountAll()).From(MapTable(tbl, types...).As("i")))
	spec := ReadListSpec{Pages: RowPages{Unpaged: true}, ExactCount: true, WithExists: !aggregate}
	query := Select(Project(Output(out, "total", Int8()), total))
	if aggregate {
		query = Select(Project(Output(out, "total", Int8()), MaxOf(total)))
	}
	_, err := TryDefineRead(out, "summary", query.WithList(spec))
	require.NoError(t, err)
	return out.Definition()
}

func bindSummary(t *testing.T, def tabula.Definition, role string, withExists bool) sqlcheck.RoleStatements {
	t.Helper()
	site := sqlcheck.SQLSite{ID: "list", Kind: "typed_rows", Receiver: "github.com/0xJean/tabula/plan.BoundReadPlan", Method: "List", Definition: def.Name, QueryKey: "summary"}
	inv := sqlcheck.SQLInventory{Sites: []sqlcheck.SQLSite{site}}
	bindings := map[string]sqlcheck.SQLBinding{"list": {Roles: []string{role}}}
	if withExists {
		exists := site
		exists.ID, exists.Method = "exists", "Exists"
		inv.Sites = append(inv.Sites, exists)
		bindings["exists"] = sqlcheck.SQLBinding{Roles: []string{role}}
	}
	work, err := inv.BindRolesWithDefinitions(bindings, []tabula.Definition{def}, nil)
	require.NoError(t, err)
	return work
}
