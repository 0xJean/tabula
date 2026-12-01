package sqlcheck

import (
	"testing"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

func TestInventoryDefinitionBinding(t *testing.T) {
	view := tabula.Definition{
		Name: "notes", Statements: map[string]string{"list.find": "SELECT 1", "list.page": "SELECT 2"},
		StatementQueries: map[string]string{"list.find": "list", "list.page": "list"},
	}
	access := []PolicyAccess{{Table: "public.notes", Command: "SELECT"}}
	base := SQLSite{ID: "view-site", Kind: "sql_declaration", QueryKey: "list", Definition: "notes"}
	bind := func(s SQLSite, b SQLBinding, defs ...tabula.Definition) (RoleStatements, error) {
		t.Helper()
		b.Roles = []string{"reader"}
		return (SQLInventory{Sites: []SQLSite{s}}).BindRolesWithDefinitions(map[string]SQLBinding{s.ID: b}, defs, nil)
	}

	work, err := bind(base, SQLBinding{Prefix: "list.page", Access: access}, view)
	require.NoError(t, err)
	require.Equal(t, []Statement{{Name: "view-site/notes/list.page", SQL: "SELECT 2", Access: access}}, work["reader"])
	work, err = bind(base, SQLBinding{Prefix: "list.page."}, view)
	require.NoError(t, err)
	require.Len(t, work["reader"], 1)
	_, err = bind(base, SQLBinding{Prefix: "other."}, view)
	require.ErrorContains(t, err, base.ID)
	_, err = bind(base, SQLBinding{Definition: "other"}, view)
	require.ErrorContains(t, err, "conflicts with source")
	_, err = bind(base, SQLBinding{}, view, view)
	require.ErrorContains(t, err, "ambiguous definition")
	unknown := base
	unknown.Definition = ""
	_, err = bind(unknown, SQLBinding{}, view)
	require.ErrorContains(t, err, "specify Definition")
	work, err = bind(unknown, SQLBinding{Definition: "notes"}, view)
	require.NoError(t, err)
	require.Len(t, work["reader"], 2)

	delete(view.Statements, "list.find")
	_, err = bind(base, SQLBinding{}, view)
	require.ErrorContains(t, err, "list.find")
	view.StatementQueries = nil // A snapshot from before query ownership was recorded.
	_, err = bind(base, SQLBinding{}, view)
	require.ErrorContains(t, err, "regenerate the snapshot")
}

func TestInventoryAggregateCoverage(t *testing.T) {
	const id = "exists-site"
	def := tabula.Definition{Name: "notes", Statements: map[string]string{"exists": "SELECT EXISTS(SELECT 1 FROM notes)"}}
	inv := SQLInventory{Sites: []SQLSite{
		{ID: "ping", SQL: "SELECT 1"},
		{ID: id, Kind: "aggregate", QueryKey: "exists", Definition: "other"},
	}}
	bindings := map[string]SQLBinding{"ping": {Roles: []string{"reader"}}, id: {Roles: []string{"counter"}}}
	work, err := inv.BindRolesWithDefinitions(bindings, []tabula.Definition{def}, nil)
	require.Nil(t, work)
	require.ErrorContains(t, err, id)
	require.ErrorContains(t, err, "other")

	inv.Sites[1].Definition = def.Name
	work, err = inv.BindRolesWithDefinitions(bindings, []tabula.Definition{def}, nil)
	require.NoError(t, err)
	require.Len(t, work["counter"], 1)

	inv.Sites[1].QueryKey = "max:rank"
	_, err = inv.BindRolesWithDefinitions(bindings, []tabula.Definition{def}, nil)
	require.ErrorContains(t, err, "named Variants")
	bindings[id] = SQLBinding{Skip: true}
	_, err = inv.BindRoles(bindings)
	require.ErrorContains(t, err, "reviewed exception")
	inv.Sites[1].Exception = "verified by a separate workload"
	work, err = inv.BindRoles(bindings)
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.Len(t, work["reader"], 1)
}

func TestInventoryManualVariantAccess(t *testing.T) {
	access := []PolicyAccess{{Table: "public.notes", Command: "SELECT"}}
	for _, site := range []SQLSite{
		{ID: "query", Kind: "sql_declaration"}, {ID: "aggregate", Kind: "aggregate"},
		{ID: "builder", Dynamic: true, Exception: "reviewed alternatives"},
	} {
		t.Run(site.ID, func(t *testing.T) {
			b := SQLBinding{Roles: []string{"reader"}, Variants: []Statement{{Name: "first", SQL: "SELECT 1", Access: access}}, Access: access}
			inv := SQLInventory{Sites: []SQLSite{site}}
			bind := func() (RoleStatements, error) { return inv.BindRoles(map[string]SQLBinding{site.ID: b}) }
			work, err := bind()
			require.Nil(t, work)
			require.ErrorContains(t, err, "Access on each variant")
			b.Access = nil
			work, err = bind()
			require.NoError(t, err)
			require.Equal(t, []Statement{{Name: site.ID + "/first", SQL: "SELECT 1", Access: access}}, work["reader"])
			require.Equal(t, "first", b.Variants[0].Name)
			b.Variants[0].Name = " "
			_, err = bind()
			require.ErrorContains(t, err, "unnamed variant")
		})
	}
}

func TestRegisteredSQLListAndExistsFromSnapshot(t *testing.T) {
	type row struct {
		ID    int64  `db:"id,key"`
		Scope string `db:"scope,scope"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[string]{})
	tabula.Define(reg, tabula.TableSpec[row, int64]{Name: "records"})
	tabula.DefineSQLList[row, tabula.NoArgs](reg, tabula.SQLListSpec{
		Name:     "records.search",
		Select:   "SELECT id, scope FROM records",
		Scope:    tabula.ScopeColumns("scope"),
		Order:    tabula.QueryOrderSpec{Default: "id", Sorts: []tabula.QuerySort{{Key: "id", Expr: "id", Column: "id"}}},
		MaxLimit: 50,
	})
	defs, err := ParseSnapshot(RenderAllSnapshot(reg.Defined(), reg.DefinedViews()))
	require.NoError(t, err)

	existsInv := SQLInventory{Sites: []SQLSite{{ID: "call", Kind: "aggregate", Definition: "records", QueryKey: "exists"}}}
	work, err := existsInv.BindRolesWithDefinitions(map[string]SQLBinding{"call": {Roles: []string{"reader"}}}, defs, nil)
	require.NoError(t, err)
	require.Len(t, work["reader"], 2)
	require.Equal(t, "call/records/exists", work["reader"][0].Name)
	require.Contains(t, work["reader"][0].SQL, "scope = $1")
	require.Equal(t, "call/records/unscoped_exists", work["reader"][1].Name)
	require.NotContains(t, work["reader"][1].SQL, "scope")

	listInv := SQLInventory{Sites: []SQLSite{{ID: "list", Kind: "sql_declaration", Definition: "records.search", QueryKey: "records.search"}}}
	listWork, err := listInv.BindRolesWithDefinitions(map[string]SQLBinding{"list": {Roles: []string{"reader"}, Prefix: "unscoped."}}, defs, nil)
	require.NoError(t, err)
	require.Len(t, listWork["reader"], 3)
	for _, st := range listWork["reader"] {
		require.NotContains(t, st.SQL, "scope = $1")
	}
}
