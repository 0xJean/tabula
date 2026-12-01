//go:build integration

package tabula_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
	"github.com/0xJean/tabula/stdsql"
)

// cents exercises C1 custom codec reuse on aggregate result types.
type cents int64

func (c cents) Value() (driver.Value, error) { return int64(c), nil }
func (c *cents) Scan(src any) error {
	switch v := src.(type) {
	case int64:
		*c = cents(v)
		return nil
	case []byte:
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return err
		}
		*c = cents(n)
		return nil
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return err
		}
		*c = cents(n)
		return nil
	default:
		return fmt.Errorf("unsupported cents scan type %T", src)
	}
}

func TestV031AggregatesComposedQueriesAndSQLFilesIntegration(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	ctx := t.Context()

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	schema := "tabula_c_it_" + suffix
	_, err = db.ExecContext(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })

	_, err = db.ExecContext(ctx, `
		CREATE TABLE `+schema+`.labels (
			id bigserial PRIMARY KEY,
			tenant_id text NOT NULL,
			caption text NOT NULL
		);
		CREATE TABLE `+schema+`.notes (
			id bigserial PRIMARY KEY,
			tenant_id text NOT NULL,
			label_id bigint REFERENCES `+schema+`.labels(id),
			code text NOT NULL,
			title text NOT NULL,
			category text NOT NULL,
			rank bigint NOT NULL,
			amount bigint NOT NULL,
			visible boolean NOT NULL DEFAULT true,
			pinned boolean NOT NULL DEFAULT false,
			due_at timestamptz NOT NULL,
			meta jsonb NOT NULL DEFAULT '{}'::jsonb,
			deleted_at timestamptz
		);
	`)
	require.NoError(t, err)

	type scope string
	type label struct {
		ID      int64  `db:"id,key,serial"`
		Tenant  scope  `db:"tenant_id,scope"`
		Caption string `db:"caption"`
	}
	type note struct {
		ID        int64           `db:"id,key,serial"`
		Tenant    scope           `db:"tenant_id,scope"`
		LabelID   *int64          `db:"label_id"`
		Code      string          `db:"code"`
		Title     string          `db:"title"`
		Category  string          `db:"category"`
		Rank      int64           `db:"rank"`
		Amount    cents           `db:"amount"`
		Visible   bool            `db:"visible"`
		Pinned    bool            `db:"pinned"`
		DueAt     time.Time       `db:"due_at"`
		Meta      json.RawMessage `db:"meta,json"`
		DeletedAt *time.Time      `db:"deleted_at,deleted"`
	}
	type noteView struct {
		ID      int64  `db:"id"`
		Rank    int64  `db:"rank"`
		Due     bool   `db:"due"`
		Caption string `db:"caption"`
	}

	key := tabula.NewSessionKey()
	reg := tabula.NewRegistry(tabula.RegistryConfig[scope]{
		RequireSealed: true,
		ScopeID:       func(s scope) any { return string(s) },
		TypeFamilies: []tabula.TypeFamily{
			tabula.TypeFamilyOf[cents]("smallint", "integer", "bigint", "numeric"),
		},
	})
	tabula.RegisterType(reg, func(p *cents) any { return p })
	labelsTbl := tabula.Define(reg, tabula.TableSpec[label, int64]{Name: schema + ".labels", Order: "id ASC"})
	notesTbl := tabula.Define(reg, tabula.TableSpec[note, int64]{
		Name:  schema + ".notes",
		Order: "id ASC",
	})

	type scalarAggRow struct {
		MinAmount *cents   `db:"min_amount"`
		SumAmount *cents   `db:"sum_amount"`
		MaxRank   *int64   `db:"max_rank"`
		AvgRank   *float64 `db:"avg_rank"`
	}
	type catCountRow struct {
		Category string `db:"category"`
		Total    int64  `db:"total"`
	}
	aggQuery := tabula.DefineSQL[scalarAggRow, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  schema + ".notes_agg",
		SQL:   "SELECT min(amount) AS min_amount, sum(amount) FILTER (WHERE category = 'ops') AS sum_amount, max(rank) AS max_rank, (avg(rank) FILTER (WHERE visible))::float8 AS avg_rank FROM " + schema + ".notes WHERE tenant_id = @tenant AND deleted_at IS NULL",
		Scope: tabula.ScopeParam("tenant"),
	})
	countByCatQuery := tabula.DefineSQL[catCountRow, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  schema + ".notes_count_by_cat",
		SQL:   "SELECT category, count(*) AS total FROM " + schema + ".notes WHERE tenant_id = @tenant AND deleted_at IS NULL GROUP BY category ORDER BY category",
		Scope: tabula.ScopeParam("tenant"),
	})

	// Embedded SQL files feed Select and CountBase.
	sqlFS := fstest.MapFS{
		"sql/notes_select.sql": &fstest.MapFile{Data: []byte(`
			SELECT n.id, n.rank, n.due_at <= @as_of AS due, coalesce(l.caption, '') AS caption
			FROM ` + schema + `.notes n
			LEFT JOIN ` + schema + `.labels l ON l.id = n.label_id AND l.tenant_id = n.tenant_id AND @join_labels::boolean
		`)},
		"sql/notes_count.sql": &fstest.MapFile{Data: []byte(`
			SELECT count(*) FROM ` + schema + `.notes n
		`)},
	}
	sqlFiles := tabula.MustSQLFiles(sqlFS, "sql")

	type searchArgs struct {
		AsOf       time.Time `db:"as_of"`
		JoinLabels bool      `db:"join_labels"`
		Query      *string   `db:"q"`
		Category   *string   `db:"category"`
		MetaKey    *string   `db:"meta_key"`
		OnlyPinned bool      `db:"-"`
	}
	composed := tabula.DefineSQLList[noteView, searchArgs](reg, tabula.SQLListSpec{
		Name:      schema + ".notes_search",
		Select:    sqlFiles.Get("notes_select.sql"),
		CountBase: sqlFiles.Get("notes_count.sql"),
		Where:     "(n.visible OR n.pinned) AND n.deleted_at IS NULL",
		Scope:     tabula.ScopeColumns("n.tenant_id"),
		Filters: []tabula.SQLFilter{
			{Name: "q", SQL: "n.title ILIKE @q OR n.code ILIKE @q", Secret: true},
			{Name: "category", SQL: "n.category = @category"},
			{Name: "meta_key", SQL: "n.meta ? @meta_key"},
			{Name: "only_pinned", SQL: "n.pinned", When: "OnlyPinned"},
		},
		Order: tabula.QueryOrderSpec{
			Default:          "rank",
			DefaultDirection: tabula.SortDesc,
			Sorts: []tabula.QuerySort{
				{Key: "rank", Expr: "n.rank", Column: "rank"},
			},
			TieBreaker: []tabula.QuerySortTerm{
				{Expr: "n.id", Column: "id"},
			},
		},
		MaxLimit:  10,
		MaxOffset: 20,
		Keyset:    true,
	})

	// Grouped query with Tail (GROUP BY / HAVING) + wrapped count.
	type catSummary struct {
		Category string `db:"category"`
		Total    int64  `db:"total"`
	}
	type catSummaryArgs struct {
		MinCount int64 `db:"min_count"`
	}
	summaryQuery := tabula.DefineSQLList[catSummary, catSummaryArgs](reg, tabula.SQLListSpec{
		Name:   schema + ".notes_by_cat",
		Select: "SELECT n.category, count(*) AS total FROM " + schema + ".notes n",
		Where:  "n.deleted_at IS NULL",
		Tail:   "GROUP BY n.category HAVING count(*) >= @min_count",
		Scope:  tabula.ScopeColumns("n.tenant_id"),
		Order: tabula.QueryOrderSpec{
			Default:          "category",
			DefaultDirection: tabula.SortAsc,
			Sorts: []tabula.QuerySort{
				{Key: "category", Expr: "n.category", Column: "category"},
			},
		},
		MaxLimit: 10,
	})

	require.NoError(t, reg.Seal(key))

	// VerifyStatements & VerifyViewStatements prepare ALL generated variants on real PostgreSQL!
	tblFailures, err := sqlcheck.VerifyStatements(ctx, db, reg.Defined(), "")
	require.NoError(t, err)
	require.Empty(t, tblFailures)
	viewFailures, err := sqlcheck.VerifyViewStatements(ctx, db, reg.DefinedViews(), "")
	require.NoError(t, err)
	require.Empty(t, viewFailures)

	runner, err := stdsql.NewRunner(db, stdsql.ScopePolicy[scope]{
		IsUnscoped: func(s scope) bool { return s == "all" },
	}, stdsql.RunnerOptions{
		Unscoped:     stdsql.UnscopedReadWrite,
		SessionKey:   key,
		SQLAuthority: reg.SQLAuthority(),
	})
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)

	// 1. Empty table: SQL NULL -> nil pointers; CountBy -> empty; Exists -> false.
	require.NoError(t, runner.Within(ctx, "t1", func(txCtx context.Context, s *stdsql.Session[scope]) error {
		r := notesTbl.Bind(s)
		agg, err := aggQuery.Bind(s).One(txCtx, tabula.NoArgs{})
		require.NoError(t, err)
		require.Nil(t, agg.MaxRank)
		require.Nil(t, agg.SumAmount)

		counts, err := countByCatQuery.Bind(s).All(txCtx, tabula.NoArgs{})
		require.NoError(t, err)
		require.Empty(t, counts)

		exists, err := r.Exists(txCtx)
		require.NoError(t, err)
		require.False(t, exists)
		return nil
	}))

	// 2. Seed two tenants including zero-amount row, tied rank values, JSONB keys, and soft-deleted row.
	require.NoError(t, runner.Within(ctx, "t1", func(txCtx context.Context, s *stdsql.Session[scope]) error {
		lbl := label{Tenant: "t1", Caption: "Urgent"}
		require.NoError(t, labelsTbl.Bind(s).Insert(txCtx, &lbl))
		r := notesTbl.Bind(s)
		seed := []note{
			{Tenant: "t1", LabelID: &lbl.ID, Code: "N-01", Title: "Alpha task", Category: "ops", Rank: 10, Amount: 0, Visible: true, DueAt: now.Add(-time.Hour), Meta: json.RawMessage(`{"tag":"v1"}`)},
			{Tenant: "t1", LabelID: &lbl.ID, Code: "N-02", Title: "Beta task", Category: "ops", Rank: 10, Amount: 250, Visible: true, Pinned: true, DueAt: now.Add(time.Hour), Meta: json.RawMessage(`{"tag":"v2","priority":"high"}`)},
			{Tenant: "t1", Code: "N-03", Title: "Gamma alpha", Category: "eng", Rank: 5, Amount: 150, Visible: true, DueAt: now.Add(-time.Minute), Meta: json.RawMessage(`{"priority":"low"}`)},
			{Tenant: "t1", Code: "N-04", Title: "Hidden", Category: "eng", Rank: 1, Amount: 50, Visible: false, DueAt: now, Meta: json.RawMessage(`{}`)},
		}
		for i := range seed {
			require.NoError(t, r.Insert(txCtx, &seed[i]))
		}
		// Soft-delete an extra row to verify aggregates exclude deleted rows.
		delRow := note{Tenant: "t1", Code: "N-DEL", Title: "Deleted", Category: "ops", Rank: 999, Amount: 9999, Visible: true, DueAt: now, Meta: json.RawMessage(`{}`)}
		require.NoError(t, r.Insert(txCtx, &delRow))
		delRow.DeletedAt = &now
		require.NoError(t, r.SoftDelete(txCtx, delRow))
		return nil
	}))
	require.NoError(t, runner.Within(ctx, "t2", func(txCtx context.Context, s *stdsql.Session[scope]) error {
		other := note{Tenant: "t2", Code: "T2-1", Title: "Alpha other tenant", Category: "ops", Rank: 500, Amount: 5000, Visible: true, DueAt: now, Meta: json.RawMessage(`{"priority":"high"}`)}
		return notesTbl.Bind(s).Insert(txCtx, &other)
	}))

	// 3. Aggregates with data (genuine zero vs NULL, custom codec, CountBy, Exists) + DefineSQLList!
	require.NoError(t, runner.WithinReadOnly(ctx, "t1", func(txCtx context.Context, s *stdsql.Session[scope]) error {
		r := notesTbl.Bind(s)
		agg, err := aggQuery.Bind(s).One(txCtx, tabula.NoArgs{})
		require.NoError(t, err)
		require.NotNil(t, agg.MinAmount)
		require.Equal(t, cents(0), *agg.MinAmount)
		require.NotNil(t, agg.SumAmount)
		require.Equal(t, cents(250), *agg.SumAmount)
		require.NotNil(t, agg.MaxRank)
		require.Equal(t, int64(10), *agg.MaxRank)
		require.NotNil(t, agg.AvgRank)
		require.InDelta(t, 25.0/3.0, *agg.AvgRank, 0.01)

		counts, err := countByCatQuery.Bind(s).All(txCtx, tabula.NoArgs{})
		require.NoError(t, err)
		require.Equal(t, []catCountRow{{Category: "eng", Total: 2}, {Category: "ops", Total: 2}}, counts)

		ok, err := r.Exists(txCtx)
		require.NoError(t, err)
		require.True(t, ok)

		// 4. DefineSQLList: 1-value multi-column ILIKE, JSONB ?, CountBase, tied-key ListKeyset!
		q := composed.Bind(s)

		searchStr := "%alpha%"
		items, total, err := q.List(txCtx, searchArgs{AsOf: now, JoinLabels: true, Query: &searchStr}, tabula.QueryPage{Size: 10})
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		require.Len(t, items, 2)
		require.Equal(t, "Urgent", items[0].Caption)
		require.True(t, items[0].Due)

		// JSONB ? operator round-trip without escaping.
		metaKey := "priority"
		jsonCount, err := q.Count(txCtx, searchArgs{AsOf: now, JoinLabels: true, MetaKey: &metaKey})
		require.NoError(t, err)
		require.Equal(t, int64(2), jsonCount)

		// Zero-arg toggle filter.
		pinnedItems, err := q.All(txCtx, searchArgs{AsOf: now, JoinLabels: true, OnlyPinned: true}, tabula.QueryOrder{})
		require.NoError(t, err)
		require.Len(t, pinnedItems, 1)
		require.False(t, pinnedItems[0].Due)

		// Tied rank values (two rows with rank=10, one with rank=5): continuous keyset paging with limit=1!
		baseArgs := searchArgs{AsOf: now, JoinLabels: true}
		_, _, err = q.List(txCtx, baseArgs, tabula.QueryPage{Size: 1, Offset: 21})
		require.ErrorContains(t, err, "MaxOffset")
		last, _, err := q.List(txCtx, baseArgs, tabula.QueryPage{Size: 1, Offset: 20, Count: tabula.CountNone})
		require.NoError(t, err)
		require.Empty(t, last)
		var pagedIDs []int64
		var cursor []any
		for {
			kp, err := q.ListKeyset(txCtx, baseArgs, tabula.QueryKeyset{Limit: 1, After: cursor})
			require.NoError(t, err)
			require.Len(t, kp.Items, 1)
			pagedIDs = append(pagedIDs, kp.Items[0].ID)
			if !kp.HasMore {
				require.Nil(t, kp.Next)
				break
			}
			require.Len(t, kp.Next, 2)
			cursor = kp.Next
		}
		require.Len(t, pagedIDs, 3)

		// Iter with early exit closes cursor cleanly.
		var iterCount int
		for _, iterErr := range q.Iter(txCtx, baseArgs, tabula.QueryOrder{}) {
			require.NoError(t, iterErr)
			iterCount++
			break
		}
		require.Equal(t, 1, iterCount)

		// Grouped query with Tail + wrapped count.
		sq := summaryQuery.Bind(s)
		groups, groupTotal, err := sq.List(txCtx, catSummaryArgs{MinCount: 2}, tabula.QueryPage{Size: 5})
		require.NoError(t, err)
		require.Equal(t, int64(2), groupTotal)
		require.Len(t, groups, 2)
		return nil
	}))

	// 5. Unscoped session omits ScopeColumns predicate and sees both tenants.
	require.NoError(t, runner.WithinReadOnly(ctx, "all", func(txCtx context.Context, s *stdsql.Session[scope]) error {
		total, err := composed.Bind(s).Count(txCtx, searchArgs{AsOf: now, JoinLabels: true})
		require.NoError(t, err)
		require.Equal(t, int64(4), total)
		return nil
	}))
}

