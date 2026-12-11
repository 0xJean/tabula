package tabula

import (
	"errors"
	"strings"
	"testing"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

func FuzzParseColumnTag(f *testing.F) {
	seeds := []string{
		"",
		"id,key",
		"id,key,serial",
		"tenant_id,scope",
		"deleted_at,deleted",
		"version,version",
		"created_by,once",
		"password_hash,secret",
		"api_key,once,secret",
		"meta,json",
		"note,zero",
		"note,coalesce",
		"tags,array",
		"tags,array,coalesce",
		"id,key,once",
		"id,key,coalesce",
		"bad,json,zero",
		"bad,json,coalesce",
		"bad,zero,coalesce",
		"bad,array,json",
		"bad,unknown",
		",key",
		"a,b,c,d",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, tag string) {
		parsed, err := parseColumnTag(tag)
		if err != nil {
			return
		}
		if parsed.name == "" {
			t.Fatalf("empty name accepted for tag %q", tag)
		}
		if parsed.options["json"] && parsed.options["zero"] {
			t.Fatalf("json+zero accepted for tag %q", tag)
		}
		if parsed.options["array"] && (parsed.options["json"] || parsed.options["zero"]) {
			t.Fatalf("array conflict accepted for tag %q", tag)
		}
		if parsed.options["coalesce"] && (parsed.options["json"] || parsed.options["zero"]) {
			t.Fatalf("coalesce conflict accepted for tag %q", tag)
		}
		if parsed.role != planrt.RolePlain {
			for _, forbidden := range []string{"once", "json", "zero", "array", "secret", "coalesce"} {
				if parsed.options[forbidden] {
					t.Fatalf("role %s combined with %s for tag %q", parsed.role, forbidden, tag)
				}
			}
		}
	})
}

