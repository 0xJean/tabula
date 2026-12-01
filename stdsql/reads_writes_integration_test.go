//go:build integration

package stdsql_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pqdriver"
	"github.com/0xJean/tabula/stdsql"
	"github.com/stretchr/testify/require"
)

func TestScopedReadsAndBatchWrites(t *testing.T) {
	type tenant string
	type job struct {
		ID       int64      `db:"id,key"`
		Tenant   tenant     `db:"tenant,scope"`
		Attempts int        `db:"attempts"`
		Updated  *time.Time `db:"updated"`
	}
	ctx := t.Context()
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	name := fmt.Sprintf("jobs_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE TABLE "+name+"(id bigint PRIMARY KEY, tenant text NOT NULL, attempts integer NOT NULL, updated timestamptz)")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE " + name) })
	reg := tabula.NewRegistry(tabula.RegistryConfig[tenant]{})
	tbl := tabula.Define(reg, tabula.TableSpec[job, int64]{Name: name, Order: "id", AllowDelete: true})
	router, err := stdsql.NewRunner(db, stdsql.ScopePolicy[tenant]{
		IsUnscoped: func(s tenant) bool { return s == "all" },
	}, stdsql.RunnerOptions{
		Unscoped: stdsql.UnscopedReadWrite,
		Statements: tabula.StatementPolicy{
			Read: []string{"select"}, Write: []string{"insert", "update", "delete"}, RequireReturning: true,
		},
		SQLAuthority: reg.SQLAuthority(),
	})
	require.NoError(t, err)
	type bumpArgs struct {
		ID    int64 `db:"id"`
		Delta int   `db:"delta"`
	}
	bumpJob := tabula.DefineSQLExec[bumpArgs](reg, tabula.SQLSpec{
		Name:  name + ".bump",
		SQL:   "UPDATE " + name + " SET attempts = attempts + @delta, updated = now() WHERE id = @id AND tenant_id = @tenant",
		Scope: tabula.ScopeParam("tenant"),
	})
	lockNext := tabula.DefineSQL[job, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  name + ".lock_next",
		SQL:   "SELECT " + tbl.Cols() + " FROM " + name + " WHERE tenant_id = @tenant ORDER BY id LIMIT 1 FOR UPDATE",
		Scope: tabula.ScopeParam("tenant"),
	})
	claimSkip := tabula.DefineSQL[job, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  name + ".claim_skip",
		SQL:   "SELECT " + tbl.Cols() + " FROM " + name + " WHERE tenant_id = @tenant ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED",
		Scope: tabula.ScopeParam("tenant"),
	})
	claimNoWait := tabula.DefineSQL[job, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  name + ".claim_nowait",
		SQL:   "SELECT " + tbl.Cols() + " FROM " + name + " WHERE tenant_id = @tenant ORDER BY id LIMIT 1 FOR UPDATE NOWAIT",
		Scope: tabula.ScopeParam("tenant"),
	})
	lockShare := tabula.DefineSQL[job, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  name + ".lock_share",
		SQL:   "SELECT " + tbl.Cols() + " FROM " + name + " WHERE tenant_id = @tenant ORDER BY id LIMIT 1 FOR SHARE",
		Scope: tabula.ScopeParam("tenant"),
	})
	type maxAttemptsRow struct {
		Max *int `db:"max_attempts"`
	}
	maxAttemptsQ := tabula.DefineSQL[maxAttemptsRow, tabula.NoArgs](reg, tabula.SQLSpec{
		Name:  name + ".max_attempts",
		SQL:   "SELECT max(attempts) AS max_attempts FROM " + name + " WHERE tenant_id = @tenant",
		Scope: tabula.ScopeParam("tenant"),
	})
	require.NoError(t, router.Within(ctx, "a", func(ctx context.Context, s *stdsql.Session[tenant]) error {
		for _, args := range [][]any{nil, {1}} {
			query := "SELECT 1; SELECT 2"
			if len(args) > 0 {
				query = "SELECT $1::int; SELECT 2"
			}
			_, err := s.Exec(ctx, query, args...)
			require.ErrorIs(t, err, tabula.ErrForbiddenStatement)
			require.ErrorIs(t, s.Scan(ctx, query, args, new(int)), tabula.ErrForbiddenStatement)
			require.ErrorIs(t, s.Each(ctx, query, args, nil), tabula.ErrForbiddenStatement)
			require.ErrorIs(t, s.Returning(ctx, query, args, new(int)), tabula.ErrForbiddenStatement)
		}
		return s.Scan(ctx, "SELECT 1", nil, new(int))
	}))
	plan := tbl.DefineUpsert("up", tabula.UpsertSpec{Conflict: []string{"id"}, Update: []string{"attempts"}, Returning: []string{"updated"}})
	skip := tbl.DefineUpsert("skip", tabula.UpsertSpec{Conflict: []string{"id"}})
	within := func(scope tenant, fn func(*stdsql.Session[tenant], *tabula.Rows[job, int64, tenant]) error) error {
		return router.Within(ctx, scope, func(_ context.Context, s *stdsql.Session[tenant]) error { return fn(s, tbl.Bind(s)) })
	}
	require.NoError(t, within("all", func(_ *stdsql.Session[tenant], r *tabula.Rows[job, int64, tenant]) error {
		return r.InsertMany(ctx, []job{{ID: 1, Tenant: "a"}, {ID: 2, Tenant: "a"}, {ID: 3, Tenant: "b"}})
	}))
	require.NoError(t, within("a", func(s *stdsql.Session[tenant], r *tabula.Rows[job, int64, tenant]) error {
		other, err := r.Get(ctx, 3)
		require.NoError(t, err)
		require.Nil(t, other)
		require.ErrorIs(t, r.Delete(ctx, 3), tabula.ErrConflict)
		wrong := job{ID: 3, Tenant: "b"}
		require.ErrorIs(t, r.Insert(ctx, &wrong), tabula.ErrScopeMismatch)
		require.ErrorIs(t, r.Save(ctx, wrong), tabula.ErrScopeMismatch)
		n, err := r.UpsertMany(ctx, plan, []job{{ID: 1, Tenant: "a", Attempts: 2}, {ID: 3, Tenant: "a", Attempts: 9}})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = r.UpsertMany(ctx, skip, []job{{ID: 1, Tenant: "a"}, {ID: 4, Tenant: "a"}})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = bumpJob.Bind(s).Exec(ctx, bumpArgs{ID: 1, Delta: 3})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		got, err := r.Get(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, 5, got.Attempts)
		require.NotNil(t, got.Updated)
		n, err = bumpJob.Bind(s).Exec(ctx, bumpArgs{ID: 3, Delta: 1})
		require.NoError(t, err)
		require.Zero(t, n)
		return nil
	}))

	// Hold a lock in a fresh transaction. No earlier write locks this row.
	require.NoError(t, within("a", func(s *stdsql.Session[tenant], r *tabula.Rows[job, int64, tenant]) error {
		var claimed int64
		for j, err := range lockNext.Bind(s).Iter(ctx, tabula.NoArgs{}) {
			require.NoError(t, err)
			claimed = j.ID
			_, err = r.Get(ctx, j.ID)
			require.ErrorIs(t, err, tabula.ErrSessionBusy)
			break
		}
		require.EqualValues(t, 1, claimed)
		// The first cursor is closed. Its row lock is held until commit.
		// Open an independent transaction explicitly with WithoutTransaction.
		err = router.Within(tabula.WithoutTransaction(ctx), "a", func(wCtx context.Context, ws *stdsql.Session[tenant]) error {
			got, ok, err := claimSkip.Bind(ws).First(wCtx, tabula.NoArgs{})
			require.NoError(t, err)
			require.True(t, ok)
			require.EqualValues(t, 2, got.ID)
			_, err = claimNoWait.Bind(ws).All(wCtx, tabula.NoArgs{})
			return err
		})
		require.Equal(t, "55P03", tabula.SQLState(err))
		got, err := r.Get(ctx, 1)
		require.NoError(t, err)
		require.NotNil(t, got)
		return nil
	}))

	require.NoError(t, within("a", func(s *stdsql.Session[tenant], r *tabula.Rows[job, int64, tenant]) error {
		row := job{ID: 5, Tenant: "a"}
		require.NoError(t, r.Insert(ctx, &row))
		row.Attempts = 7
		require.NoError(t, r.SaveReturning(ctx, &row, "attempts"))
		changed, err := r.Upsert(ctx, plan, &row)
		require.NoError(t, err)
		require.True(t, changed)
		agg, err := maxAttemptsQ.Bind(s).One(ctx, tabula.NoArgs{})
		require.NoError(t, err)
		require.NotNil(t, agg.Max)
		require.Equal(t, 7, *agg.Max)
		list, err := r.All(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, list)
		return r.Delete(ctx, row.ID)
	}))

	direct, err := stdsql.Direct("postgres", dsn, stdsql.ScopePolicy[tenant]{}, stdsql.DirectSQLAuthority(reg.SQLAuthority()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = direct.Close() })
	direct.SetMaxOpenConns(4)
	direct.SetMaxIdleConns(2)
	direct.SetConnMaxLifetime(5 * time.Minute)
	direct.SetConnMaxIdleTime(time.Minute)
	require.Equal(t, 4, direct.Stats().MaxOpenConnections)
	sess := direct.Session("a")
	require.ErrorIs(t, sess.Scan(ctx, "SELECT 1; SELECT 2", nil), tabula.ErrReadOnly)
	r := tbl.Bind(sess)
	got, err := r.Get(ctx, 3)
	require.NoError(t, err)
	require.Nil(t, got)
	_, err = bumpJob.Bind(sess).Exec(ctx, bumpArgs{ID: 1, Delta: 1})
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	_, err = r.Lock(ctx, 1)
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	_, err = lockShare.Bind(sess).All(ctx, tabula.NoArgs{})
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	var on bool
	require.NoError(t, sess.Scan(ctx, "SELECT current_setting('transaction_read_only')::bool", nil, &on))
	require.True(t, on)
	var n int
	err = sess.Scan(ctx, "WITH changed AS (UPDATE "+name+" SET attempts = 0 RETURNING id) SELECT count(*) FROM changed", nil, &n)
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	require.Equal(t, "25006", tabula.SQLState(err))
	_, err = stdsql.Direct("postgres", dsn, stdsql.ScopePolicy[tenant]{ManagedVars: []string{"demo.tenant"}})
	require.Error(t, err)
}

