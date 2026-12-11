//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	q "github.com/0xJean/tabula"
	tplan "github.com/0xJean/tabula/plan"
	"github.com/stretchr/testify/require"
)

func TestOptionalFilterOffSkipsUnusedLiveBinding(t *testing.T) {
	db, pool := databases(t)
	for _, driver := range []string{"stdsql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			ns := fmt.Sprintf("optlive_%d", time.Now().UnixNano())
			role := ns + "_reader"
			exec := func(text string) { t.Helper(); _, err := db.ExecContext(t.Context(), text); require.NoError(t, err) }
			exec("CREATE ROLE " + role + " NOBYPASSRLS")
			t.Cleanup(func() { _, _ = db.Exec("DROP ROLE " + role) })
			exec("CREATE SCHEMA " + ns)
			t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + ns + " CASCADE") })
			exec("CREATE TABLE " + ns + ".items (id bigint PRIMARY KEY, scope_id bigint NOT NULL, label text, removed bool NOT NULL)")
			exec("CREATE TABLE " + ns + ".notes (id bigint PRIMARY KEY, scope_id bigint NOT NULL, item_id bigint NOT NULL, rank integer, status text NOT NULL)")
			exec("INSERT INTO " + ns + ".items VALUES (1,1,'a',false),(2,1,'b',false)")
			exec("INSERT INTO " + ns + ".notes VALUES (11,1,1,1,'active'),(12,1,2,1,'deleted')")
			exec("GRANT USAGE ON SCHEMA " + ns + " TO " + role)
			exec("GRANT SELECT ON " + ns + ".items TO " + role)
			exec("GRANT SELECT ON " + ns + ".notes TO " + role)

			reg := q.NewRegistry(q.RegistryConfig[itemScope]{Deny: q.DenyLegacySQL})
			ct := tplan.ColumnType("scope_id", q.CatalogType[itemScope]("pg_catalog", "int8", nil))
			items := tplan.MapTable(q.DefinePlanSource(reg, q.TableSpec[plainListItem, int64]{Name: ns + ".items"}), ct).As("i")
			notes := tplan.MapTable(q.DefinePlanSource(reg, q.TableSpec[statusNote, int64]{Name: ns + ".notes", SoftDelete: &q.SoftDelete{DeletedValue: "deleted"}}), ct).As("n")
			id := tplan.FieldOf(items.Rel(), "id", tplan.Int8())
			parent := tplan.FieldOf(notes.Rel(), "item_id", tplan.Int8())
			nid := tplan.FieldOf(notes.Rel(), "id", tplan.Int8())
			out := q.DefineView(reg, q.ViewSpec[optionalLiveOut]{Name: "optional_live_out"})
			hasNote := tplan.ExistsQuery(tplan.Select(tplan.Export("id", nid.Expr()).Project()).From(notes).Where(tplan.Eq(parent.Expr(), tplan.Outer(id.Expr()))))
			spec := tplan.ReadListSpec{
				Optional:   []tplan.RowPredicate{{Name: "has_note", When: hasNote}},
				Orders:     []tplan.RowOrder{{Name: "id", Terms: []tplan.RowTerm{tplan.Asc(id)}}},
				Pages:      tplan.RowPages{Unpaged: true},
				ExactCount: true,
			}
			query := tplan.Select(tplan.Project(tplan.Output(out, "item", tplan.Int8()), id.Expr())).From(items)
			plan := tplan.DefineRead(out, "optional_live", query.WithList(spec))
			err := runRowPlan(t, db, pool, driver, reg.SQLAuthority(), role, 1, q.LogConfig{}, func(ctx context.Context, s q.Session[itemScope]) error {
				bound := plan.Bind(s)
				ids := func(rows []optionalLiveOut) []int64 {
					out := make([]int64, len(rows))
					for i, row := range rows {
						out[i] = row.Item
					}
					return out
				}
				rows, total, err := bound.List(ctx, tplan.RowChoice{Order: "id", Filters: []string{"has_note"}})
				require.NoError(t, err)
				require.Equal(t, []int64{1}, ids(rows))
				require.EqualValues(t, 1, total)
				n, err := bound.Count(ctx, []string{"has_note"})
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				rows, total, err = bound.List(ctx, tplan.RowChoice{Order: "id"})
				require.NoError(t, err)
				require.Equal(t, []int64{1, 2}, ids(rows))
				require.EqualValues(t, 2, total)
				n, err = bound.Count(ctx, nil)
				require.NoError(t, err)
				require.EqualValues(t, 2, n)
				page, err := bound.Page(ctx, tplan.RowChoice{Order: "id"})
				require.NoError(t, err)
				require.Equal(t, []int64{1, 2}, ids(page))
				return nil
			})
			require.NoError(t, err)
		})
	}
}

type plainListItem struct {
	ID    int64     `db:"id,key"`
	Scope itemScope `db:"scope_id,scope"`
	Label *string   `db:"label"`
}

type optionalLiveOut struct {
	Item int64 `db:"item"`
}

type statusNote struct {
	ID     int64     `db:"id,key"`
	Scope  itemScope `db:"scope_id,scope"`
	Item   int64     `db:"item_id"`
	Rank   *int32    `db:"rank"`
	Status string    `db:"status,deleted"`
}
