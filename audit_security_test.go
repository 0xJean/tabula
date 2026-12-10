package tabula

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditItem1_SessionGuardDynamicSQLFunctions(t *testing.T) {
	scoped, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes:           []string{"demo."},
		ForbidRole:                 true,
		ForbidSessionAuthorization: true,
		ForbidSetConfig:            true,
	})
	require.NoError(t, err)
	strictReads, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes:    []string{"demo."},
		ForbidVariableReads: true,
	})
	require.NoError(t, err)

	blocked := []string{
		`SELECT pg_catalog.query_to_xml('SELECT pg_catalog.set_config(''role'', ''scope_admin'', false)', false, true, '')`,
		`SELECT query_to_xml_and_xmlschema('SELECT 1', false, true, '')`,
		`SELECT query_to_xmlschema('SELECT 1', false, true, '')`,
		`SELECT cursor_to_xml('c', 1, false, true, '')`,
		`SELECT cursor_to_xmlschema('c', false, true, '')`,
		`SELECT table_to_xml('pg_catalog.pg_settings', false, true, '')`,
		`SELECT table_to_xmlschema('pg_catalog.pg_settings', false, true, '')`,
		`SELECT table_to_xml_and_xmlschema('pg_catalog.pg_settings', false, true, '')`,
		`SELECT schema_to_xml('pg_catalog', false, true, '')`,
		`SELECT schema_to_xmlschema('pg_catalog', false, true, '')`,
		`SELECT schema_to_xml_and_xmlschema('pg_catalog', false, true, '')`,
		`SELECT database_to_xml(false, true, '')`,
		`SELECT database_to_xmlschema(false, true, '')`,
		`SELECT database_to_xml_and_xmlschema(false, true, '')`,
		`SELECT dblink('dbname=demo', 'SELECT 1')`,
		`SELECT dblink_exec('dbname=demo', 'SELECT 1')`,
		`SELECT dblink_send_query('conn', 'SELECT 1')`,
		`SELECT dblink_open('conn', 'cur', 'SELECT 1')`,
		`SELECT dblink_connect('conn', 'dbname=demo')`,
		`SELECT dblink_connect_u('conn', 'dbname=demo')`,
		`EXECUTE prep_stmt`,
		`SELECT 1; EXECUTE prep_stmt`,
		`CALL pg_temp.helper()`,
	}
	guards := map[string]func(string) error{
		"default":      GuardNoSessionEscape,
		"scoped":       scoped,
		"strict_reads": strictReads,
		"read_only_tx": GuardReadOnlyTransaction,
	}
	for _, q := range blocked {
		for name, g := range guards {
			require.ErrorIs(t, g(q), ErrForbiddenStatement, "%s: %s", name, q)
		}
	}
	require.ErrorIs(t, GuardReadOnly(`SELECT pg_catalog.query_to_xml('SELECT pg_catalog.set_config(''default_transaction_read_only'', ''off'', false)', false, true, '')`), ErrForbiddenStatement)

	for _, ok := range []string{
		`SELECT query_to_xml FROM items`,
		`SELECT 'query_to_xml(''SELECT 1'', false, true, '''')'`,
	} {
		require.NoError(t, GuardNoSessionEscape(ok), ok)
		require.NoError(t, scoped(ok), ok)
	}
}

