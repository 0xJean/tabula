//go:build integration

package pgxdriver_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
)

func TestCopyFromUnquotedNonASCIITable(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var enc string
	require.NoError(t, pool.QueryRow(ctx, "SHOW server_encoding").Scan(&enc))
	require.Equal(t, "UTF8", enc)

	schema := fmt.Sprintf("copyfold_%d", time.Now().UnixNano())
	_, err = pool.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`.Éitems (id bigint PRIMARY KEY, label text NOT NULL)`)
	require.NoError(t, err)

	type row struct {
		ID    int64  `db:"id,key"`
		Label string `db:"label"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[row, int64]{Name: schema + `.Éitems`})
	runner, err := pgxdriver.NewRunner(pool, pgxdriver.NoScopePolicy(), pgxdriver.RunnerOptions{})
	require.NoError(t, err)
	var insertErr, copyErr error
	_ = runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
		insertErr = tbl.Bind(s).Insert(ctx, &row{ID: 1, Label: "one"})
		return insertErr
	})
	_ = runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
		_, copyErr = pgxdriver.CopyFrom(ctx, s, tbl, []row{{ID: 2, Label: "two"}})
		return copyErr
	})
	require.NoError(t, insertErr)
	require.NoError(t, copyErr)
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.Éitems`).Scan(&n))
	require.Equal(t, 2, n)
}
