//go:build integration

package pgxdriver_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
	"github.com/0xJean/tabula/sqlcheck"
)

func TestAuditItem8_SavepointNestedBlocksParentSession(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	schema := fmt.Sprintf("tabula_sp_busy_%d", time.Now().UnixNano())
	_, err = pool.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`.items (id bigint PRIMARY KEY, label text NOT NULL)`)
	require.NoError(t, err)

	runner, err := pgxdriver.NewRunner(pool, pgxdriver.NoScopePolicy(), pgxdriver.RunnerOptions{})
	require.NoError(t, err)

	sentinel := errors.New("rollback child")
	err = runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
		_, err := s.Exec(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (1, 'outer')`)
		require.NoError(t, err)

		spErr := s.Savepoint(ctx, func(ctx context.Context, child *pgxdriver.Session[struct{}]) error {
			_, parentErr := s.Exec(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (2, 'parent-during-child')`)
			require.ErrorIs(t, parentErr, tabula.ErrSessionBusy)

			_, childErr := child.Exec(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (3, 'child-rolled-back')`)
			require.NoError(t, childErr)
			return sentinel
		})
		require.ErrorIs(t, spErr, sentinel)

		_, err = s.Exec(ctx, `INSERT INTO `+schema+`.items (id, label) VALUES (4, 'after-child')`)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.items`).Scan(&count))
	require.Equal(t, 2, count)
}

func TestAuditItem10_UpsertTypeErrorCaughtFromTableDefinition(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	schema := fmt.Sprintf("tabula_upsert_chk_%d", time.Now().UnixNano())
	_, err = pool.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`.items (id bigint PRIMARY KEY, code integer NOT NULL)`)
	require.NoError(t, err)

	type mismatchRow struct {
		ID   int64  `db:"id,key"`
		Code string `db:"code"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[mismatchRow, int64]{Name: schema + ".items"})
	plan := tbl.DefineUpsert("upsert_code", tabula.UpsertSpec{
		Conflict:  []string{"id"},
		Update:    []string{"code"},
		Returning: []string{"id", "code"},
	})

	verifier := pgxdriver.SQLVerifier(pool)
	planFailures, err := sqlcheck.VerifyStatementsUsing(ctx, verifier, []tabula.Definition{plan.Definition()}, "")
	require.NoError(t, err)
	require.NotEmpty(t, planFailures)

	tblFailures, err := sqlcheck.VerifyStatementsUsing(ctx, verifier, reg.Defined(), "")
	require.NoError(t, err)
	require.NotEmpty(t, tblFailures)
}

func TestAuditItem11_PKOnlyTableVerifyAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	schema := fmt.Sprintf("tabula_pkonly_%d", time.Now().UnixNano())
	_, err = pool.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`.tags (id bigint PRIMARY KEY)`)
	require.NoError(t, err)

	type tag struct {
		ID int64 `db:"id,key"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[tag, int64]{Name: schema + ".tags"})

	verifier := pgxdriver.SQLVerifier(pool)
	failures, err := sqlcheck.VerifyStatementsUsing(ctx, verifier, reg.Defined(), "")
	require.NoError(t, err)
	require.Empty(t, failures)

	runner, err := pgxdriver.NewRunner(pool, pgxdriver.NoScopePolicy(), pgxdriver.RunnerOptions{})
	require.NoError(t, err)
	require.NoError(t, runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
		r := tbl.Bind(s)
		require.NoError(t, r.Insert(ctx, &tag{ID: 7}))
		got, err := r.Get(ctx, 7)
		require.NoError(t, err)
		require.Equal(t, &tag{ID: 7}, got)
		require.ErrorIs(t, r.Save(ctx, tag{ID: 7}), tabula.ErrOperationDenied)
		return nil
	}))
}

func TestAuditItem12_CopyFromQuotedAndNonASCIIIdentifiers(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	schema := fmt.Sprintf("tabula_quoted_%d", time.Now().UnixNano())
	_, err = pool.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`."Z Items" (id bigint PRIMARY KEY, "Z Title" text NOT NULL, "order" text NOT NULL)`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`."z.dots" (id bigint PRIMARY KEY, "a""b" text NOT NULL)`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `CREATE TABLE `+schema+`.Éitems (id bigint PRIMARY KEY, label text NOT NULL)`)
	require.NoError(t, err)

	type zItem struct {
		ID    int64  `db:"id,key"`
		Title string `db:"\"Z Title\""`
		Order string `db:"\"order\""`
	}
	type zDot struct {
		ID  int64  `db:"id,key"`
		Val string `db:"\"a\"\"b\""`
	}
	type foldedItem struct {
		ID    int64  `db:"id,key"`
		Label string `db:"label"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	foldedTbl := tabula.Define(reg, tabula.TableSpec[foldedItem, int64]{Name: schema + `.Éitems`})
	zTbl := tabula.Define(reg, tabula.TableSpec[zItem, int64]{Name: schema + `."Z Items"`})
	dotTbl := tabula.Define(reg, tabula.TableSpec[zDot, int64]{Name: schema + `."z.dots"`})

	failures, err := sqlcheck.VerifySchema(ctx, db, reg.Defined(), sqlcheck.DefaultTypeFamilies())
	require.NoError(t, err)
	require.Empty(t, failures)

	runner, err := pgxdriver.NewRunner(pool, pgxdriver.NoScopePolicy(), pgxdriver.RunnerOptions{})
	require.NoError(t, err)
	require.NoError(t, runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
		require.NoError(t, zTbl.Bind(s).Insert(ctx, &zItem{ID: 1, Title: "one", Order: "first"}))
		n, err := pgxdriver.CopyFrom(ctx, s, zTbl, []zItem{{ID: 2, Title: "two", Order: "second"}})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		got, err := zTbl.Bind(s).Get(ctx, 2)
		require.NoError(t, err)
		require.Equal(t, &zItem{ID: 2, Title: "two", Order: "second"}, got)

		n, err = pgxdriver.CopyFrom(ctx, s, dotTbl, []zDot{{ID: 10, Val: "quoted"}})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		gotDot, err := dotTbl.Bind(s).Get(ctx, 10)
		require.NoError(t, err)
		require.Equal(t, &zDot{ID: 10, Val: "quoted"}, gotDot)

		n, err = pgxdriver.CopyFrom(ctx, s, foldedTbl, []foldedItem{{ID: 20, Label: "folded"}})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		gotFolded, err := foldedTbl.Bind(s).Get(ctx, 20)
		require.NoError(t, err)
		require.Equal(t, &foldedItem{ID: 20, Label: "folded"}, gotFolded)
		return nil
	}))
}