func TestComposedKeysetDirectionPostgres(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	type row struct {
		ID   int64 `db:"id"`
		Rank int64 `db:"rank"`
	}
	asc := []int64{2, 4, 1, 3}
	desc := []int64{3, 1, 4, 2}
	for _, tc := range []struct {
		name           string
		fixed, request tabula.SortDirection
		want           []int64
	}{
		{"fixed ascending, descending request", tabula.SortAsc, tabula.SortDesc, asc},
		{"fixed descending, ascending request", tabula.SortDesc, tabula.SortAsc, desc},
		{"fixed ascending, default request", tabula.SortAsc, tabula.SortDefault, asc},
		{"caller selects ascending", tabula.SortDefault, tabula.SortAsc, asc},
		{"caller selects descending", tabula.SortDefault, tabula.SortDesc, desc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
			runner, err := stdsql.NewRunner(db, stdsql.NoScopePolicy(), stdsql.RunnerOptions{SQLAuthority: reg.SQLAuthority()})
			require.NoError(t, err)
			query := tabula.DefineSQLList[row, tabula.NoArgs](reg, tabula.SQLListSpec{
				Name:   "page",
				Select: "SELECT id, rank FROM (VALUES (1::bigint,20::bigint),(2,10),(3,20),(4,10)) AS v(id,rank)",
				Scope:  tabula.ScopeGlobal(),
				Order: tabula.QueryOrderSpec{
					Default:          "rank",
					DefaultDirection: tabula.SortDesc,
					Sorts:            []tabula.QuerySort{{Key: "rank", Expr: "rank", Column: "rank", Direction: tc.fixed}},
					TieBreaker:       []tabula.QuerySortTerm{{Expr: "id", Column: "id", Direction: tc.fixed}},
				},
				Keyset:   true,
				MaxLimit: 1,
			})
			require.NoError(t, runner.WithinReadOnly(t.Context(), struct{}{}, func(ctx context.Context, s *stdsql.Session[struct{}]) error {
				rows := query.Bind(s)
				request := tabula.QueryKeyset{Limit: 1, Direction: tc.request}
				for i, id := range tc.want {
					page, err := rows.ListKeyset(ctx, tabula.NoArgs{}, request)
					require.NoError(t, err)
					require.Len(t, page.Items, 1)
					item := page.Items[0]
					require.Equal(t, id, item.ID)
					require.Equal(t, i+1 < len(tc.want), page.HasMore)
					if page.HasMore {
						require.Equal(t, []any{item.Rank, item.ID}, page.Next)
					} else {
						require.Nil(t, page.Next)
					}
					request.After = page.Next
				}
				return nil
			}))
		})
	}
}