func TestAuditItem3_StandardConformingStringsAndBackslashQuote(t *testing.T) {
	scoped, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes: []string{"demo."},
		ForbidRole:       true,
	})
	require.NoError(t, err)

	blocked := []string{
		`SET LOCAL standard_conforming_strings = off`,
		`SET SESSION standard_conforming_strings TO off`,
		`SET standard_conforming_strings = off`,
		`RESET standard_conforming_strings`,
		`SET LOCAL backslash_quote = on`,
		`SET backslash_quote = safe_encoding`,
		`RESET backslash_quote`,
		`SELECT set_config('standard_conforming_strings', 'off', true)`,
		`SELECT pg_catalog.set_config('backslash_quote', 'on', true)`,
		`SELECT '\'; SELECT '; SET ROLE scope_admin; --'`,
		`SELECT 'foo\'bar'`,
		"SELECT E'a'\n'\\'; SELECT '; SET TRANSACTION READ WRITE; --'",
		"SELECT E'a' -- comment\n'\\'; SELECT '; RESET ALL; --'",
		"SELECT E'a' /* multi\nline */ '\\'; SELECT '; COMMIT; --'",
	}
	for _, q := range blocked {
		for name, g := range map[string]func(string) error{
			"default":      GuardNoSessionEscape,
			"scoped":       scoped,
			"read_only_tx": GuardReadOnlyTransaction,
		} {
			if name != "read_only_tx" || q != "SELECT E'a'\n'\\'; SELECT '; SET TRANSACTION READ WRITE; --'" {
				if name != "read_only_tx" && q == "SELECT E'a'\n'\\'; SELECT '; SET TRANSACTION READ WRITE; --'" {
					continue
				}
			}
			require.ErrorIs(t, g(q), ErrForbiddenStatement, "%s: %s", name, q)
		}
	}
	require.ErrorIs(t, GuardNoSessionEscape("SELECT E'a'\n'\\'; SELECT '; SET ROLE scope_admin; --'"), ErrForbiddenStatement)
	require.ErrorIs(t, scoped("SELECT E'a'\n'\\'; SELECT '; SET ROLE scope_admin; --'"), ErrForbiddenStatement)

	allowed := []string{
		`SELECT E'can\'t'`,
		"SELECT E'a'\n'can\\'t'",
		`SELECT 'normal''quote'`,
		`SELECT 'trailing\\\\'`,
	}
	for _, q := range allowed {
		require.NoError(t, GuardNoSessionEscape(q), q)
		require.NoError(t, scoped(q), q)
		require.NoError(t, GuardReadOnlyTransaction(q), q)
	}
}

func TestAuditItem4_NumericTrailingDotAndPG16Literals(t *testing.T) {
	policy, err := (StatementPolicy{
		Read:  []string{"select"},
		Write: []string{"update"},
	}).Compile(true)
	require.NoError(t, err)

	for _, q := range []string{
		`SELECT 1. INTO zz`,
		`SELECT 0. INTO TEMP zz`,
		`SELECT 1_000. INTO zz FROM items`,
	} {
		require.ErrorIs(t, policy.Check("Scan", q), ErrForbiddenStatement, q)
		require.ErrorIs(t, policy.Check("Each", q), ErrForbiddenStatement, q)
	}

	reg := NewRegistry(RegistryConfig[struct{}]{})
	type row struct {
		ID int64 `db:"id"`
	}
	_, err = TryDefineSQL[row, NoArgs](reg, SQLSpec{
		Name: "bad_into",
		SQL:  `SELECT 1. INTO zz`,
	})
	require.Error(t, err)

	for _, q := range []string{
		`SELECT id FROM items WHERE id > 0. FOR UPDATE`,
		`SELECT id FROM items WHERE id > 0. FOR SHARE`,
		`SELECT id FROM items WHERE id > 1_000. FOR NO KEY UPDATE`,
		`SELECT id FROM items WHERE id > 1. FOR KEY SHARE`,
	} {
		cls, err := classifySQLStatement(q, sqlKindRead, false)
		require.NoError(t, err, q)
		require.NotZero(t, cls.effects&EffectRowLock, "expected EffectRowLock for %s", q)
	}

	_, err = TryDefineSQLExec[NoArgs](reg, SQLSpec{
		Name: "bad_ret",
		SQL:  `UPDATE items SET id = 1. RETURNING id`,
	})
	require.Error(t, err)

	_, err = TryDefineSQLReturning[row, NoArgs](reg, SQLSpec{
		Name: "good_ret",
		SQL:  `UPDATE items SET id = 1. RETURNING id`,
	})
	require.NoError(t, err)

	baseFP := SQLFingerprint(`SELECT 1`)
	for _, q := range []string{
		`SELECT 1.`,
		`SELECT .5`,
		`SELECT 1e5`,
		`SELECT 1.e+5`,
		`SELECT 1_000`,
		`SELECT 1_000.5_0`,
		`SELECT 0x1f`,
		`SELECT 0o77`,
		`SELECT 0b1010`,
	} {
		require.Equal(t, baseFP, SQLFingerprint(q), q)
	}
}

