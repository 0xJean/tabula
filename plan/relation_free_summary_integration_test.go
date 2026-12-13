//go:build integration

package plan

import (
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

func TestRelationFreeSummaryPolicyCoverage(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn, "TABULA_TEST_DSN is required for integration tests")
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	exec := func(t *testing.T, query string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query)
		require.NoError(t, err)
	}
	ns := "tabula_summary_" + strings.ToLower(rand.Text())
	role := ns + "_reader"
	exec(t, "CREATE ROLE "+role)
	t.Cleanup(func() { _, err := db.Exec("DROP ROLE " + role); require.NoError(t, err) })
	exec(t, "CREATE SCHEMA "+ns)
	t.Cleanup(func() { _, err := db.Exec("DROP SCHEMA " + ns + " CASCADE"); require.NoError(t, err) })
	exec(t, "GRANT USAGE ON SCHEMA "+ns+" TO "+role)

	for form, table := range map[string]string{"plain": ns + ".items", "aggregate": ns + ".entries"} {
		t.Run(form, func(t *testing.T) {
			aggregate := form == "aggregate"
			exec(t, "CREATE TABLE "+table+" (id bigint PRIMARY KEY, group_id text NOT NULL)")
			exec(t, "GRANT SELECT ON "+table+" TO "+role)
			exec(t, "ALTER TABLE "+table+" ENABLE ROW LEVEL SECURITY")
			exec(t, "ALTER TABLE "+table+" FORCE ROW LEVEL SECURITY")
			work := bindSummary(t, summaryRead[summaryScopedItem](t, table, tabula.ByRLS(), aggregate), role, !aggregate)

			findings, err := sqlcheck.CheckPolicyCoverage(t.Context(), db, work)
			require.NoError(t, err)
			require.Len(t, findings, 1)
			require.Contains(t, findings[0], "summary.rls.list.data")
			require.Contains(t, findings[0], "no applicable permissive policy")

			exec(t, "CREATE POLICY visible ON "+table+" FOR SELECT TO "+role+" USING (true)")
			findings, err = sqlcheck.CheckPolicyCoverage(t.Context(), db, work)
			require.NoError(t, err)
			require.Empty(t, findings)
		})
	}
}