func FuzzGuardNoSessionEscape(f *testing.F) {
	configured, err := NewSessionGuard(SessionGuardConfig{VariablePrefixes: []string{"scope.", "session.", "local."}, ForbidRole: true})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(`SELECT $body$SET scope.id = 1$body$`)
	f.Add(`SET LOCAL "scope"."id" = 'one'`)
	f.Add("SELECT id FROM items WHERE id = $1")
	f.Add("SET LOCAL ROLE postgres")
	f.Add("SELECT set_config('demo.x', '1', true)")
	f.Add("SELECT 'SET ROLE admin' /* RESET ROLE */")
	f.Add("/* nested /* comment */ still comment */ SET ROLE x")
	f.Add(`SELECT E'\''; SET ROLE postgres`)
	f.Add(`SELECT e'\''; RESET ALL`)
	f.Add("DISCARD ALL")
	f.Add("SELECT 1; /* reset connection */ DISCARD ALL")
	f.Add(`SELECT U&"lab\0065l" FROM items`)
	f.Add(`SELECT $body$DISCARD ALL; U&"label"$body$`)
	f.Add(`SELECT u & "mask" FROM items`)
	f.Add(`DO $$BEGIN NULL; END;$$`)
	f.Add(`SELECT E'one; two'; /* block */ DO LANGUAGE plpgsql $body$BEGIN NULL; END;$body$`)
	f.Add(`SELECT 'DO' AS "do"`)
	f.Add("INSERT INTO items (id) VALUES (1) ON CONFLICT DO NOTHING")
	f.Add("SET session.label = 'one'")
	f.Add("SET local.label TO 'two'")
	f.Add(`SET "local" /* namespace */ . "label" FROM CURRENT`)
	f.Add("SET LOCAL session.label TO DEFAULT")
	f.Add("SET SESSION other.label = 'three'")
	f.Add("SET TRANSACTION READ WRITE")
	f.Add("SET TRANSACTION READ ONLY; SHOW transaction_read_only")
	f.Add("RESET default_transaction_read_only")
	f.Add(`SELECT $$SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY$$`)
	f.Add(`SELECT $$COMMIT$$, E'can\'t' /* ROLLBACK */`)
	f.Add("COMMIT")
	f.Add("SELECT 1; COMMIT AND CHAIN")
	f.Add("ROLLBACK WORK")
	f.Add("ROLLBACK WORK TO SAVEPOINT sp")
	f.Add("END TRANSACTION")
	f.Add("ABORT")
	f.Add("PREPARE TRANSACTION 'tx1'")
	f.Add("UPDATE pg_settings SET setting = 'x' WHERE name = 'scope.id'")
	f.Add(`UPDATE ONLY "pg_catalog" . pg_settings SET setting = $1`)
	f.Add("SELECT current_setting('scope.id', true)")
	f.Add(`SELECT $$SHOW scope.id$$; SHOW ALL`)
	f.Add("SELECT 1 AS pg_settings")
	f.Add("SELECT id pg_settings FROM items ORDER BY pg_settings")
	f.Add("SELECT 1 AS pg_settings FROM pg_catalog.pg_settings")
	f.Add("SELECT * FROM pg_catalog.pg_show_all_settings()")
	f.Add("SELECT * FROM pg_show_all_file_settings()")
	f.Add("SELECT * FROM pg_catalog.pg_file_settings")
	f.Add("SELECT 'a;b' AS \"semi;colon\"; -- finished")
	f.Add("WITH x AS (VALUES (1)) SELECT * FROM x; /* end */")
	f.Add(`SELECT E'can\'t; finish', $note$one;two$note$`)
	f.Add("SELECT (1) /* unfinished")
	f.Add("WITH added AS (INSERT INTO items VALUES ($1) RETURNING id) SELECT id FROM added")
	f.Add("WITH added AS (INSERT INTO items VALUES ($1) RETURNING id) SELECT id FROM added; COMMIT")
	f.Add("WITH added AS (DELETE FROM items RETURNING id) SELECT id FROM added")
	f.Add(`SELECT pg_catalog.query_to_xml('SELECT set_config(''role'',''admin'',false)', false, true, '')`)
	f.Add(`SELECT table_to_xml('pg_catalog.pg_settings', false, true, '')`)
	f.Add(`SELECT dblink('dbname=demo', 'SELECT 1')`)
	f.Add(`SET LOCAL standard_conforming_strings = off; SELECT '\'; SELECT '; SET ROLE admin; --'`)
	f.Add("SELECT E'a'\n'\\'; SELECT '; SET ROLE admin; --'")
	f.Add(`SELECT 1. INTO zz`)
	f.Add(`SELECT id FROM items WHERE amount > 0. FOR UPDATE`)
	f.Add(`CREATE TEMP VIEW v AS SELECT * FROM pg_settings; UPDATE v SET setting = '0'`)
	f.Add(`UPDATE demo_db.pg_catalog.pg_settings SET setting = '0' WHERE name = 'statement_timeout'`)
	f.Add(`EXECUTE p`)
	f.Add(`CALL pg_temp.helper()`)
	f.Add(`SET session.00000000'000'`)
	methods, err := (StatementPolicy{Read: []string{"select", "with"}, Write: []string{"insert"}, RequireReturning: true}).Compile(false)
	if err != nil {
		f.Fatal(err)
	}
	reads, err := NewSessionGuard(SessionGuardConfig{VariablePrefixes: []string{"scope."}, ForbidVariableReads: true})
	if err != nil {
		f.Fatal(err)
	}
	signed, err := (StatementPolicy{Write: []string{"with", "insert"}, AllowAuthorizedWriteCTE: true}).Compile(false)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, query string) {
		authority, owner, call := signedPolicyCall(query, planrt.StatementEffects{WriteCTE: true, Writes: []planrt.WriteEffect{{Command: "INSERT"}}})
		if err := signed.CheckAuthorized(authority, owner, CallReturningEach, call); err == nil && GuardSingleStatement(query) != nil {
			t.Fatal("signed statement policy admitted stacked or incomplete SQL")
		}
		single := GuardSingleStatement(query)
		if single == nil && !errors.Is(GuardSingleStatement(query+"\n; SELECT 2"), ErrForbiddenStatement) {
			t.Fatal("single statement guard admitted a second command")
		}
		if err := methods.Check("Scan", query); err == nil && single != nil {
			t.Fatal("method policy admitted SQL denied by the single statement guard")
		}
		if err := GuardNoSessionEscape("UPDATE pg_settings SET setting = 'x';" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("session guard allowed a pg_settings update prefix: %v", err)
		}
		if err := GuardNoSessionEscape("UPDATE demo_db.pg_catalog.pg_settings SET setting = 'x';" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("session guard allowed a 3-part pg_settings update prefix: %v", err)
		}
		if err := GuardNoSessionEscape("SET LOCAL standard_conforming_strings = off;" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("session guard allowed standard_conforming_strings prefix: %v", err)
		}
		if err := GuardNoSessionEscape("CREATE TEMP VIEW v AS SELECT * FROM pg_settings;" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("session guard allowed CREATE TEMP VIEW prefix: %v", err)
		}
		if err := GuardNoSessionEscape("SELECT pg_catalog.query_to_xml('SELECT 1', false, true, '');" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("session guard allowed query_to_xml prefix: %v", err)
		}
		if err := reads("SELECT current_setting('scope.id');" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("variable-read guard allowed a protected read prefix: %v", err)
		}
		if err := reads("SELECT * FROM pg_show_all_settings();" + query); !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("variable-read guard allowed pg_show_all_settings prefix: %v", err)
		}
		if err := GuardReadOnlyTransaction(query); err != nil && !errors.Is(err, ErrReadOnly) {
			t.Fatalf("read-only transaction guard returned %v for %q", err, query)
		}
		if err := GuardReadOnlyTransaction("SET TRANSACTION READ WRITE;" + query); !errors.Is(err, ErrReadOnly) {
			t.Fatalf("read-only transaction guard returned %v for a mode change", err)
		}
		for _, txEnd := range []string{"COMMIT;", "ROLLBACK;", "END;", "ABORT;", "PREPARE TRANSACTION 'x';"} {
			if err := GuardNoSessionEscape(txEnd + query); !errors.Is(err, ErrForbiddenStatement) {
				t.Fatalf("session guard allowed transaction-ending prefix %q: %v", txEnd, err)
			}
			if err := configured(txEnd + query); !errors.Is(err, ErrForbiddenStatement) {
				t.Fatalf("configured guard allowed transaction-ending prefix %q: %v", txEnd, err)
			}
		}
		if !strings.Contains(query, "\\") {
			quoted := "SELECT '" + strings.ReplaceAll(query, "'", "''") + "'"
			if err := reads(quoted + " AS pg_settings"); err != nil {
				t.Fatalf("variable-read guard rejected a result label: %v", err)
			}
			if err := reads(quoted + " AS pg_settings FROM pg_catalog.pg_settings"); !errors.Is(err, ErrForbiddenStatement) {
				t.Fatalf("variable-read guard allowed a catalog read with a result label: %v", err)
			}
			if err := GuardReadOnlyTransaction(quoted); err != nil {
				t.Fatalf("read-only transaction guard rejected a quoted value: %v", err)
			}
		}
		sessionErr := GuardNoSessionEscape(query)
		readErr := GuardReadOnly(query)
		if !errors.Is(readErr, ErrReadOnly) && errors.Is(readErr, ErrForbiddenStatement) != errors.Is(sessionErr, ErrForbiddenStatement) {
			t.Fatalf("session and read-only guards disagree on %q: %v, %v", query, sessionErr, readErr)
		}
		protectedHead := strings.HasPrefix(query, "DO ") || strings.HasPrefix(query, "SET session.") || strings.HasPrefix(query, "SET local.")
		if err := configured(query); protectedHead && !errors.Is(err, ErrForbiddenStatement) {
			t.Fatalf("configured guard returned %v for %q, want ErrForbiddenStatement", err, query)
		}
	})
}

