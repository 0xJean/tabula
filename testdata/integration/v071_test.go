//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/oteltabula"
	"github.com/0xJean/tabula/pgxdriver"
	"github.com/0xJean/tabula/stdsql"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestStaticCRUDTelemetryDualDriver(t *testing.T) {
	db, pool := databases(t)
	for _, driver := range []string{"stdsql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			ns := fmt.Sprintf("tabula_v071_otel_%d", time.Now().UnixNano())
			table := ns + ".items"
			_, err := db.ExecContext(ctx, "CREATE SCHEMA "+ns)
			require.NoError(t, err)
			t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + ns + " CASCADE") })
			_, err = db.ExecContext(ctx, `CREATE TABLE `+table+` (
				id bigserial PRIMARY KEY,
				scope_id bigint NOT NULL,
				code text NOT NULL,
				state text NOT NULL,
				note text,
				UNIQUE (scope_id, code)
			)`)
			require.NoError(t, err)

			recorder := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
			tracer := oteltabula.NewTracer(tp)
			metrics, err := oteltabula.NewMetrics(mp)
			require.NoError(t, err)

			type item struct {
				ID    int64     `db:"id,key,serial"`
				Scope itemScope `db:"scope_id,scope"`
				Code  string    `db:"code"`
				State string    `db:"state"`
				Note  string    `db:"note,coalesce"`
			}
			type codeArgs struct {
				Code string `db:"code"`
			}
			type patchArgs struct {
				Code          string `db:"code"`
				State         string `db:"state"`
				ExpectedState string `db:"expected_state"`
			}

			key := tabula.NewSessionKey()
			reg := tabula.NewRegistry(tabula.RegistryConfig[itemScope]{
				SessionKey: key,
				Deny:       tabula.DenyLegacySQL,
				Tracer:     tracer,
				Metrics:    metrics,
			})
			tbl := tabula.Define(reg, tabula.TableSpec[item, int64]{
				Name:                  table,
				AllowDelete:           true,
				OmitDefaultStatements: true,
			})
			ins := tabula.DefineInsert(tbl, "insert_item", tabula.InsertSpec{Returning: []string{"id", "note"}})
			ups := tbl.DefineUpsert("put", tabula.UpsertSpec{Conflict: []string{"scope_id", "code"}, Update: []string{"state", "note"}})
			lkp := tabula.DefineLookup[item, int64, codeArgs](tbl, "by_code", tabula.LookupSpec{Where: []string{"code"}})
			pch := tabula.DefinePatch[item, int64, patchArgs](tbl, "set_state", tabula.PatchSpec{
				Set:         []string{"state"},
				Where:       []string{"code"},
				WhereParams: []tabula.ColumnParam{{Column: "state", Param: "expected_state"}},
			})
			del := tabula.DefineDeleteBy[item, int64, codeArgs](tbl, "del_code", tabula.DeleteSpec{Where: []string{"code"}})

			run := func(body func(context.Context, tabula.Session[itemScope]) error) error {
				if driver == "stdsql" {
					r, err := stdsql.NewRunner(db, stdsql.ScopePolicy[itemScope]{}, stdsql.RunnerOptions{
						SessionKey:   key,
						SQLAuthority: reg.SQLAuthority(),
					})
					require.NoError(t, err)
					return r.Within(ctx, 1, func(c context.Context, s *stdsql.Session[itemScope]) error { return body(c, s) })
				}
				r, err := pgxdriver.NewRunner(pool, pgxdriver.ScopePolicy[itemScope]{}, pgxdriver.RunnerOptions{
					SessionKey:   key,
					SQLAuthority: reg.SQLAuthority(),
				})
				require.NoError(t, err)
				return r.Within(ctx, 1, func(c context.Context, s *pgxdriver.Session[itemScope]) error { return body(c, s) })
			}

			require.NoError(t, run(func(ctx context.Context, s tabula.Session[itemScope]) error {
				insRow := item{Scope: 1, Code: "I1", State: "open", Note: ""}
				require.NoError(t, ins.Bind(s).Exec(ctx, &insRow))
				require.Positive(t, insRow.ID)

				row := item{Scope: 1, Code: "K1", State: "open", Note: ""}
				changed, err := tbl.Bind(s).Upsert(ctx, ups, &row)
				require.NoError(t, err)
				require.True(t, changed)

				got, err := lkp.Bind(s).One(ctx, codeArgs{Code: "K1"})
				require.NoError(t, err)
				require.Equal(t, "open", got.State)

				require.NoError(t, pch.Bind(s).ExecOne(ctx, patchArgs{Code: "K1", State: "done", ExpectedState: "open"}))

				cnt, err := lkp.Bind(s).Count(ctx, codeArgs{Code: "K1"})
				require.NoError(t, err)
				require.EqualValues(t, 1, cnt)

				n, err := del.Bind(s).Exec(ctx, codeArgs{Code: "K1"})
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				return nil
			}))

			spans := recorder.Ended()
			spanNames := make([]string, len(spans))
			for i, sp := range spans {
				spanNames[i] = sp.Name()
			}
			require.Contains(t, spanNames, table+".insert_item")
			require.Contains(t, spanNames, table+".put")
			require.Contains(t, spanNames, table+".by_code")
			require.Contains(t, spanNames, table+".set_state")
			require.Contains(t, spanNames, table+".by_code.count")
			require.Contains(t, spanNames, table+".del_code")

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(ctx, &rm))
			require.NotEmpty(t, rm.ScopeMetrics)
		})
	}
}