func TestAuditItem5_TempViewPgSettingsAndThreePartCatalog(t *testing.T) {
	scoped, err := NewSessionGuard(SessionGuardConfig{
		VariablePrefixes: []string{"statement_timeout", "demo."},
		ForbidRole:       true,
		ForbidSetConfig:  true,
	})
	require.NoError(t, err)

	blocked := []string{
		`CREATE TEMP VIEW v AS SELECT * FROM pg_settings; UPDATE v SET setting = '0' WHERE name = 'statement_timeout'`,
		`CREATE TEMPORARY VIEW v AS SELECT * FROM pg_catalog.pg_settings`,
		`CREATE OR REPLACE FUNCTION pg_temp.f() RETURNS void LANGUAGE sql AS $$ SELECT set_config('role', 'scope_admin', false) $$`,
		`ALTER ROLE current_user SET default_transaction_read_only = off`,
		`UPDATE demo_db.pg_catalog.pg_settings SET setting = '0' WHERE name = 'statement_timeout'`,
		`UPDATE ONLY demo_db.pg_catalog.pg_settings SET setting = '0' WHERE name = 'statement_timeout'`,
		`UPDATE "demo_db"."pg_catalog"."pg_settings" SET setting = '0' WHERE name = 'statement_timeout'`,
		`WITH u AS (UPDATE demo_db.pg_catalog.pg_settings SET setting = '0' RETURNING 1) SELECT * FROM u`,
	}
	for _, q := range blocked {
		for name, g := range map[string]func(string) error{
			"default":      GuardNoSessionEscape,
			"scoped":       scoped,
			"read_only_tx": GuardReadOnlyTransaction,
		} {
			require.ErrorIs(t, g(q), ErrForbiddenStatement, "%s: %s", name, q)
		}
	}
	require.NoError(t, GuardNoSessionEscape(`SELECT name, setting FROM pg_settings WHERE name = 'TimeZone'`))
	require.NoError(t, scoped(`SELECT name, setting FROM pg_settings WHERE name = 'TimeZone'`))
}

func TestAuditItem6_IdentifierValidationAndQuoting(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{})

	type okRow struct {
		ID   int64  `db:"id,key"`
		Name string `db:"name"`
	}
	for _, badTable := range []string{
		`public.items; DROP TABLE notes`,
		"public\n.items",
		"public.\"a\nDELETE FROM notes\"",
		`public.items -- comment`,
		`a.b.c`,
		`public.items extra`,
	} {
		_, err := TryDefine[okRow, int64](reg, TableSpec[okRow, int64]{Name: badTable})
		require.Error(t, err, "table name %q must be rejected", badTable)
	}

	type badTagRow struct {
		ID   int64  `db:"id,key"`
		Name string `db:"name FROM pg_shadow --"`
	}
	_, err := TryDefine[badTagRow, int64](reg, TableSpec[badTagRow, int64]{Name: "public.items"})
	require.Error(t, err)

	_, err = TryDefine[okRow, int64](reg, TableSpec[okRow, int64]{
		Name: "public.items",
		Columns: []Column[okRow]{
			Col("extra; DROP TABLE notes", func(r *okRow) any { return &r.Name }),
		},
	})
	require.Error(t, err)

	_, err = TryDefine[okRow, int64](reg, TableSpec[okRow, int64]{
		Name:  "public.items",
		Order: "id; DROP TABLE notes",
	})
	require.Error(t, err)

	type dupCaseRow struct {
		ID int64 `db:"id,key"`
		A  int64 `db:"ID"`
	}
	_, err = TryDefine[dupCaseRow, int64](reg, TableSpec[dupCaseRow, int64]{Name: "public.items"})
	require.Error(t, err)

	type badViewRow struct {
		Name string `db:"name FROM pg_shadow --"`
	}
	_, err = TryDefineView[badViewRow](reg, ViewSpec[badViewRow]{Name: "item_summary"})
	require.Error(t, err)

	type okViewRow struct {
		Name string `db:"name"`
	}
	_, err = TryDefineView[okViewRow](reg, ViewSpec[okViewRow]{Name: "bad\nDELETE FROM notes"})
	require.Error(t, err)

	type quotedRow struct {
		ID    int64  `db:"id,key"`
		Title string `db:"\"Z Title\""`
		Order string `db:"\"order\""`
	}
	tbl := Define[quotedRow, int64](reg, TableSpec[quotedRow, int64]{
		Name: `public."Z Items"`,
	})
	require.Equal(t, `public."Z Items"`, tbl.Name())
	require.Equal(t, []string{"id", `"Z Title"`, `"order"`}, tbl.InsertColumns())
	require.Contains(t, tbl.Definition().Statements["get"], `FROM public."Z Items"`)
	require.Contains(t, tbl.Definition().Statements["get"], `"Z Title"`)
	require.Contains(t, tbl.Definition().Statements["get"], `"order"`)
}
