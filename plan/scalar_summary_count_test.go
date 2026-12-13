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

type summaryVariant int

const (
	summaryPlain summaryVariant = iota
	summaryAggregate
	summaryAggregateExists
	summaryAggregateFrom
	summaryAggregateFiltered
)

const (
	summaryCount          = `SELECT pg_catalog.count(*) AS "count"`
	summaryAggregateCount = `SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*)) AS "groups"`
	summaryExists         = `SELECT EXISTS (SELECT 1) AS "exists"`
)

func TestScalarSummaryCountAndExistsWithoutFrom(t *testing.T) {
	for _, aggregate := range []bool{false, true} {
		checkScalarSummary[summaryItem](t, "global", tabula.Global(), aggregate)
		checkScalarSummary[summaryScopedItem](t, "scoped", tabula.ByScopeColumn(), aggregate)
		checkScalarSummary[summaryScopedItem](t, "rls", tabula.ByRLS(), aggregate)
	}
}

func TestScalarSummaryAggregateRejectsExists(t *testing.T) {
	_, err := summaryRead[summaryItem]("public.items", tabula.Global(), summaryAggregateExists)
	require.ErrorContains(t, err, "WithExists requires an unlocked, non-aggregate read")
}

func TestScalarSummaryCountWithOuterSourceOrFilterKeepsReview(t *testing.T) {
	const prefix = "summary.global.list."
	def, err := summaryRead[summaryItem]("public.items", tabula.Global(), summaryAggregateFrom)
	require.NoError(t, err)
	requireSummaryEvidence(t, def)
	count := def.StatementShapes[prefix+"count"]
	require.False(t, count.RelationFreeSummary)
	require.Contains(t, count.Access, tabula.ShapeAccess{Relation: `"public"."items"`, Command: "SELECT"})
	work, err := bindSummary(def, "reader", false, sqlcheck.SQLBinding{})
	require.NoError(t, err)
	require.Len(t, work["reader"], 2)

	def, err = summaryRead[summaryItem]("public.items", tabula.Global(), summaryAggregateFiltered)
	require.NoError(t, err)
	requireSummaryEvidence(t, def)
	require.False(t, def.StatementShapes[prefix+"count"].RelationFreeSummary)
	_, err = bindSummary(def, "reader", false, sqlcheck.SQLBinding{})
	require.ErrorContains(t, err, "requires reviewed Access or NoAccess")
	require.ErrorContains(t, err, prefix+"count")
}

func summaryRead[T any](table string, relation tabula.RelationScope, variant summaryVariant) (tabula.Definition, error) {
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
	spec := ReadListSpec{Pages: RowPages{Unpaged: true}, ExactCount: true}
	query := Select(Project(Output(out, "total", Int8()), MaxOf(total)))
	switch variant {
	case summaryPlain:
		query = Select(Project(Output(out, "total", Int8()), total))
		spec.WithExists = true
	case summaryAggregateExists:
		spec.WithExists = true
	case summaryAggregateFrom:
		query = query.From(MapTable(tbl, types...).As("o"))
	case summaryAggregateFiltered:
		query = query.Where(IsNull(Input("label", Text()).Expr()))
	}
	_, err := TryDefineRead(out, "summary", query.WithList(spec))
	return out.Definition(), err
}

func scalarSummary[T any](t *testing.T, table string, relation tabula.RelationScope, aggregate bool) tabula.Definition {
	t.Helper()
	variant := summaryPlain
	if aggregate {
		variant = summaryAggregate
	}
	def, err := summaryRead[T](table, relation, variant)
	require.NoError(t, err)
	return def
}

func requireSummaryEvidence(t *testing.T, def tabula.Definition) {
	t.Helper()
	for key, shape := range def.StatementShapes {
		fixed := slices.Contains([]string{summaryCount, summaryAggregateCount, summaryExists}, def.Statements[key])
		require.Equal(t, fixed, shape.RelationFreeSummary, key)
	}
}

