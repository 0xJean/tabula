//go:build integration

package integration_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	q "github.com/0xJean/tabula"
	tplan "github.com/0xJean/tabula/plan"
)

func TestReadListOptionalFilterOverStatusSoftDeleteBothDrivers(t *testing.T) {
	type job struct {
		ID     int64     `db:"id,key"`
		Scope  itemScope `db:"scope_id,scope"`
		Item   int64     `db:"item_id"`
		Status string    `db:"status,deleted"`
	}
	type listed struct {
		Item int64 `db:"item"`
	}
	db, pool := databases(t)
	for _, driver := range []string{"stdsql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			f := newListFixture(t, db, driver)
			for _, text := range []string{
				"CREATE TABLE " + f.schema + ".jobs (id bigint PRIMARY KEY, scope_id bigint NOT NULL, item_id bigint NOT NULL, status text NOT NULL)",
				"INSERT INTO " + f.schema + ".jobs VALUES (21,1,1,'active'),(22,1,2,'deleted')",
				"GRANT SELECT ON " + f.schema + ".jobs TO " + f.role,
			} {
				_, err := db.ExecContext(t.Context(), text)
				require.NoError(t, err)
			}
			jobs := tplan.MapTable(q.DefinePlanSource(f.reg, q.TableSpec[job, int64]{Name: f.schema + ".jobs", SoftDelete: &q.SoftDelete{DeletedValue: "deleted"}}), tplan.ColumnType("scope_id", q.CatalogType[itemScope]("pg_catalog", "int8", nil))).As("j")
			parent := tplan.FieldOf(jobs.Rel(), "item_id", tplan.Int8())
			hasJob := tplan.ExistsQuery(tplan.Select(tplan.Export("id", tplan.FieldOf(jobs.Rel(), "id", tplan.Int8()).Expr()).Project()).From(jobs).Where(tplan.Eq(parent.Expr(), tplan.Outer(f.id.Expr()))))
			out := q.DefineView(f.reg, q.ViewSpec[listed]{Name: "listed"})
			plan := tplan.DefineRead(out, "by_job", tplan.Select(tplan.Project(tplan.Output(out, "item", tplan.Int8()), f.id.Expr())).From(f.items).WithList(tplan.ReadListSpec{
				Optional:   []tplan.RowPredicate{{Name: "has_job", When: hasJob}},
				Orders:     []tplan.RowOrder{{Name: "id", Terms: []tplan.RowTerm{tplan.Asc(f.id)}}},
				Pages:      tplan.RowPages{Unpaged: true},
				ExactCount: true,
			}))
			require.NoError(t, runRowPlan(t, db, pool, driver, f.reg.SQLAuthority(), f.role, 1, q.LogConfig{}, func(ctx context.Context, s q.Session[itemScope]) error {
				bound := plan.Bind(s)
				for filter, want := range map[string][]listed{"has_job": {{1}}, "": {{1}, {2}, {3}, {4}}} {
					choice := tplan.RowChoice{Order: "id"}
					if filter != "" {
						choice.Filters = []string{filter}
					}
					rows, total, err := bound.List(ctx, choice)
					require.NoError(t, err)
					require.Equal(t, want, rows)
					require.EqualValues(t, len(want), total)
					page, err := bound.Page(ctx, choice)
					require.NoError(t, err)
					require.Equal(t, want, page)
					n, err := bound.Count(ctx, choice.Filters)
					require.NoError(t, err)
					require.EqualValues(t, len(want), n)
				}
				return nil
			}))
		})
	}
}
