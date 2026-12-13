package sqlcheck

import (
	"slices"
	"testing"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck/testdata/effectplans"
	"github.com/0xJean/tabula/sqlcheck/testdata/joinplans"
	"github.com/0xJean/tabula/sqlcheck/testdata/mappedreads"
	"github.com/0xJean/tabula/sqlcheck/testdata/rowplans"
	"github.com/0xJean/tabula/sqlcheck/testdata/writeplans"
	"github.com/stretchr/testify/require"
)

func TestRowInventoryRoleBinding(t *testing.T) {
	inv, err := CollectSQL(t.Context(), InventoryConfig{Dir: "testdata/rowplans", Patterns: []string{"."}})
	require.NoError(t, err)
	require.Empty(t, inv.Findings)
	require.Len(t, inv.Sites, 9)
	bind := make(map[string]SQLBinding)
	var countSite, unknown SQLSite
	for _, site := range inv.Sites {
		b := SQLBinding{Roles: []string{"reader"}}
		switch site.Method {
		case "DefineRead", "Count", "Exists", "List":
			require.Equal(t, "entries", site.Definition)
			require.Equal(t, "items_by_rank", site.QueryKey)
			switch site.Method {
			case "Count":
				countSite = site
				b.Roles = []string{"counter"}
			case "Exists":
				b.Roles = []string{"checker"}
			}
		case "TryDefineWrite", "ExecFor":
			require.Equal(t, "public.items", site.Definition)
			require.Equal(t, "change_rank", site.QueryKey)
			b.Roles = []string{"editor"}
		case "DefineWrite", "Exec":
			require.Equal(t, "public.items", site.Definition)
			require.Equal(t, "remove_items", site.QueryKey)
			b.Roles = []string{"remover"}
		case "Page":
			unknown = site
			require.Empty(t, site.QueryKey)
			b.Definition, b.Plan, b.Prefix = "entries", "items_by_rank", "items_by_rank.global.list.data.sort.forward"
		default:
			t.Fatalf("unexpected method %q", site.Method)
		}
		require.Equal(t, "typed_rows", site.Kind)
		bind[site.ID] = b
	}
	tables, views := rowplans.Definitions()
	snap := RenderAllSnapshot(tables, views)
	for range 8 {
		require.Equal(t, snap, RenderAllSnapshot(tables, views))
	}
	defs, err := ParseSnapshot(snap)
	require.NoError(t, err)
	require.Equal(t, snap, RenderSnapshot(defs))
	work, err := inv.BindRolesWithDefinitions(bind, defs, nil)
	require.NoError(t, err)
	require.Len(t, work["reader"], 9)
	require.Len(t, work["checker"], 1)
	exists := work["checker"][0]
	require.Contains(t, exists.SQL, "SELECT EXISTS (SELECT 1 FROM")
	require.NotContains(t, exists.SQL, "ORDER BY")
	require.Equal(t, []string{"rank"}, exists.Shape.Privileges[0].Columns)
	for _, stmt := range work["reader"] {
		if stmt.Shape.Result[0].Name == "exists" {
			require.Contains(t, stmt.Name, "items_by_rank.global.list.exists")
		}
	}
	require.Len(t, work["counter"], 1)
	stmt := work["counter"][0]
	require.NotNil(t, stmt.Shape)
	require.Equal(t, []PolicyAccess{{`"public"."items"`, "SELECT"}}, stmt.Access)
	require.NotContains(t, stmt.SQL, "ORDER BY")
	require.Contains(t, stmt.Name, countSite.ID)
	require.Equal(t, tabula.EffectRead, stmt.Shape.Effects)
	needs, err := work.Readiness("counter")
	require.NoError(t, err)
	require.Equal(t, []string{"pg_catalog", "public"}, needs.SchemaUsage)
	require.Equal(t, map[string]bool{"rank": true}, needs.Privileges.Columns[`"public"."items"`]["SELECT"])
	needs, err = work.Readiness("editor")
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"rank": true}, needs.Privileges.Columns[`"public"."items"`]["UPDATE"])
	require.Empty(t, needs.Privileges.TableDelete)
	_, err = work.Readiness("unknown")
	require.Error(t, err)
	require.Len(t, work["remover"], 2)
	direct, err := inv.BindRolesWithDefinitions(bind, tables, views)
	require.NoError(t, err)
	require.Equal(t, work, direct)

	for _, b := range []SQLBinding{
		{Plan: "wrong"}, {Definition: "wrong"}, {NoAccess: true},
		{Prefix: "items_by_rank.global.data"}, {Variants: []Statement{{Name: "override", SQL: "SELECT 1"}}},
	} {
		b.Roles = []string{"counter"}
		_, err := (SQLInventory{Sites: []SQLSite{countSite}}).BindRolesWithDefinitions(map[string]SQLBinding{countSite.ID: b}, defs, nil)
		require.Error(t, err)
	}
	bind[unknown.ID] = SQLBinding{Roles: []string{"reader"}}
	_, err = inv.BindRolesWithDefinitions(bind, defs, nil)
	require.ErrorContains(t, err, "specify Definition and Plan")
	bind[unknown.ID] = SQLBinding{Roles: []string{"reader"}, Definition: "entries", Plan: "items_by_rank"}
	i := slices.IndexFunc(defs, func(d tabula.Definition) bool { return d.Name == "entries" })
	delete(defs[i].StatementShapes, "items_by_rank.global.list.count")
	_, err = inv.BindRolesWithDefinitions(bind, defs, nil)
	require.ErrorContains(t, err, "metadata")
}