func checkScalarSummary[T any](t *testing.T, scope string, relation tabula.RelationScope, aggregate bool) {
	t.Helper()
	def := scalarSummary[T](t, "public.items", relation, aggregate)
	work := bindScalarSummary(t, def, "reader", !aggregate)
	requireSummaryEvidence(t, def)
	const table = `"public"."items"`
	prefix := "summary." + scope + ".list."
	data := def.Statements[prefix+"data"]
	shape := def.StatementShapes[prefix+"data"]
	require.False(t, shape.RelationFreeSummary)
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
	summaries := []string{prefix + "count", prefix + "exists"}
	if aggregate {
		require.Equal(t, summaryAggregateCount, def.Statements[prefix+"count"])
		require.NotContains(t, def.Statements, prefix+"exists")
		summaries = summaries[:1]
	} else {
		require.Equal(t, summaryCount, def.Statements[prefix+"count"])
		require.Equal(t, summaryExists, def.Statements[prefix+"exists"])
	}
	for _, key := range summaries {
		require.Contains(t, def.StatementShapes, key)
		summary := def.StatementShapes[key]
		require.True(t, summary.RelationFreeSummary)
		require.Equal(t, tabula.EffectRead, summary.Effects)
		require.Empty(t, summary.Access)
		require.Empty(t, summary.Routines)
		require.Empty(t, summary.PhysicalColumns)
		require.Empty(t, summary.AnyColumnSelect)
		require.Empty(t, summary.Inputs)
		require.Empty(t, summary.ForceRLS)
	}
	if aggregate {
		require.Contains(t, def.StatementShapes[prefix+"count"].Privileges,
			tabula.DefinedPrivilege{Privilege: "EXECUTE", Function: "pg_catalog.count()"})
	}
	require.Len(t, work["reader"], len(summaries)+1)
	for _, stmt := range work["reader"] {
		if stmt.SQL == data {
			require.False(t, stmt.NoAccess)
			require.Equal(t, []sqlcheck.PolicyAccess{{Table: table, Command: "SELECT"}}, stmt.Access)
		} else {
			require.True(t, stmt.NoAccess)
			require.Empty(t, stmt.Access)
		}
	}
	declared := sqlcheck.SQLInventory{Sites: []sqlcheck.SQLSite{{ID: "define", Kind: "typed_rows", Method: "DefineRead", Definition: def.Name, QueryKey: "summary"}}}
	selected, err := declared.BindRolesWithDefinitions(map[string]sqlcheck.SQLBinding{"define": {Roles: []string{"reader"}}}, []tabula.Definition{def}, nil)
	require.NoError(t, err)
	require.Len(t, selected["reader"], len(summaries)+2)
	_, err = bindSummary(def, "reader", false, sqlcheck.SQLBinding{NoAccess: true})
	require.ErrorContains(t, err, prefix+"data already has registered policy access")
	_, err = bindSummary(def, "reader", false, sqlcheck.SQLBinding{Access: []sqlcheck.PolicyAccess{{Table: table, Command: "SELECT"}}})
	require.ErrorContains(t, err, prefix+"count already has registered policy access")
}

func bindSummary(def tabula.Definition, role string, withExists bool, list sqlcheck.SQLBinding) (sqlcheck.RoleStatements, error) {
	site := sqlcheck.SQLSite{ID: "list", Kind: "typed_rows", Receiver: "github.com/0xJean/tabula/plan.BoundReadPlan", Method: "List", Definition: def.Name, QueryKey: "summary"}
	inv := sqlcheck.SQLInventory{Sites: []sqlcheck.SQLSite{site}}
	list.Roles = []string{role}
	bindings := map[string]sqlcheck.SQLBinding{"list": list}
	if withExists {
		exists := site
		exists.ID, exists.Method = "exists", "Exists"
		inv.Sites = append(inv.Sites, exists)
		bindings["exists"] = sqlcheck.SQLBinding{Roles: []string{role}}
	}
	return inv.BindRolesWithDefinitions(bindings, []tabula.Definition{def}, nil)
}

func bindScalarSummary(t *testing.T, def tabula.Definition, role string, withExists bool) sqlcheck.RoleStatements {
	t.Helper()
	direct, err := bindSummary(def, role, withExists, sqlcheck.SQLBinding{})
	require.NoError(t, err)
	parsed, err := sqlcheck.ParseSnapshot(sqlcheck.RenderSnapshot([]tabula.Definition{def}))
	require.NoError(t, err)
	require.Len(t, parsed, 1)
	work, err := bindSummary(parsed[0], role, withExists, sqlcheck.SQLBinding{})
	require.NoError(t, err)
	require.Equal(t, direct, work)
	return work
}
