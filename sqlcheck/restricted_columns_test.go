package sqlcheck

import (
	"testing"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

func TestCheckRestrictedSelectColumns(t *testing.T) {
	rules := []RestrictedColumnRule{
		{
			Relation: "public.items",
			Column:   "secret_hash",
			AllowedStatements: []string{
				"public.items.verify_secret",
				"public.items/by_id_full",
				"items.auth_load",
				"allowed_key",
			},
		},
	}

	defs := []tabula.Definition{
		{
			Name: "public.items",
			Statements: map[string]string{
				"direct":           "SELECT id, secret_hash FROM public.items WHERE id = $1",
				"coalesced":        "SELECT id, COALESCE(secret_hash, '') AS secret_hash FROM public.items",
				"expr_func":        "SELECT id, lower(i.secret_hash) AS h FROM public.items AS i",
				"case_expr":        "SELECT id, CASE WHEN active THEN secret_hash ELSE '' END FROM public.items",
				"cast_expr":        "SELECT id, secret_hash::text FROM public.items",
				"table_qual":       "SELECT id, items.secret_hash FROM public.items",
				"schema_qual":      "SELECT id, public.items.secret_hash FROM public.items",
				"wildcard":         "SELECT * FROM public.items WHERE id = $1",
				"alias_wildcard":   "SELECT i.* FROM public.items i",
				"schema_wildcard":  "SELECT public.items.* FROM public.items",
				"paren_wildcard":   "SELECT (i).* FROM public.items i",
				"row_to_json_star": "SELECT row_to_json(i.*) FROM public.items i",
				"table_cmd":        "TABLE public.items",
				"union_leak":       "SELECT id FROM public.notes UNION ALL SELECT secret_hash FROM public.items",
				"cte_leak":         "WITH x AS (SELECT id, secret_hash FROM public.items) SELECT id FROM x",
				"subquery_leak":    "SELECT id, (SELECT secret_hash FROM public.items WHERE id = n.item_id) FROM public.notes n",
				"join_bare":        "SELECT secret_hash FROM public.notes n JOIN public.items i ON i.id = n.item_id",
				"join_star":        "SELECT * FROM public.notes n JOIN public.items i ON i.id = n.item_id",
				"join_i_star":      "SELECT i.* FROM public.notes n JOIN public.items i ON i.id = n.item_id",
				"distinct_on":      "SELECT DISTINCT ON (id) id, secret_hash FROM public.items ORDER BY id",

				"verify_secret": "SELECT id, secret_hash FROM public.items WHERE id = $1",
				"by_id_full":    "SELECT * FROM public.items WHERE id = $1",
				"allowed_key":   "SELECT id, secret_hash FROM public.items WHERE id = $1",

				"safe_where":      "SELECT id, code FROM public.items WHERE secret_hash = $1",
				"safe_count":      "SELECT count(*) FROM public.items",
				"safe_exists":     "SELECT EXISTS (SELECT 1 FROM public.items WHERE secret_hash = $1)",
				"safe_literal":    "SELECT 'secret_hash' AS label, id FROM public.items",
				"safe_alias_as":   "SELECT id AS secret_hash FROM public.items",
				"safe_alias_bare": "SELECT id secret_hash FROM public.items",
				"safe_comment":    "SELECT /* secret_hash */ id -- secret_hash\nFROM public.items",
				"safe_mul":        "SELECT rank * 2 AS doubled FROM public.items",
				"safe_other_tbl":  "SELECT secret_hash, * FROM public.notes",
				"safe_join_other": "SELECT n.secret_hash, n.* FROM public.notes n JOIN public.items i ON i.id = n.item_id",
				"safe_cte_safe":   "WITH safe AS (SELECT id FROM public.items) SELECT * FROM safe",
				"safe_cte_shadow": "WITH items AS (SELECT id FROM public.notes) SELECT secret_hash FROM items",
				"safe_update":     "UPDATE public.items SET secret_hash = $1 WHERE id = $2",
				"safe_delete":     "DELETE FROM public.items WHERE secret_hash = $1",
				"safe_insert":     "INSERT INTO public.items (id, secret_hash) VALUES ($1, $2)",
			},
		},
		{
			Name:             "items.auth_load",
			Statements:       map[string]string{"sql": "SELECT id, secret_hash FROM public.items WHERE id = $1"},
			StatementQueries: map[string]string{"sql": "items.auth_load"},
		},
		{
			Name:             "items.unlisted_load",
			Statements:       map[string]string{"sql": "SELECT id, secret_hash FROM public.items WHERE id = $1"},
			StatementQueries: map[string]string{"sql": "items.unlisted_load"},
		},
	}

	violations := CheckRestrictedSelectColumns(defs, rules)
	got := make([]string, len(violations))
	for i, v := range violations {
		got[i] = v.Definition + "." + v.Statement
		require.Equal(t, "public.items", v.Relation)
		require.Equal(t, "secret_hash", v.Column)
		require.NotEmpty(t, v.Reason)
		require.Contains(t, v.String(), v.Statement)
	}
	want := []string{
		"items.unlisted_load.sql",
		"public.items.alias_wildcard",
		"public.items.case_expr",
		"public.items.cast_expr",
		"public.items.coalesced",
		"public.items.cte_leak",
		"public.items.direct",
		"public.items.distinct_on",
		"public.items.expr_func",
		"public.items.join_bare",
		"public.items.join_i_star",
		"public.items.join_star",
		"public.items.paren_wildcard",
		"public.items.row_to_json_star",
		"public.items.schema_qual",
		"public.items.schema_wildcard",
		"public.items.subquery_leak",
		"public.items.table_cmd",
		"public.items.table_qual",
		"public.items.union_leak",
		"public.items.wildcard",
	}
	require.Equal(t, want, got)
}

func TestCheckRestrictedSelectColumnsWithDescriptorsAndOmitDefaults(t *testing.T) {
	type item struct {
		ID         int64  `db:"id,key,serial"`
		Code       string `db:"code"`
		SecretHash string `db:"secret_hash,coalesce"`
	}
	type codeArgs struct {
		Code string `db:"code"`
	}
	type safeItem struct {
		ID   int64  `db:"id"`
		Code string `db:"code"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[item, int64]{
		Name:                  "public.items",
		RelationScope:         tabula.Global(),
		OmitDefaultStatements: true,
	})
	authLookup := tabula.DefineLookup[item, int64, codeArgs](tbl, "auth_by_code", tabula.LookupSpec{Where: []string{"code"}})
	safeQuery := tabula.DefineSQL[safeItem, codeArgs](reg, tabula.SQLSpec{
		Name:  "items.public_by_code",
		SQL:   "SELECT id, code FROM public.items WHERE code = @code",
		Scope: tabula.ScopeGlobal(),
	})

	allDefs := append(reg.Defined(), ViewsToDefinitions(reg.DefinedViews())...)
	v1 := CheckRestrictedSelectColumns(allDefs, []RestrictedColumnRule{{Relation: "public.items", Column: "secret_hash"}})
	require.Len(t, v1, 1)
	require.Equal(t, "public.items", v1[0].Definition)
	require.Equal(t, "auth_by_code", v1[0].Statement)

	v2 := CheckRestrictedSelectColumns(allDefs, []RestrictedColumnRule{{
		Relation:          "public.items",
		Column:            "secret_hash",
		AllowedStatements: []string{"public.items.auth_by_code"},
	}})
	require.Empty(t, v2)

	needs, empty := CollectPrivilegeNeeds([]tabula.Definition{authLookup.Definition()})
	require.Empty(t, empty)
	require.True(t, needs.Columns["public.items"]["SELECT"]["secret_hash"])
	require.NotEmpty(t, safeQuery.Definition().Statements["sql"])
}

func TestCheckRestrictedSelectColumnsAdvancedSyntax(t *testing.T) {
	defs := []tabula.Definition{
		{
			Name: "public.items",
			Statements: map[string]string{
				"tablesample_leak": "SELECT secret_hash FROM public.items TABLESAMPLE SYSTEM (10) REPEATABLE (1)",
				"paren_join_leak":  "SELECT i.secret_hash FROM (public.items i JOIN public.notes n ON n.item_id = i.id)",
				"subquery_from":    "SELECT sub.id FROM (SELECT id, code FROM public.items) AS sub",
				"recursive_cte":    "WITH RECURSIVE c(id, secret_hash) AS MATERIALIZED (SELECT id, secret_hash FROM public.items UNION ALL SELECT id, secret_hash FROM c) SELECT id FROM c",
				"distinct_on":      "SELECT DISTINCT ON (code) id, secret_hash FROM public.items ORDER BY code, id",
				"at_time_zone":     "SELECT created_at AT TIME ZONE 'UTC' AS ts, id FROM public.items",
				"union_table_cmd":  "SELECT id FROM public.notes UNION ALL TABLE public.items",
				"cross_join_safe":  "SELECT n.id FROM public.notes n CROSS JOIN public.items i",
				"quoted_rule":      `SELECT "secret_hash" FROM "public"."items"`,
			},
		},
	}

	rules := []RestrictedColumnRule{
		{Relation: `"public"."items"`, Column: `"secret_hash"`},
		{Relation: "", Column: "ignored"},
		{Relation: "public.items", Column: ""},
	}
	violations := CheckRestrictedSelectColumns(defs, rules)
	got := make([]string, len(violations))
	for i, v := range violations {
		got[i] = v.Statement
		require.NotEmpty(t, v.String())
	}
	require.Equal(t, []string{
		"distinct_on",
		"paren_join_leak",
		"quoted_rule",
		"recursive_cte",
		"tablesample_leak",
		"union_table_cmd",
	}, got)

	unqualifiedRule := []RestrictedColumnRule{{Relation: "items", Column: "secret_hash"}}
	require.Len(t, CheckRestrictedSelectColumns(defs, unqualifiedRule), 6)
}

func TestCheckRestrictedSelectColumnsDMLReturning(t *testing.T) {
	defs := []tabula.Definition{
		{
			Name: "public.items",
			Statements: map[string]string{
				"ins_no_ret":          "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2)",
				"ins_ret_safe":        "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING id, code",
				"ins_ret_col":         "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING secret_hash",
				"ins_ret_star":        "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING *",
				"ins_ret_tbl_star":    "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING items.*",
				"ins_ret_schema_star": "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING public.items.*",
				"ins_ret_alias_col":   "INSERT INTO public.items AS i (code, secret_hash) VALUES ($1, $2) RETURNING i.secret_hash",
				"ins_ret_alias_star":  "INSERT INTO public.items AS i (code, secret_hash) VALUES ($1, $2) RETURNING i.*",
				"ins_ret_coalesce":    "INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING COALESCE(secret_hash, '') AS s",
				"ins_conflict_ret":    "INSERT INTO public.items (code) VALUES ($1) ON CONFLICT (code) DO UPDATE SET state = EXCLUDED.state RETURNING secret_hash",
				"upd_no_ret":          "UPDATE public.items SET secret_hash = $1 WHERE id = $2",
				"upd_ret_safe":        "UPDATE public.items SET secret_hash = $1 WHERE id = $2 RETURNING id",
				"upd_ret_col":         "UPDATE public.items SET state = $1 WHERE id = $2 RETURNING secret_hash",
				"upd_ret_alias_col":   "UPDATE public.items i SET state = $1 WHERE id = $2 RETURNING i.secret_hash",
				"upd_ret_star":        "UPDATE public.items SET state = $1 WHERE id = $2 RETURNING *",
				"upd_from_safe":       "UPDATE public.notes n SET label = i.code FROM public.items i WHERE n.item_id = i.id RETURNING n.id",
				"upd_from_safe_star":  "UPDATE public.notes n SET label = i.code FROM public.items i WHERE n.item_id = i.id RETURNING n.*",
				"upd_from_leak_col":   "UPDATE public.notes n SET label = i.code FROM public.items i WHERE n.item_id = i.id RETURNING i.secret_hash",
				"upd_from_leak_star":  "UPDATE public.notes n SET label = i.code FROM public.items i WHERE n.item_id = i.id RETURNING *",
				"del_no_ret":          "DELETE FROM public.items WHERE secret_hash = $1",
				"del_ret_safe":        "DELETE FROM public.items WHERE secret_hash = $1 RETURNING id",
				"del_ret_col":         "DELETE FROM public.items WHERE id = $1 RETURNING secret_hash",
				"del_ret_alias_star":  "DELETE FROM public.items i WHERE id = $1 RETURNING i.*",
				"del_ret_star":        "DELETE FROM public.items WHERE id = $1 RETURNING *",
				"del_using_safe":      "DELETE FROM public.notes n USING public.items i WHERE n.item_id = i.id RETURNING n.id",
				"del_using_leak":      "DELETE FROM public.notes n USING public.items i WHERE n.item_id = i.id RETURNING i.secret_hash",
				"cte_del_ret_leak":    "WITH moved AS (DELETE FROM public.items WHERE id = $1 RETURNING id, secret_hash) SELECT id FROM moved",
				"cte_ins_ret_star":    "WITH ins AS (INSERT INTO public.items (code, secret_hash) VALUES ($1, $2) RETURNING *) SELECT id FROM ins",
				"merge_ret_leak":      "MERGE INTO public.items i USING public.notes n ON i.id = n.item_id WHEN MATCHED THEN UPDATE SET state = n.label RETURNING i.secret_hash",
				"select_for_update":   "SELECT id, code FROM public.items WHERE id = $1 FOR UPDATE",
				"select_bare_alias":   "SELECT (id) delete FROM public.items",
			},
		},
	}

	rules := []RestrictedColumnRule{{Relation: "public.items", Column: "secret_hash"}}
	violations := CheckRestrictedSelectColumns(defs, rules)
	got := make([]string, len(violations))
	for i, v := range violations {
		got[i] = v.Statement
		require.Contains(t, v.Reason, "RETURNING")
	}
	want := []string{
		"cte_del_ret_leak",
		"cte_ins_ret_star",
		"del_ret_alias_star",
		"del_ret_col",
		"del_ret_star",
		"del_using_leak",
		"ins_conflict_ret",
		"ins_ret_alias_col",
		"ins_ret_alias_star",
		"ins_ret_coalesce",
		"ins_ret_col",
		"ins_ret_schema_star",
		"ins_ret_star",
		"ins_ret_tbl_star",
		"merge_ret_leak",
		"upd_from_leak_col",
		"upd_from_leak_star",
		"upd_ret_alias_col",
		"upd_ret_col",
		"upd_ret_star",
	}
	require.Equal(t, want, got)

	type item struct {
		ID         int64  `db:"id,key,serial"`
		Code       string `db:"code"`
		SecretHash string `db:"secret_hash,coalesce"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[item, int64]{
		Name:                  "public.items",
		RelationScope:         tabula.Global(),
		OmitDefaultStatements: true,
	})
	insSafe := tabula.DefineInsert(tbl, "ins_safe", tabula.InsertSpec{Returning: []string{"id"}})
	insLeak := tabula.DefineInsert(tbl, "ins_leak", tabula.InsertSpec{Returning: []string{"id", "secret_hash"}})
	upsSafe := tbl.DefineUpsert("ups_safe", tabula.UpsertSpec{Conflict: []string{"code"}, Returning: []string{"id"}})
	upsLeak := tbl.DefineUpsert("ups_leak", tabula.UpsertSpec{Conflict: []string{"code"}, Returning: []string{"id", "secret_hash"}})
	require.NotEmpty(t, insSafe.SQL())
	require.NotEmpty(t, upsSafe.SQL())

	vDesc := CheckRestrictedSelectColumns(reg.Defined(), rules)
	require.Len(t, vDesc, 2)
	require.Equal(t, []string{insLeak.Key(), upsLeak.Key()}, []string{vDesc[0].Statement, vDesc[1].Statement})

	vAllowed := CheckRestrictedSelectColumns(reg.Defined(), []RestrictedColumnRule{{
		Relation:          "public.items",
		Column:            "secret_hash",
		AllowedStatements: []string{"public.items.ins_leak", "public.items.ups_leak"},
	}})
	require.Empty(t, vAllowed)
}
