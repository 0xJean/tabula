//go:build integration

package pgxdriver_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
	"github.com/0xJean/tabula/sqlcheck"
)

type countingCopyTx struct {
	pgx.Tx
	lookups int
}

func (tx *countingCopyTx) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if strings.Contains(query, "pg_catalog.parse_ident") {
		tx.lookups++
	}
	return tx.Tx.Query(ctx, query, args...)
}

func checkCopyIdentifierLookups(t *testing.T, pool *pgxpool.Pool, encoding string) {
	t.Helper()
	ctx := t.Context()
	type item struct {
		ID int64 `db:"id,key"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	plain := tabula.Define(reg, tabula.TableSpec[item, int64]{Name: "Entries"})
	first := tabula.Define(reg, tabula.TableSpec[item, int64]{Name: "ÉItems"})
	second := tabula.Define(reg, tabula.TableSpec[item, int64]{Name: "éNotes"})
	for range 2 {
		func() {
			tx, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx)
			counted := &countingCopyTx{Tx: tx}
			session := pgxdriver.NewSession(counted, struct{}{}, pgxdriver.NoScopePolicy())
			_, err = tx.Exec(ctx, "CREATE TEMP TABLE entries (id bigint); CREATE TEMP TABLE Éitems (id bigint); CREATE TEMP TABLE énotes (id bigint)")
			require.NoError(t, err)
			for i, tbl := range []*tabula.Table[item, int64, struct{}]{plain, first, second, first, second} {
				n, err := pgxdriver.CopyFrom(ctx, session, tbl, []item{{ID: 1}})
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				want := 0
				if encoding != "UTF8" {
					want = min(i, 2)
				}
				require.Equal(t, want, counted.lookups, "after COPY %s", tbl.Name())
			}
		}()
	}
}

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

func TestAuditItem12_CopyFromQuotedTableAndColumns(t *testing.T) {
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

	type zItem struct {
		ID    int64  `db:"id,key"`
		Title string `db:"\"Z Title\""`
		Order string `db:"\"order\""`
	}
	type zDot struct {
		ID  int64  `db:"id,key"`
		Val string `db:"\"a\"\"b\""`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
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
		return nil
	}))
}

func TestCopyFromFoldsUnquotedNonASCIIIdentifiersLikeTheServer(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	type foldedItem struct {
		ID    int64  `db:"id,key"`
		Label string `db:"ÉLabel"`
	}
	for _, encoding := range []string{"UTF8", "LATIN1"} {
		t.Run(encoding, func(t *testing.T) {
			locale := "C"
			folds := encoding == "LATIN1" && os.Getenv("TABULA_TEST_LATIN1_LOCALE") != ""
			switch {
			case folds:
				locale = os.Getenv("TABULA_TEST_LATIN1_LOCALE")
			case encoding == "LATIN1":
				err := admin.QueryRow(ctx, `SELECT collcollate FROM pg_catalog.pg_collation
WHERE collencoding = pg_catalog.pg_char_to_encoding($1) AND collcollate NOT IN ('C', 'POSIX') ORDER BY collcollate LIMIT 1`, encoding).Scan(&locale)
				if !errors.Is(err, pgx.ErrNoRows) {
					require.NoError(t, err)
				}
			}
			database := fmt.Sprintf("tabula_fold_%d", time.Now().UnixNano())
			_, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s ENCODING '%s' LC_COLLATE '%s' LC_CTYPE '%s' TEMPLATE template0`, database, encoding, locale, locale))
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := admin.Exec(context.Background(), `DROP DATABASE `+database+` WITH (FORCE)`)
				require.NoError(t, err)
			})
			cfg, err := pgxpool.ParseConfig(dsn)
			require.NoError(t, err)
			cfg.ConnConfig.Database = database
			cfg.ConnConfig.RuntimeParams["client_encoding"] = "UTF8"
			cfg.MaxConns = 1
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			checkCopyIdentifierLookups(t, pool, encoding)
			_, err = pool.Exec(ctx, `CREATE TABLE Éitems (id bigint PRIMARY KEY, Élabel text NOT NULL)`)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `CREATE TEMP TABLE text (id integer)`)
			require.NoError(t, err)
			var folded string
			require.NoError(t, pool.QueryRow(ctx, `SELECT relname FROM pg_catalog.pg_class WHERE oid = 'Éitems'::pg_catalog.regclass`).Scan(&folded))
			t.Logf("locale %s stores Éitems as %s", locale, folded)
			if folds {
				require.Equal(t, "éitems", folded)
			}

			reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
			tbl := tabula.Define(reg, tabula.TableSpec[foldedItem, int64]{Name: `ÉItems`})
			trace := &pgxTraceRec{}
			runner, err := pgxdriver.NewRunner(pool, pgxdriver.NoScopePolicy(), pgxdriver.RunnerOptions{Tracer: trace})
			require.NoError(t, err)
			require.NoError(t, runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
				require.NoError(t, tbl.Bind(s).Insert(ctx, &foldedItem{ID: 1, Label: "inserted"}))
				n, err := pgxdriver.CopyFrom(ctx, s, tbl, []foldedItem{{ID: 2, Label: "copied"}})
				require.NoError(t, err)
				require.Equal(t, int64(1), n)
				got, err := tbl.Bind(s).Get(ctx, 2)
				require.NoError(t, err)
				require.Equal(t, &foldedItem{ID: 2, Label: "copied"}, got)
				return nil
			}))

			err = runner.Within(ctx, struct{}{}, func(ctx context.Context, s *pgxdriver.Session[struct{}]) error {
				require.Error(t, tbl.Bind(s).Insert(ctx, &foldedItem{ID: 1, Label: "again"}))
				_, err := pgxdriver.CopyFrom(ctx, s, tbl, []foldedItem{{ID: 3, Label: "aborted"}})
				return err
			})
			require.Equal(t, "25P02", tabula.SQLState(err))
			require.True(t, slices.ContainsFunc(trace.snapshot(), func(event pgxTraceEvent) bool {
				return event.info.Action == "copy" && tabula.SQLState(event.err) == "25P02"
			}))
		})
	}
}