func TestRowWorkloadPolicyNeeds(t *testing.T) {
	const table = `"public"."items"`
	d := tabula.Definition{Statements: map[string]string{"lock": "SELECT 1", "routine": "SELECT 2"},
		StatementShapes: map[string]tabula.StatementShape{
			"lock":    {Effects: tabula.EffectRead | tabula.EffectRowLock, Access: []tabula.ShapeAccess{{Relation: table, Command: "SELECT"}}, AnyColumnUpdate: []string{table}},
			"routine": {Effects: tabula.EffectRead},
		}}
	lock := definitionStatement(d, "lock", "read_lock")
	require.Equal(t, []PolicyAccess{{table, "SELECT"}, {table, "UPDATE"}}, lock.Access)
	require.Equal(t, []tabula.ShapeAccess{{Relation: table, Command: "SELECT"}}, lock.Shape.Access)
	routine := definitionStatement(d, "routine", "read_routine")
	require.False(t, routine.NoAccess)
	routine.Shape.Effects |= tabula.EffectAdvisoryLock
	routine.Shape.Routines = []tabula.RoutineRequirement{{Signature: "public.evaluate()", ResultType: "pg_catalog.int8"}}
	require.True(t, routine.needsPolicyAccess())
	key := "evaluate.global.data"
	d = tabula.Definition{Name: "entries", Statements: map[string]string{key: "SELECT public.evaluate()"},
		StatementShapes: map[string]tabula.StatementShape{key: {Effects: tabula.EffectRead}}, StatementQueries: map[string]string{key: "evaluate"}}
	inv := SQLInventory{Sites: []SQLSite{{ID: "call", Kind: "typed_rows", Method: "Find", Definition: d.Name, QueryKey: "evaluate"}}}
	for _, b := range []SQLBinding{{}, {Access: []PolicyAccess{{Table: table, Command: "SELECT"}}}, {NoAccess: true}} {
		b.Roles = []string{"reader"}
		work, err := inv.BindRolesWithDefinitions(map[string]SQLBinding{"call": b}, []tabula.Definition{d}, nil)
		if len(b.Access) == 0 && !b.NoAccess {
			require.ErrorContains(t, err, "reviewed Access or NoAccess")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, b.NoAccess, work["reader"][0].NoAccess)
		require.Equal(t, b.Access, work["reader"][0].Access)
	}
}

func TestListPairsCountForSelectedData(t *testing.T) {
	site := SQLSite{ID: "page", Receiver: planPkgPath + ".BoundReadPlan", Method: "List", Kind: "typed_rows", Definition: "entries", QueryKey: "search"}
	d := tabula.Definition{Name: "entries", Statements: map[string]string{}, StatementShapes: map[string]tabula.StatementShape{}, StatementQueries: map[string]string{}}
	for _, k := range []string{"search.global.list.data.sort.where.offset.where.label", "search.global.list.count.where.label",
		"search.global.list.data.sort.where.offset", "search.global.list.count"} {
		d.Statements[k] = "SELECT id FROM public.items"
		d.StatementQueries[k] = "search"
		d.StatementShapes[k] = tabula.StatementShape{Effects: tabula.EffectRead, Access: []tabula.ShapeAccess{{Relation: "public.items", Command: "SELECT"}}}
	}
	inv := SQLInventory{Sites: []SQLSite{site}}
	bindings := map[string]SQLBinding{"page": {Roles: []string{"reader"}, Prefix: "search.global.list.data.sort.where.offset.where.label"}}
	work, err := inv.BindRolesWithDefinitions(bindings, []tabula.Definition{d}, nil)
	require.NoError(t, err)
	require.Len(t, work["reader"], 2)
	require.Equal(t, "page/entries/search.global.list.count.where.label", work["reader"][0].Name)
	require.Equal(t, "search.global.list.count", pairedRowCount("search.global.list.data.sort.where.offset", "search"))
}

