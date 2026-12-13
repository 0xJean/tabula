//go:build integration

package plan

import (
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestScalarSummaryPolicyCoverage(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	exec := func(t *testing.T, q string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), q)
		require.NoError(t, err)
	}
	ns := "tabula_summary_" + strings.ToLower(rand.Text())
	role, empty := ns+"_reader", ns+"_empty"
	for _, r := range []string{role, empty} {
		exec(t, "CREATE ROLE "+r)
		t.Cleanup(func() { _, err := db.Exec("DROP ROLE " + r); require.NoError(t, err) })
	}
	exec(t, "CREATE SCHEMA "+ns)
	t.Cleanup(func() { _, err := db.Exec("DROP SCHEMA " + ns + " CASCADE"); require.NoError(t, err) })
	exec(t, "GRANT USAGE ON SCHEMA "+ns+" TO "+role)

	for _, form := range []struct {
		name      string
		table     string
		aggregate bool
	}{
		{"plain", ns + ".items", false},
		{"aggregate", ns + ".entries", true},
	} {
		exec(t, "CREATE TABLE "+form.table+" (id bigint PRIMARY KEY, group_id text NOT NULL)")
		exec(t, "GRANT SELECT ON "+form.table+" TO "+role)
		for _, tc := range []struct {
			scope string
			def   tabula.Definition
		}{
			{"global", scalarSummary[summaryItem](t, form.table, tabula.Global(), form.aggregate)},
			{"scoped", scalarSummary[summaryScopedItem](t, form.table, tabula.ByScopeColumn(), form.aggregate)},
			{"rls", scalarSummary[summaryScopedItem](t, form.table, tabula.ByRLS(), form.aggregate)},
		} {
			t.Run(form.name+"/"+tc.scope, func(t *testing.T) {
				work := bindScalarSummary(t, tc.def, role, !form.aggregate)
				if tc.scope == "rls" {
					exec(t, "ALTER TABLE "+form.table+" ENABLE ROW LEVEL SECURITY")
					exec(t, "ALTER TABLE "+form.table+" FORCE ROW LEVEL SECURITY")
					findings, err := sqlcheck.CheckPolicyCoverage(t.Context(), db, work)
					require.NoError(t, err)
					require.Len(t, findings, 1)
					require.Contains(t, findings[0], "summary.rls.list.data")
					require.Contains(t, findings[0], "no applicable permissive policy")
					exec(t, "CREATE POLICY visible ON "+form.table+" FOR SELECT TO "+role+" USING (true)")
				}
				findings, err := sqlcheck.CheckPolicyCoverage(t.Context(), db, work)
				require.NoError(t, err)
				require.Empty(t, findings)
			})
		}
	}

	t.Run("fixed statements need no relation privilege", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		_, err = tx.ExecContext(t.Context(), "SET LOCAL ROLE "+empty)
		require.NoError(t, err)
		for _, q := range []string{summaryCount, summaryAggregateCount} {
			var n int64
			require.NoError(t, tx.QueryRowContext(t.Context(), q).Scan(&n), q)
			require.Equal(t, int64(1), n, q)
		}
		var found bool
		require.NoError(t, tx.QueryRowContext(t.Context(), summaryExists).Scan(&found))
		require.True(t, found)
	})

	t.Run("forged evidence requires review", func(t *testing.T) {
		shape := tabula.StatementShape{Effects: tabula.EffectRead, RelationFreeSummary: true}
		work := sqlcheck.RoleStatements{role: {{
			Name:  "forged/count",
			SQL:   "SELECT pg_catalog.count(*) AS \"count\" FROM " + ns + ".items",
			Shape: &shape,
		}}}
		findings, err := sqlcheck.CheckPolicyCoverage(t.Context(), db, work)
		require.NoError(t, err)
		require.Len(t, findings, 1)
		require.Contains(t, findings[0], "forged/count: typed statement requires reviewed Access or NoAccess")
	})
}
