package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/cmd/tabula/testdata/inventoryfixture"
	"github.com/0xJean/tabula/sqlcheck"
	"github.com/stretchr/testify/require"
)

func TestCheckLoginRoleCLIValidation(t *testing.T) {
	t.Setenv("TABULA_DSN", "")
	for _, args := range [][]string{
		{"check-login-role"},
		{"check-login-role", "--dsn", "postgres://localhost/db"},
		{"check-login-role", "--bad-flag"},
	} {
		require.Equal(t, 2, run(t.Context(), args, io.Discard, io.Discard))
	}
	var out bytes.Buffer
	require.Equal(t, 0, run(t.Context(), []string{"check-login-role", "-h"}, &out, &out))
	require.Contains(t, out.String(), "-member-of")
}

func TestInventoryCLIWithComposedQuerySnapshot(t *testing.T) {
	dir := t.TempDir()
	writeJSON := func(name string, value any) string {
		t.Helper()
		path := filepath.Join(dir, name)
		data, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
		return path
	}
	cfg := writeJSON("config.json", sqlcheck.InventoryConfig{Dir: "testdata/inventoryfixture", AuditSecurityCalls: true})
	var out, diag bytes.Buffer
	require.Equal(t, 0, run(t.Context(), []string{"inventory", "--config", cfg}, &out, &diag), diag.String())

	var inv sqlcheck.SQLInventory
	require.NoError(t, json.Unmarshal(out.Bytes(), &inv))
	require.Empty(t, inv.Findings)
	require.Len(t, inv.Sites, 4)
	ids := map[string]string{}
	bindings := map[string]sqlcheck.SQLBinding{}
	for _, site := range inv.Sites {
		var role string
		var binding sqlcheck.SQLBinding
		switch site.QueryKey {
		case "notes.list":
			require.Equal(t, "notes.list", site.Definition)
			role = "notes_reader"
		case "labels.list":
			require.Equal(t, "labels.list", site.Definition)
			role = "labels_reader"
		case "notes.list.recent":
			require.Equal(t, "notes.list.recent", site.Definition)
			role = "recent_reader"
		case "exists":
			require.Empty(t, site.Definition, "rows are supplied by the caller")
			role = "exists_reader"
			binding.Definition = "records"
		default:
			t.Fatalf("unexpected site %+v", site)
		}
		ids[role] = site.ID
		binding.Roles = []string{role}
		bindings[site.ID] = binding
	}
	bindPath := writeJSON("bindings.json", bindings)
	render := func(tables []tabula.Definition, views []tabula.ViewDefinition) string {
		t.Helper()
		path := filepath.Join(dir, "statements.sql")
		require.NoError(t, os.WriteFile(path, []byte(sqlcheck.RenderAllSnapshot(tables, views)), 0600))
		return path
	}
	bind := func(snapshotPath string, wantCode int) sqlcheck.RoleStatements {
		t.Helper()
		out.Reset()
		diag.Reset()
		code := run(t.Context(), []string{"inventory", "--config", cfg, "--bindings", bindPath, "--snapshot", snapshotPath}, &out, &diag)
		require.Equal(t, wantCode, code, diag.String())
		var work sqlcheck.RoleStatements
		require.NoError(t, json.Unmarshal(out.Bytes(), &work))
		return work
	}

	reg := inventoryfixture.Registry()
	tables, views := reg.Defined(), reg.DefinedViews()
	work := bind(render(tables, views), 0)
	require.Len(t, work, 4)
	for _, group := range []struct{ role, def, relation string }{
		{"notes_reader", "notes.list", "notes"},
		{"labels_reader", "labels.list", "labels"},
		{"recent_reader", "notes.list.recent", "recent_notes"},
	} {
		stmts := work[group.role]
		require.Len(t, stmts, 3)
		for i, suffix := range []string{"count", "find", "page"} {
			require.Equal(t, ids[group.role]+"/"+group.def+"/"+suffix, stmts[i].Name)
			require.Contains(t, stmts[i].SQL, "FROM "+group.relation)
		}
	}
	require.Len(t, work["exists_reader"], 1)
	require.Equal(t, ids["exists_reader"]+"/records/exists", work["exists_reader"][0].Name)

	require.Nil(t, bind(render(tables, views[:1]), 1))
	require.Contains(t, diag.String(), ids["labels_reader"])
	require.Contains(t, diag.String(), "labels.list")
	require.Nil(t, bind(render(nil, views), 1))
	require.Contains(t, diag.String(), ids["exists_reader"])
	require.Contains(t, diag.String(), "records")

	noOwner := make([]tabula.ViewDefinition, len(views))
	for i, v := range views {
		v.StatementQueries = nil
		noOwner[i] = v
	}
	require.Nil(t, bind(render(tables, noOwner), 1))
	require.Contains(t, diag.String(), "no registered variants for")
	require.Contains(t, diag.String(), "regenerate the snapshot or supply named Variants")
}

func TestCheckLoginRoleCLI_Integration(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	if dsn == "" {
		t.Skip("TABULA_TEST_DSN not set")
	}
	ctx := t.Context()
	adminDB, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminDB.Close() })

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	dbName := "tabula_cli_lr_db_" + suffix
	_, err = adminDB.ExecContext(ctx, "CREATE DATABASE "+dbName)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)") })

	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + dbName
	testDSN := u.String()

	db, err := sql.Open("postgres", testDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	schema := "tabula_cli_lr_" + suffix
	login := "tabula_cli_login_" + suffix
	worker := "tabula_cli_worker_" + suffix
	for _, q := range []string{
		"CREATE SCHEMA " + schema,
		"REVOKE CREATE ON SCHEMA " + schema + " FROM PUBLIC",
		"CREATE ROLE " + worker + " NOLOGIN",
		"CREATE ROLE " + login + " LOGIN NOINHERIT",
		"GRANT " + worker + " TO " + login,
		"REVOKE EXECUTE ON FUNCTION pg_catalog.query_to_xml(text, boolean, boolean, text) FROM PUBLIC",
		"REVOKE EXECUTE ON FUNCTION pg_catalog.query_to_xmlschema(text, boolean, boolean, text) FROM PUBLIC",
		"REVOKE EXECUTE ON FUNCTION pg_catalog.query_to_xml_and_xmlschema(text, boolean, boolean, text) FROM PUBLIC",
		"REVOKE EXECUTE ON FUNCTION pg_catalog.cursor_to_xml(refcursor, integer, boolean, boolean, text) FROM PUBLIC",
		"REVOKE EXECUTE ON FUNCTION pg_catalog.cursor_to_xmlschema(refcursor, boolean, boolean, text) FROM PUBLIC",
	} {
		_, err := db.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_, _ = adminDB.Exec("DROP ROLE IF EXISTS " + login)
		_, _ = adminDB.Exec("DROP ROLE IF EXISTS " + worker)
	})

	var out, diag bytes.Buffer
	code := run(ctx, []string{"check-login-role", "--dsn", testDSN, "--role", login, "--member-of", worker, "--schemas", schema}, &out, &diag)
	require.Equal(t, 0, code, diag.String())
	require.Contains(t, out.String(), "passed hygiene checks")

	out.Reset()
	diag.Reset()
	code = run(ctx, []string{"check-login-role", "--dsn", testDSN, "--role", login, "--member-of", "other_role", "--schemas", schema}, &out, &diag)
	require.Equal(t, 1, code)
	require.Contains(t, diag.String(), "login role violations found")
}
