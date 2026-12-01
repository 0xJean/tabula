package tabula

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type cqRow struct {
	ID      int64  `db:"id"`
	Rank    int64  `db:"rank"`
	Due     bool   `db:"due"`
	Caption string `db:"caption"`
}

type cqNullableRow struct {
	ID       int64   `db:"id"`
	Optional *string `db:"optional"`
}

type cqListArgs struct {
	DueBefore time.Time `db:"due_before"`
	OnlyMatch bool      `db:"only_match"`
	MinRank   int64     `db:"min_rank"`
	Search    *string   `db:"search"`
	Pinned    bool      `db:"-"`
	MinVal    *int64    `db:"min_val"`
	MaxVal    *int64    `db:"max_val"`
}

func TestSQLListScopeColumnsIterAndValidation(t *testing.T) {
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
	})

	// Scoped registry rejects unset Scope.
	_, err := TryDefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
		Name:     "bad_scope",
		Select:   "SELECT n.id, n.rank, true AS due, '' AS caption FROM notes n",
		Order:    QueryOrderSpec{Default: "rank", Sorts: []QuerySort{{Key: "rank", Expr: "n.rank"}}},
		MaxLimit: 50,
	})
	require.ErrorContains(t, err, "explicit Scope")

	// Tail cannot combine with CountBase or Keyset.
	_, err = TryDefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
		Name:      "bad_tail_count",
		Select:    "SELECT n.id, n.rank, true AS due, '' AS caption FROM notes n",
		Tail:      "GROUP BY n.id, n.rank",
		CountBase: "SELECT count(*) FROM notes n",
		Scope:     ScopeByRLS(),
		Order:     QueryOrderSpec{Default: "rank", Sorts: []QuerySort{{Key: "rank", Expr: "n.rank"}}},
		MaxLimit:  50,
	})
	require.ErrorContains(t, err, "CountBase cannot combine with Tail")

	_, err = TryDefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
		Name:     "bad_tail_keyset",
		Select:   "SELECT n.id, n.rank, true AS due, '' AS caption FROM notes n",
		Tail:     "GROUP BY n.id, n.rank",
		Scope:    ScopeByRLS(),
		Keyset:   true,
		Order:    QueryOrderSpec{Default: "rank", Sorts: []QuerySort{{Key: "rank", Expr: "n.rank", Column: "rank"}}, TieBreaker: []QuerySortTerm{{Expr: "n.id", Column: "id"}}},
		MaxLimit: 50,
	})
	require.ErrorContains(t, err, "Keyset pagination cannot combine with Tail")

	// Nullable column rejected for Keyset.
	_, err = TryDefineSQLList[cqNullableRow, NoArgs](reg, SQLListSpec{
		Name:     "bad_null_ks",
		Select:   "SELECT id, optional FROM notes",
		Scope:    ScopeGlobal(),
		Keyset:   true,
		Order:    QueryOrderSpec{Default: "opt", Sorts: []QuerySort{{Key: "opt", Expr: "optional", Column: "optional"}}, TieBreaker: []QuerySortTerm{{Expr: "id", Column: "id"}}},
		MaxLimit: 50,
	})
	require.ErrorContains(t, err, "nullable")

	// Mixed directions rejected in Keyset mode.
	_, err = TryDefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
		Name:   "bad_mixed_ks",
		Select: "SELECT id, rank, true AS due, '' AS caption FROM notes",
		Scope:  ScopeGlobal(),
		Keyset: true,
		Order: QueryOrderSpec{
			Default:    "rank",
			Sorts:      []QuerySort{{Key: "rank", Expr: "rank", Column: "rank"}},
			TieBreaker: []QuerySortTerm{{Expr: "id", Column: "id", Direction: SortAsc}},
		},
		MaxLimit: 50,
	})
	require.ErrorContains(t, err, "tie-breaker direction")

	// MaxLimit bounds check.
	_, err = TryDefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
		Name:     "bad_limit",
		Select:   "SELECT id, rank, true AS due, '' AS caption FROM notes",
		Scope:    ScopeGlobal(),
		Order:    QueryOrderSpec{Default: "rank", Sorts: []QuerySort{{Key: "rank", Expr: "rank"}}},
		MaxLimit: math.MaxInt,
	})
	require.ErrorContains(t, err, "MaxLimit")

	// ScopeColumns injects n.scope_id = $k on scoped sessions and omits it on unscoped sessions.
	q := DefineSQLList[cqRow, cqListArgs](reg, SQLListSpec{
		Name:      "notes_list",
		Select:    "SELECT n.id, n.rank, n.due_at <= @due_before::date AS due, coalesce(l.caption, '') AS caption FROM notes n LEFT JOIN labels l ON l.id = n.label_id AND @only_match::boolean",
		Where:     "n.visible OR n.pinned OR n.min_rank >= @min_rank",
		CountBase: "SELECT count(*) FROM notes n",
		Scope:     ScopeColumns("n.scope_id"),
		Filters: []SQLFilter{
			{Name: "search", SQL: "n.title ILIKE @search OR n.code ILIKE @search", Secret: true},
			{Name: "pinned_only", SQL: "n.pinned = true", When: "Pinned"},
			{Name: "range", SQL: "n.rank >= @min_val AND n.rank <= @max_val", When: "min_val"},
		},
		Order: QueryOrderSpec{
			Default:          "rank",
			DefaultDirection: SortDesc,
			Sorts: []QuerySort{
				{Key: "rank", Expr: "n.rank", Column: "rank"},
				{Key: "id", Expr: "n.id", Column: "id"},
			},
			TieBreaker: []QuerySortTerm{{Expr: "n.id", Column: "id"}},
		},
		MaxLimit: 100,
		Keyset:   true,
	})

	def := q.Definition()
	stmts := def.Statements
	require.Contains(t, stmts, "page")
	require.Contains(t, stmts, "unscoped.page")
	require.Contains(t, stmts, "all.page")
	require.Contains(t, stmts, "all.count")
	require.Contains(t, stmts, "unscoped.all.page")
	require.Contains(t, stmts, "filter.search.page")
	require.Contains(t, stmts, "filter.search.count")
	require.Contains(t, stmts, "unscoped.filter.search.count")
	require.Contains(t, stmts, "sort.id.page")
	require.Contains(t, stmts, "keyset.rank.first")
	require.Contains(t, stmts, "keyset.rank.after")
	require.True(t, def.StatementShapes["unscoped.page"].UnscopedOnly)
	require.False(t, def.StatementShapes["page"].UnscopedOnly)

	// CountBase includes min_rank ($1), scope ($2), search ($3 reused).
	require.Equal(t,
		"SELECT count(*) FROM notes n\nWHERE (n.visible OR n.pinned OR n.min_rank >= $1)\n  AND (n.scope_id = $2)\n  AND (n.title ILIKE $3 OR n.code ILIKE $3)",
		stmts["filter.search.count"],
	)
	// Unscoped variant omits scope predicate.
	require.Equal(t,
		"SELECT count(*) FROM notes n\nWHERE (n.visible OR n.pinned OR n.min_rank >= $1)\n  AND (n.title ILIKE $2 OR n.code ILIKE $2)",
		stmts["unscoped.filter.search.count"],
	)

	needle := "%needle%"
	minV, maxV := int64(2), int64(10)
	args := cqListArgs{
		DueBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		OnlyMatch: true,
		MinRank:   1,
		Search:    &needle,
		MinVal:    &minV,
		MaxVal:    &maxV,
	}

	var seenQueries []string
	var seenArgs [][]any
	sess := &queryArgRecorder{
		fakeSession: fakeSession{
			tenant: "t-7",
			scanFn: func(dest ...any) error { *dest[0].(*int64) = 2; return nil },
			eachRows: [][]any{
				{int64(2), int64(5), false, ""},
				{int64(1), int64(5), true, "blue"},
			},
		},
		onCall: func(sqlText string, a []any) {
			seenQueries = append(seenQueries, sqlText)
			seenArgs = append(seenArgs, a)
		},
	}

	got, total, err := q.Bind(sess).List(t.Context(), args, QueryPage{Size: 10, Offset: 0, Count: CountExact})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, got, 2)
	require.Len(t, seenQueries, 2)
	require.Equal(t, []any{int64(1), "t-7", "%needle%", int64(2), int64(10)}, seenArgs[0])
	require.Equal(t, []any{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), true, int64(1), "t-7", "%needle%", int64(2), int64(10), 10, 0}, seenArgs[1])

	// Unscoped session omits ScopeColumns predicate and passes no scope argument.
	seenQueries, seenArgs = nil, nil
	unscopedSess := &queryArgRecorder{
		fakeSession: fakeSession{unscoped: true, scanFn: sess.scanFn, eachRows: sess.eachRows},
		onCall: func(sqlText string, a []any) {
			seenQueries = append(seenQueries, sqlText)
			seenArgs = append(seenArgs, a)
		},
	}
	got, total, err = q.Bind(unscopedSess).List(t.Context(), args, QueryPage{Size: 10, Offset: 0, Count: CountExact})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, got, 2)
	require.NotContains(t, seenQueries[0], "scope_id")
	require.Equal(t, []any{int64(1), "%needle%", int64(2), int64(10)}, seenArgs[0])

	// Iter streams rows and closes early on break.
	var iterated []int64
	for row, iterErr := range q.Bind(sess).Iter(t.Context(), args, QueryOrder{}) {
		require.NoError(t, iterErr)
		iterated = append(iterated, row.ID)
		break
	}
	require.Equal(t, []int64{2}, iterated)

	// Invalid CountMode and wrong After type fail before I/O.
	seenQueries = nil
	_, _, err = q.Bind(sess).List(t.Context(), args, QueryPage{Size: 10, Count: CountMode(99)})
	require.ErrorContains(t, err, "CountMode")
	require.Empty(t, seenQueries)
	_, err = q.Bind(sess).ListKeyset(t.Context(), args, QueryKeyset{Limit: 1, After: []any{"wrong-type", int64(1)}})
	require.ErrorContains(t, err, "expected int64")
}