func TestArrayAndNetworkProjection(t *testing.T) {
	type flag bool
	type Projection struct {
		Flags    []flag       `db:"flags,array"`
		Numbers  []int32      `db:"nums,array"`
		Rates    []float64    `db:"rates,array"`
		Host     netip.Addr   `db:"host"`
		Network  netip.Prefix `db:"network"`
		Optional *netip.Addr  `db:"optional"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{ArrayColumn: pqdriver.ArrayColumn})
	roundTrip := tabula.DefineSQL[Projection, Projection](reg, tabula.SQLSpec{
		Name: "types_roundtrip",
		SQL:  "SELECT @flags::boolean[], @nums::integer[], @rates::float8[], @host::inet, @network::cidr, @optional::inet",
	})
	badHost := tabula.DefineSQL[Projection, tabula.NoArgs](reg, tabula.SQLSpec{
		Name: "types_bad_host",
		SQL:  "SELECT NULL,NULL,NULL,'192.0.2.1/24'::inet,NULL,NULL",
	})
	pool, err := stdsql.Direct("postgres", os.Getenv("TABULA_TEST_DSN"), stdsql.NoScopePolicy(), stdsql.DirectSQLAuthority(reg.SQLAuthority()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	input := Projection{Flags: []flag{true, false}, Numbers: []int32{}, Rates: []float64{1.25}, Host: netip.MustParseAddr("192.0.2.1"), Network: netip.MustParsePrefix("2001:db8::/48")}
	var seen int
	for row, err := range roundTrip.Bind(pool.Session(struct{}{})).Iter(t.Context(), input) {
		require.NoError(t, err)
		require.Equal(t, input, row)
		seen++
	}
	require.Equal(t, 1, seen)
	seen = 0
	for _, err := range badHost.Bind(pool.Session(struct{}{})).Iter(t.Context(), tabula.NoArgs{}) {
		require.Error(t, err)
		seen++
	}
	require.Equal(t, 1, seen)
}

func TestUpsertManyRollsBackEarlierChunks(t *testing.T) {
	type item struct {
		ID       int64 `db:"id,key"`
		Quantity int   `db:"qty"`
	}
	ctx := t.Context()
	db, err := sql.Open("postgres", os.Getenv("TABULA_TEST_DSN"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	name := fmt.Sprintf("chunked_items_%d", time.Now().UnixNano())
	_, err = db.ExecContext(ctx, "CREATE TABLE "+name+" (id bigint PRIMARY KEY, qty integer CHECK(qty >= 0))")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE " + name) })
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	table := tabula.Define(reg, tabula.TableSpec[item, int64]{Name: name})
	plan := table.DefineUpsert("upsert", tabula.UpsertSpec{Conflict: []string{"id"}, Update: []string{"qty"}})
	batch := make([]item, 32768) // Two parameters per row exceed the protocol limit by one.
	for i := range batch {
		batch[i] = item{ID: int64(i), Quantity: 1}
	}
	runner, err := stdsql.NewRunner(db, stdsql.NoScopePolicy(), stdsql.RunnerOptions{})
	require.NoError(t, err)
	save := func() error {
		return runner.Within(ctx, struct{}{}, func(ctx context.Context, s *stdsql.Session[struct{}]) error {
			n, err := table.Bind(s).UpsertMany(ctx, plan, batch)
			if err == nil {
				require.EqualValues(t, len(batch), n)
			}
			return err
		})
	}
	batch[len(batch)-1].Quantity = -1
	require.ErrorIs(t, save(), tabula.ErrCheck)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+name).Scan(&count))
	require.Zero(t, count)
	batch[len(batch)-1].Quantity = 1
	require.NoError(t, save())
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+name).Scan(&count))
	require.Equal(t, len(batch), count)
}
