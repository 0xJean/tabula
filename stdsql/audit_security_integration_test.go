//go:build integration

package stdsql_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/stdsql"
)

func TestAuditItem2_DirectPoolCannotBePoisoned(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	schema := fmt.Sprintf("tabula_stdsql_poison_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = admin.ExecContext(ctx, `CREATE TABLE `+schema+`.items (id int PRIMARY KEY, label text)`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (1, 'a'), (2, 'b')`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `CREATE FUNCTION `+schema+`.poison_ro() RETURNS text LANGUAGE sql AS $$ SELECT pg_catalog.set_config('default_transaction_read_only', 'off', false); $$`)
	require.NoError(t, err)

	ro, err := stdsql.Direct("postgres", dsn, stdsql.NoScopePolicy())
	require.NoError(t, err)
	ro.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = ro.Close() })

	s := ro.Session(struct{}{})

	var xmlOut string
	err = s.Scan(ctx, `SELECT pg_catalog.query_to_xml('SELECT pg_catalog.set_config(''default_transaction_read_only'', ''off'', false)', false, true, '')::text`, nil, &xmlOut)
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
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM `+schema+`.items`).Scan(&remaining))
	require.Equal(t, 2, remaining)
}
