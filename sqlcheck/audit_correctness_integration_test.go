//go:build integration

package sqlcheck_test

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
	"github.com/0xJean/tabula/sqlcheck"
)

func TestAuditItem9_ArrayElementTypeMismatchIntegration(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	schema := fmt.Sprintf("tabula_arr_chk_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })

	_, err = db.ExecContext(ctx, `CREATE TABLE `+schema+`.items (id bigint PRIMARY KEY, tags text[] NOT NULL, scores bigint[] NOT NULL)`)
	require.NoError(t, err)

	badDef := tabula.Definition{
		Name: schema + ".items",
		Columns: []tabula.DefinedColumn{
			{Name: "id", GoType: "int64"},
			{Name: "tags", GoType: "[]int64", Nullable: true},
			{Name: "scores", GoType: "[]string", Nullable: true},
		},
	}
	goodDef := tabula.Definition{
		Name: schema + ".items",
		Columns: []tabula.DefinedColumn{
			{Name: "id", GoType: "int64"},
			{Name: "tags", GoType: "[]string", Nullable: true},
			{Name: "scores", GoType: "[]int64", Nullable: true},
		},
	}

	failures, err := sqlcheck.VerifySchema(ctx, db, []tabula.Definition{badDef}, sqlcheck.DefaultTypeFamilies())
	require.NoError(t, err)
	require.Len(t, failures, 2)

	failures, err = sqlcheck.VerifySchema(ctx, db, []tabula.Definition{goodDef}, sqlcheck.DefaultTypeFamilies())
	require.NoError(t, err)
	require.Empty(t, failures)
}