func TestSQLListSortExpressionParameters(t *testing.T) {
	reg := NewRegistry(RegistryConfig[customTenant]{})
	type capArgs struct {
		Cap string `db:"cap"`
	}
	for _, tc := range []struct{ name, primary, tie, wantErr string }{
		{"primary_parameter", "rank + @cap", "id", "Order.Sorts[\"rank\"]: sort Expr cannot contain parameter @cap"},
		{"tie_parameter", "rank", "id + @cap", "Order.TieBreaker[0]: sort Expr cannot contain parameter @cap"},
		{"quoted_and_commented", "rank /* @cap */", "id + length('@cap') - length($tag$@cap$tag$)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := TryDefineSQLList[cqRow, capArgs](reg, SQLListSpec{
				Name:   tc.name,
				Select: "SELECT id, rank, true AS due, @cap::text AS caption FROM notes",
				Scope:  ScopeGlobal(),
				Order: QueryOrderSpec{
					Default:    "rank",
					Sorts:      []QuerySort{{Key: "rank", Expr: tc.primary}},
					TieBreaker: []QuerySortTerm{{Expr: tc.tie}},
				},
				MaxLimit: 10,
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSQLListKeysetFixedDirectionSQL(t *testing.T) {
	const base = "SELECT id, rank, true AS due, '' AS caption FROM notes"
	for _, tc := range []struct {
		name           string
		fixed, request SortDirection
		wantSuffix     string
	}{
		{"ascending", SortAsc, SortDesc, "\nWHERE ((rank, id) > ($1, $2))\nORDER BY rank ASC, id ASC LIMIT $3"},
		{"descending", SortDesc, SortAsc, "\nWHERE ((rank, id) < ($1, $2))\nORDER BY rank DESC, id DESC LIMIT $3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry(RegistryConfig[customTenant]{})
			query := DefineSQLList[cqRow, NoArgs](reg, SQLListSpec{
				Name:   "by_rank",
				Select: base,
				Scope:  ScopeGlobal(),
				Order: QueryOrderSpec{
					Default:    "rank",
					Sorts:      []QuerySort{{Key: "rank", Expr: "rank", Column: "rank", Direction: tc.fixed}},
					TieBreaker: []QuerySortTerm{{Expr: "id", Column: "id", Direction: tc.fixed}},
				},
				Keyset: true, MaxLimit: 10,
			})
			var calls int
			session := &queryArgRecorder{onCall: func(statement string, args []any) {
				calls++
				require.Equal(t, base+tc.wantSuffix, statement)
				require.Equal(t, []any{int64(7), int64(2), 4}, args)
			}}
			rows := query.Bind(session)
			page := QueryKeyset{Direction: tc.request, Limit: 3, After: []any{int64(7), int64(2)}}
			_, err := rows.ListKeyset(t.Context(), NoArgs{}, page)
			require.NoError(t, err)
			page.Direction = SortDirection(99)
			_, err = rows.ListKeyset(t.Context(), NoArgs{}, page)
			require.ErrorContains(t, err, "invalid sort direction")
			require.Equal(t, 1, calls)
		})
	}
}

type queryArgRecorder struct {
	fakeSession
	onCall func(string, []any)
}

func (r *queryArgRecorder) Scan(ctx context.Context, q string, args []any, dest ...any) error {
	r.onCall(q, args)
	return r.fakeSession.Scan(ctx, q, args, dest...)
}

func (r *queryArgRecorder) Each(ctx context.Context, q string, args []any, dec func(func(...any) error) error) error {
	r.onCall(q, args)
	return r.fakeSession.Each(ctx, q, args, dec)
}

func (r *queryArgRecorder) ExecAuthorized(ctx context.Context, call AuthorizedStatement) (int64, error) {
	return r.Exec(ctx, call.shape.SQL, call.args...)
}

func (r *queryArgRecorder) ScanAuthorized(ctx context.Context, call AuthorizedStatement, dest ...any) error {
	return r.Scan(ctx, call.shape.SQL, call.args, dest...)
}

func (r *queryArgRecorder) EachAuthorized(ctx context.Context, call AuthorizedStatement, dec func(func(...any) error) error) error {
	return r.Each(ctx, call.shape.SQL, call.args, dec)
}

func TestSQLListMaxOffset(t *testing.T) {
	reg := NewRegistry(RegistryConfig[customTenant]{})
	spec := SQLListSpec{
		Name:     "page",
		Select:   "SELECT id, rank, due, caption FROM notes",
		Scope:    ScopeByRLS(),
		Order:    QueryOrderSpec{Default: "rank", Sorts: []QuerySort{{Key: "rank", Expr: "rank"}}},
		MaxLimit: 5, MaxOffset: -1,
	}
	_, err := TryDefineSQLList[cqRow, NoArgs](reg, spec)
	require.ErrorContains(t, err, "MaxOffset")
	sess := &queryArgRecorder{onCall: func(string, []any) { t.Fatal("unexpected database access") }}
	spec.MaxOffset = 10
	q := DefineSQLList[cqRow, NoArgs](reg, spec)
	for _, count := range []CountMode{CountExact, CountNone} {
		_, _, err := q.Bind(sess).List(t.Context(), NoArgs{}, QueryPage{Size: 1, Offset: 11, Count: count})
		require.ErrorContains(t, err, "exceeds MaxOffset 10")
	}
	var args []any
	sess.onCall = func(_ string, a []any) { args = a }
	_, _, err = q.Bind(sess).List(t.Context(), NoArgs{}, QueryPage{Size: 1, Offset: 10, Count: CountNone})
	require.NoError(t, err)
	require.Equal(t, []any{1, 10}, args)
	spec.Name = "uncapped"
	spec.MaxOffset = 0
	_, _, err = DefineSQLList[cqRow, NoArgs](reg, spec).Bind(sess).List(t.Context(), NoArgs{}, QueryPage{Size: 1, Offset: math.MaxInt, Count: CountNone})
	require.NoError(t, err)
	require.Equal(t, []any{1, math.MaxInt}, args)
}