func TestRelationFreeSummaryRequiresMatchingEvidence(t *testing.T) {
	const (
		count     = `SELECT pg_catalog.count(*) AS "count"`
		aggregate = `SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*)) AS "groups"`
		exists    = `SELECT EXISTS (SELECT 1) AS "exists"`
	)
	marked := tabula.StatementShape{Effects: tabula.EffectRead, RelationFreeSummary: true}
	bind := func(query string, shape tabula.StatementShape) (RoleStatements, error) {
		method, form := "Count", "count"
		if query == exists {
			method, form = "Exists", "exists"
		}
		key := "summary.global.list." + form
		site := SQLSite{ID: "summary", Kind: "typed_rows", Receiver: planPkgPath + ".BoundReadPlan", Method: method, Definition: "entries", QueryKey: "summary"}
		d := tabula.Definition{Name: site.Definition, Statements: map[string]string{key: query},
			StatementQueries: map[string]string{key: site.QueryKey}, StatementShapes: map[string]tabula.StatementShape{key: shape}}
		return SQLInventory{Sites: []SQLSite{site}}.BindRolesWithDefinitions(map[string]SQLBinding{site.ID: {Roles: []string{"reader"}}}, []tabula.Definition{d}, nil)
	}
	for _, query := range []string{count, aggregate, exists} {
		work, err := bind(query, marked)
		require.NoError(t, err, query)
		require.Len(t, work["reader"], 1)
		require.True(t, work["reader"][0].NoAccess)
		require.Empty(t, work["reader"][0].Access)
	}
	withRoutine := marked
	withRoutine.Routines = []tabula.RoutineRequirement{{Signature: "public.evaluate()"}}
	withWrite := marked
	withWrite.Effects = tabula.EffectWrite
	for _, tc := range []struct {
		query string
		shape tabula.StatementShape
	}{
		{count, tabula.StatementShape{Effects: tabula.EffectRead}},
		{aggregate, tabula.StatementShape{Effects: tabula.EffectRead}},
		{"SELECT public.evaluate()", marked},
		{count, withRoutine},
		{aggregate, withRoutine},
		{aggregate, withWrite},
		{`SELECT pg_catalog.count(*) AS "count"` + "\n" + `FROM (SELECT pg_catalog.count(*)) AS "groups"`, marked},
		{aggregate + ";", marked},
		{`SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*) FROM "public"."items" AS "i") AS "groups"`, marked},
		{`SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*) WHERE EXISTS (SELECT 1 FROM "public"."items")) AS "groups"`, marked},
		{`SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*) GROUP BY 1) AS "groups"`, marked},
		{`SELECT pg_catalog.count(*) AS "count" FROM (SELECT 1) AS "counted"`, marked},
	} {
		_, err := bind(tc.query, tc.shape)
		require.ErrorContains(t, err, "reviewed Access or NoAccess", tc.query)
	}
}

func TestRelationFreeSummaryAbsentFromFixtures(t *testing.T) {
	fixed := []string{
		`SELECT pg_catalog.count(*) AS "count"`,
		`SELECT pg_catalog.count(*) AS "count" FROM (SELECT pg_catalog.count(*)) AS "groups"`,
		`SELECT EXISTS (SELECT 1) AS "exists"`,
	}
	var defs []tabula.Definition
	for _, load := range []func() ([]tabula.Definition, []tabula.ViewDefinition){
		rowplans.Definitions, effectplans.Definitions, mappedreads.Definitions, writeplans.Definitions,
		func() ([]tabula.Definition, []tabula.ViewDefinition) { return nil, joinplans.Definitions() },
	} {
		tables, views := load()
		defs = append(append(defs, tables...), ViewsToDefinitions(views)...)
	}
	shapes := 0
	for _, d := range defs {
		for key, shape := range d.StatementShapes {
			shapes++
			require.Equal(t, slices.Contains(fixed, d.Statements[key]), shape.RelationFreeSummary, d.Name+"/"+key)
			require.False(t, shape.RelationFreeSummary, d.Name+"/"+key)
		}
	}
	require.NotZero(t, shapes)
}

func TestTypedAggregatePrivilegeInventory(t *testing.T) {
	tables, views := rowplans.Definitions()
	all := append(tables, ViewsToDefinitions(views)...)
	needs, empty := CollectPrivilegeNeeds(all)
	require.Empty(t, empty)
	require.Len(t, needs.Columns, 1)
	require.True(t, needs.Columns["public.items"]["SELECT"]["id"])
	needs, empty = CollectPrivilegeNeeds(ViewsToDefinitions(views))
	require.Empty(t, empty)
	require.Equal(t, map[string]bool{"rank": true, "id": true}, needs.Columns[`"public"."items"`]["SELECT"])
}
