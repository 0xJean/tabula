//go:build integration

package pgxdriver_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
)

type rewriteToWrite struct{}

func (rewriteToWrite) RewriteQuery(_ context.Context, _ *pgx.Conn, _ string, _ []any) (string, []any, error) {
	return "SELECT 2", nil, nil
}

func TestAuditItem2_DirectPoolCannotBePoisoned(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	schema := fmt.Sprintf("tabula_direct_poison_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = admin.Exec(ctx, `CREATE TABLE `+schema+`.items (id int PRIMARY KEY, label text)`)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (1, 'a'), (2, 'b')`)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, `CREATE FUNCTION `+schema+`.poison_ro() RETURNS text LANGUAGE sql AS $$ SELECT pg_catalog.set_config('default_transaction_read_only', 'off', false); $$`)
	require.NoError(t, err)

	ro, err := pgxdriver.Direct(ctx, dsn, pgxdriver.NoScopePolicy(), func(cfg *pgxpool.Config) {
		cfg.MaxConns = 1
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ro.Close() })

	s := ro.Session(struct{}{})

	var xmlOut string
	err = s.Scan(ctx, `SELECT pg_catalog.query_to_xml('SELECT pg_catalog.set_config(''default_transaction_read_only'', ''off'', false)', false, true, '')::text`, nil, &xmlOut)
	require.ErrorIs(t, err, tabula.ErrForbiddenStatement)

	var v int
	err = s.Scan(ctx, `SELECT 1`, []any{rewriteToWrite{}}, &v)
	require.ErrorIs(t, err, tabula.ErrForbiddenStatement)

	var poisonOut string
	require.NoError(t, s.Scan(ctx, `SELECT `+schema+`.poison_ro()`, nil, &poisonOut))

	var defaultRO string
	require.NoError(t, s.Scan(ctx, `SELECT current_setting('default_transaction_read_only')`, nil, &defaultRO))
	require.Equal(t, "on", defaultRO)

	var deleted int
	err = s.Scan(ctx, `WITH d AS (DELETE FROM `+schema+`.items RETURNING id) SELECT count(*) FROM d`, nil, &deleted)
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	require.Equal(t, "25006", tabula.SQLState(err))

	var remaining int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.items`).Scan(&remaining))
	require.Equal(t, 2, remaining)
}

func TestAuditItems1_3_5_RunnerGuardsAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	var dbName string
	require.NoError(t, pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName))

	runner, err := pgxdriver.NewRunner(pool, pgxdriver.ScopePolicy[string]{
		ManagedVars: []string{"demo.scope"},
		ScopeVars:   func(s string) map[string]string { return map[string]string{"demo.scope": s} },
	}, pgxdriver.RunnerOptions{
		Timeouts: pgxdriver.Timeouts{Statement: 5 * time.Second},
	})
	require.NoError(t, err)

	err = runner.Within(ctx, "north", func(ctx context.Context, s *pgxdriver.Session[string]) error {
		for _, q := range []string{
			`SELECT pg_catalog.query_to_xml('SELECT pg_catalog.set_config(''demo.scope'', ''south'', true)', false, true, '')`,
			`SET LOCAL standard_conforming_strings = off; SELECT '\'; SELECT '; SET LOCAL demo.scope = 'south'; --'`,
			"SELECT E'a'\n'\\'; SELECT '; SET LOCAL demo.scope = 'south'; --'",
			`CREATE TEMP VIEW v AS SELECT * FROM pg_settings; UPDATE v SET setting = '0' WHERE name = 'statement_timeout'`,
			`UPDATE ` + dbName + `.pg_catalog.pg_settings SET setting = '0' WHERE name = 'statement_timeout'`,
		} {
			_, execErr := s.Exec(ctx, q)
			require.ErrorIs(t, execErr, tabula.ErrForbiddenStatement, q)
		}
		var scopeVal, timeoutVal string
		require.NoError(t, s.Scan(ctx, `SELECT current_setting('demo.scope'), current_setting('statement_timeout')`, nil, &scopeVal, &timeoutVal))
		require.Equal(t, "north", scopeVal)
		require.Equal(t, "5s", timeoutVal)
		return nil
	})
	require.NoError(t, err)
}
