//go:build integration

package pgxdriver_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
)

type recordingTx struct {
	pgx.Tx
	queries []string
}

func (tx *recordingTx) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	tx.queries = append(tx.queries, query)
	return tx.Tx.Query(ctx, query, args...)
}

func (tx *recordingTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	tx.queries = append(tx.queries, query)
	return tx.Tx.QueryRow(ctx, query, args...)
}

func (tx *recordingTx) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	tx.queries = append(tx.queries, query)
	return tx.Tx.Exec(ctx, query, args...)
}

func TestCopyFromNonASCIIIdentifiers(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn, "TABULA_TEST_DSN is required for integration tests")
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	var version int
	require.NoError(t, admin.QueryRow(ctx, "SELECT pg_catalog.current_setting('server_version_num')::int").Scan(&version))

	type item struct {
		ID    int64  `db:"id,key"`
		Label string `db:"ÉLabel"`
	}
	type note struct {
		ID    int64  `db:"id,key"`
		Label string `db:"\"ÉLabel\""`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	items := tabula.Define(reg, tabula.TableSpec[item, int64]{Name: "ÉItems"})
	notes := tabula.Define(reg, tabula.TableSpec[note, int64]{Name: `public."ÉNotes"`})

	for _, encoding := range []string{"UTF8", "LATIN1"} {
		locale := "C"
		if env := os.Getenv("TABULA_TEST_LATIN1_LOCALE"); encoding == "LATIN1" && env != "" {
			locale = env
		}
		t.Run(encoding+"/"+locale, func(t *testing.T) {
			require.Regexp(t, `^[A-Za-z0-9_.@-]+$`, locale)
			database := fmt.Sprintf("tabula_copy_%d", time.Now().UnixNano())
			create := fmt.Sprintf("CREATE DATABASE %s ENCODING '%s' LC_COLLATE '%s' LC_CTYPE '%s' TEMPLATE template0", database, encoding, locale, locale)
			if version >= 150000 {
				create += " LOCALE_PROVIDER libc"
			}
			_, err := admin.Exec(ctx, create)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := admin.Exec(context.Background(), "DROP DATABASE "+database+" WITH (FORCE)")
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

			_, err = pool.Exec(ctx, `CREATE TABLE ÉItems (id bigint, ÉLabel text); CREATE TABLE "ÉNotes" (id bigint, "ÉLabel" text)`)
			require.NoError(t, err)
			var stored string
			require.NoError(t, pool.QueryRow(ctx, `SELECT relname FROM pg_catalog.pg_class WHERE oid = 'ÉItems'::pg_catalog.regclass`).Scan(&stored))
			if locale == "C" {
				require.Equal(t, "Éitems", stored)
			} else {
				require.Equal(t, "éitems", stored)
			}

			t.Run("unquoted", func(t *testing.T) {
				tx, err := pool.Begin(ctx)
				require.NoError(t, err)
				defer func() { require.NoError(t, tx.Rollback(ctx)) }()
				rec := &recordingTx{Tx: tx}
				session := pgxdriver.NewSession(rec, struct{}{}, pgxdriver.NoScopePolicy())
				for id := range int64(2) {
					n, err := pgxdriver.CopyFrom(ctx, session, items, []item{{ID: id, Label: "copied"}})
					require.NoError(t, err)
					require.EqualValues(t, 1, n)
				}
				if encoding == "UTF8" {
					require.Empty(t, rec.queries)
				} else {
					require.Len(t, rec.queries, 1)
					require.Contains(t, rec.queries[0], "pg_catalog.parse_ident")
				}
				var copied int
				require.NoError(t, tx.QueryRow(ctx, `SELECT pg_catalog.count(*) FROM ÉItems WHERE ÉLabel = 'copied'`).Scan(&copied))
				require.Equal(t, 2, copied)
			})

			t.Run("quoted_restricted", func(t *testing.T) {
				tx, err := pool.Begin(ctx)
				require.NoError(t, err)
				defer func() { require.NoError(t, tx.Rollback(ctx)) }()
				_, err = tx.Exec(ctx, fmt.Sprintf(`CREATE ROLE %[1]s NOLOGIN;
REVOKE EXECUTE ON FUNCTION pg_catalog.parse_ident(text, boolean) FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO %[1]s;
GRANT INSERT ON public."ÉNotes" TO %[1]s;
SET LOCAL ROLE %[1]s`, database+"_writer"))
				require.NoError(t, err)
				var canParse bool
				require.NoError(t, tx.QueryRow(ctx, `SELECT pg_catalog.has_function_privilege('pg_catalog.parse_ident(text,boolean)', 'EXECUTE')`).Scan(&canParse))
				require.False(t, canParse)
				rec := &recordingTx{Tx: tx}
				session := pgxdriver.NewSession(rec, struct{}{}, pgxdriver.NoScopePolicy())
				n, err := pgxdriver.CopyFrom(ctx, session, notes, []note{{ID: 1, Label: "quoted"}})
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				require.Empty(t, rec.queries)
			})
		})
	}
}