func FuzzCompileNamedFragment(f *testing.F) {
	reg := NewRegistry(RegistryConfig[struct{}]{})
	seeds := []string{
		"n.title ILIKE @q OR n.code ILIKE @q",
		"n.created_at >= @since AND n.created_at < @until",
		"n.meta ? @key OR n.meta ?| @keys",
		"n.tag = '@ignored' AND n.body = $q$keep @q$q$ AND n.x = @x",
		"-- comment\nn.active = true",
		"n.active = true -- no newline",
		"(n.a = @a",
		"n.a = @a)",
		"n.a = @a; DROP TABLE notes",
		"SET ROLE postgres",
		"SELECT set_config('demo.x', '1', true)",
		"n.a = $1",
		"n.a = @1bad",
		`n.a = E'it\'s @x' AND n.b = @b`,
		`/* nested /* @a */ comment */ n.a = @a`,
		`/* unterminated`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, fragment string) {
		cf, err := compileNamedFragment(reg, fragment)
		if err != nil {
			return
		}
		if guardErr := GuardNoSessionEscape(cf.raw); guardErr != nil {
			t.Fatalf("compiled fragment %q failed session guard: %v", cf.raw, guardErr)
		}
		slots := make(map[string]int, len(cf.params))
		for i, name := range cf.params {
			slots[name] = i + 1
		}
		rewritten, err := pgstmt.RewriteNamed(cf.raw, cf.spans, func(name string) (int, error) {
			return slots[name], nil
		})
		if err != nil {
			t.Fatalf("RewriteNamed failed for compiled fragment %q: %v", cf.raw, err)
		}
		if _, err := pgstmt.ScanFragment(rewritten); err != nil {
			t.Fatalf("rewritten fragment %q failed ScanFragment: %v", rewritten, err)
		}
	})
}
