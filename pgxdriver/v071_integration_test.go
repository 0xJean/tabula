//go:build integration

package pgxdriver_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pgxdriver"
	"github.com/0xJean/tabula/sqlcheck"
)

type pgxDecimal string

func (d *pgxDecimal) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*d = "0"
	case string:
		*d = pgxDecimal(v)
	case []byte:
		*d = pgxDecimal(v)
	default:
		return errors.New("unsupported decimal scan")
	}
	return nil
}

func (d pgxDecimal) Value() (driver.Value, error) { return string(d), nil }

func TestV071StaticCRUDLeastPrivilegeAndVerifierPGX(t *testing.T) {
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn, "TABULA_TEST_DSN is required for integration tests")
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	ns := fmt.Sprintf("tabula_v071_%d", time.Now().UnixNano())
	table := ns + ".items"
	readerRole := ns + "_reader"
	patchRole := ns + "_patcher"
	upsertRole := ns + "_upserter"
	partialUpsertRole := ns + "_partial_upserter"
	pureInsertRole := ns + "_pure_inserter"
	insertRole := ns + "_inserter"
	deleteRole := ns + "_deleter"
	exec := func(query string) {
		t.Helper()
		_, err := pool.Exec(ctx, query)
		require.NoError(t, err, query)
	}
	allRoles := []string{readerRole, patchRole, upsertRole, partialUpsertRole, pureInsertRole, insertRole, deleteRole}
	for _, role := range allRoles {
		exec("CREATE ROLE " + role + " NOLOGIN")
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP ROLE "+role) })
	}
	exec("CREATE SCHEMA " + ns)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+ns+" CASCADE") })
	exec(`CREATE TABLE ` + table + ` (
		id bigserial PRIMARY KEY,
		scope_id text NOT NULL,
		code text NOT NULL,
		ext_key text,
		region text NOT NULL,
		state text NOT NULL DEFAULT 'open',
		note text,
		rank smallint,
		amount numeric(18,4),
		active boolean,
		tags text[],
		secret_hash text,
		version integer NOT NULL DEFAULT 1,
		released_at timestamptz,
		deleted_at timestamptz,
		UNIQUE (scope_id, code)
	)`)
	exec(`CREATE UNIQUE INDEX items_scope_ext_key_live_uidx ON ` + table + ` (scope_id, ext_key) WHERE deleted_at IS NULL AND ext_key IS NOT NULL`)
	exec("ALTER TABLE " + table + " ENABLE ROW LEVEL SECURITY")
	exec("ALTER TABLE " + table + " FORCE ROW LEVEL SECURITY")
	roleList := readerRole + ", " + patchRole + ", " + upsertRole + ", " + partialUpsertRole + ", " + pureInsertRole + ", " + insertRole + ", " + deleteRole
	exec(`CREATE POLICY items_scope_policy ON ` + table + ` FOR ALL TO ` + roleList +
		` USING (scope_id = current_setting('demo.scope', true)) WITH CHECK (scope_id = current_setting('demo.scope', true))`)

	exec("GRANT USAGE ON SCHEMA " + ns + " TO " + roleList)
	exec("GRANT SELECT (id, scope_id, code, ext_key, region, state, note, rank, amount, active, tags, secret_hash, version, released_at, deleted_at) ON " + table + " TO " + readerRole)
	exec("GRANT SELECT (code, state, version, released_at, deleted_at), UPDATE (state, note, version, released_at) ON " + table + " TO " + patchRole)
	exec("GRANT INSERT (scope_id, code, ext_key, region, state, note, rank, amount, active, tags, secret_hash, version, released_at), SELECT (scope_id, code, state, note, id), UPDATE (state, note) ON " + table + " TO " + upsertRole)
	exec("GRANT USAGE ON SEQUENCE " + table + "_id_seq TO " + upsertRole)
	exec("GRANT INSERT (scope_id, code, ext_key, region, state, note, rank, amount, active, tags, secret_hash, version, released_at), SELECT (scope_id, ext_key, deleted_at, id, note) ON " + table + " TO " + partialUpsertRole)
	exec("GRANT USAGE ON SEQUENCE " + table + "_id_seq TO " + partialUpsertRole)
	exec("GRANT INSERT (scope_id, code, ext_key, region, state, note, rank, amount, active, tags, secret_hash, version, released_at) ON " + table + " TO " + pureInsertRole)
	exec("GRANT USAGE ON SEQUENCE " + table + "_id_seq TO " + pureInsertRole)
	exec("GRANT INSERT (scope_id, code, ext_key, region, state, note, rank, amount, active, tags, secret_hash, version, released_at), SELECT (id, note) ON " + table + " TO " + insertRole)
	exec("GRANT USAGE ON SEQUENCE " + table + "_id_seq TO " + insertRole)
	exec("GRANT DELETE, SELECT (region, deleted_at) ON " + table + " TO " + deleteRole)

	type rlsScope string
	type rlsItem struct {
		ID         int64      `db:"id,key,serial"`
		ScopeID    string     `db:"scope_id"`
		Code       string     `db:"code"`
		ExtKey     *string    `db:"ext_key"`
		Region     string     `db:"region"`
		State      string     `db:"state"`
		Note       string     `db:"note,coalesce"`
		Rank       int16      `db:"rank,coalesce"`
		Amount     pgxDecimal `db:"amount,coalesce"`
		Active     bool       `db:"active,coalesce"`
		Tags       []string   `db:"tags,array,coalesce"`
		SecretHash string     `db:"secret_hash,coalesce,secret"`
		Version    int        `db:"version,version"`
		ReleasedAt *time.Time `db:"released_at"`
		DeletedAt  *time.Time `db:"deleted_at,deleted"`
	}

	key := tabula.NewSessionKey()
	reg := tabula.NewRegistry(tabula.RegistryConfig[rlsScope]{
		ArrayColumn:  pgxdriver.ArrayColumn,
		SessionKey:   key,
		Deny:         tabula.DenyLegacySQL,
		TypeFamilies: []tabula.TypeFamily{tabula.TypeFamilyOf[pgxDecimal]("numeric")},
	})

	items := tabula.Define(reg, tabula.TableSpec[rlsItem, int64]{
		Name:                  table,
		RelationScope:         tabula.ByRLS(),
		AllowDelete:           true,
		OmitDefaultStatements: true,
	})

	type codeRegionArgs struct {
		Code   string `db:"code"`
		Region string `db:"region"`
	}
	type patchArgs struct {
		Code          string     `db:"code"`
		State         string     `db:"state"`
		ExpectedState string     `db:"expected_state"`
		Note          string     `db:"note"`
		Version       int        `db:"version"`
		ExpectedVer   int        `db:"expected_version"`
		ReleasedAt    *time.Time `db:"released_at"`
	}
	type regionArgs struct {
		Region string `db:"region"`
	}

	lookup := tabula.DefineLookup[rlsItem, int64, codeRegionArgs](items, "by_code_region", tabula.LookupSpec{
		Where: []string{"code", "region"},
	})
	patch := tabula.DefinePatch[rlsItem, int64, patchArgs](items, "advance_state", tabula.PatchSpec{
		Set:   []string{"state", "note", "version", "released_at"},
		Where: []string{"code"},
		WhereParams: []tabula.ColumnParam{
			{Column: "state", Param: "expected_state"},
			{Column: "version", Param: "expected_version"},
		},
		IsNull: []string{"released_at"},
	})
	upsert := items.DefineUpsert("put_item", tabula.UpsertSpec{
		Conflict:  []string{"scope_id", "code"},
		Update:    []string{"state", "note"},
		Returning: []string{"id", "note"},
	})
	upsertPartial := items.DefineUpsert("put_ext_key", tabula.UpsertSpec{
		Conflict:          []string{"scope_id", "ext_key"},
		ConflictIsNull:    []string{"deleted_at"},
		ConflictIsNotNull: []string{"ext_key"},
		Returning:         []string{"id", "note"},
	})
	insertPure := tabula.DefineInsert(items, "insert_pure", tabula.InsertSpec{})
	insertRet := tabula.DefineInsert(items, "insert_ret", tabula.InsertSpec{
		Returning: []string{"id", "note"},
	})
	purge := tabula.DefineDeleteBy[rlsItem, int64, regionArgs](items, "purge_deleted", tabula.DeleteSpec{
		Where:     []string{"region"},
		IsNotNull: []string{"deleted_at"},
	})

	work := sqlcheck.RoleStatements{}
	work.AddDefinitions(readerRole, lookup.Definition())
	work.AddDefinitions(patchRole, patch.Definition())
	work.AddDefinitions(upsertRole, upsert.Definition())
	work.AddDefinitions(partialUpsertRole, upsertPartial.Definition())
	work.AddDefinitions(pureInsertRole, insertPure.Definition())
	work.AddDefinitions(insertRole, insertRet.Definition())
	work.AddDefinitions(deleteRole, purge.Definition())

	verifier := pgxdriver.SQLVerifier(pool)
	findings, err := sqlcheck.VerifyRoleStatementsUsing(ctx, verifier, work)
	require.NoError(t, err)
	require.Empty(t, findings)

	coverage, err := sqlcheck.CheckPolicyCoverage(ctx, db, work)
	require.NoError(t, err)
	require.Empty(t, coverage)

	for _, check := range []struct {
		role string
		def  tabula.Definition
	}{
		{readerRole, lookup.Definition()},
		{patchRole, patch.Definition()},
		{upsertRole, upsert.Definition()},
		{partialUpsertRole, upsertPartial.Definition()},
		{pureInsertRole, insertPure.Definition()},
		{insertRole, insertRet.Definition()},
		{deleteRole, purge.Definition()},
	} {
		needs, empty := sqlcheck.CollectPrivilegeNeeds([]tabula.Definition{check.def})
		require.Empty(t, empty)
		missing, extra, err := sqlcheck.CheckRolePrivileges(ctx, db, needs, check.role)
		require.NoError(t, err)
		require.Empty(t, missing, check.role)
		require.Empty(t, extra, check.role)

		ready, err := work.Readiness(check.role)
		require.NoError(t, err)
		missReq, err := sqlcheck.CheckReadiness(ctx, db, check.role, ready)
		require.NoError(t, err)
		require.Empty(t, missReq, check.role)
	}

	families := sqlcheck.DefaultTypeFamilies()
	families["pgxdriver_test.pgxDecimal"] = []string{"numeric"}
	schemaFails, err := sqlcheck.VerifySchema(ctx, db, reg.Defined(), families)
	require.NoError(t, err)
	require.Empty(t, schemaFails)

	violations := sqlcheck.CheckRestrictedSelectColumns(reg.Defined(), []sqlcheck.RestrictedColumnRule{
		{Relation: table, Column: "secret_hash"},
	})
	require.Len(t, violations, 1)
	require.Equal(t, "by_code_region", violations[0].Statement)

	allowedViolations := sqlcheck.CheckRestrictedSelectColumns(reg.Defined(), []sqlcheck.RestrictedColumnRule{
		{Relation: table, Column: "secret_hash", AllowedStatements: []string{table + ".by_code_region"}},
	})
	require.Empty(t, allowedViolations)

	makeRunner := func(role string) *pgxdriver.Runner[rlsScope] {
		t.Helper()
		policy := pgxdriver.ScopePolicy[rlsScope]{
			ManagedVars: []string{"demo.scope"},
			ScopeVars:   func(s rlsScope) map[string]string { return map[string]string{"demo.scope": string(s)} },
		}
		r, err := pgxdriver.NewRunner(pool, policy, pgxdriver.RunnerOptions{
			Role:         role,
			SessionKey:   key,
			SQLAuthority: reg.SQLAuthority(),
		})
		require.NoError(t, err)
		return r
	}

	upsertRunner := makeRunner(upsertRole)
	partialUpsertRunner := makeRunner(partialUpsertRole)
	pureInsertRunner := makeRunner(pureInsertRole)
	insertRunner := makeRunner(insertRole)
	readerRunner := makeRunner(readerRole)
	patchRunner := makeRunner(patchRole)
	deleteRunner := makeRunner(deleteRole)

	exec("INSERT INTO " + table + ` (scope_id, code, region, state, note, rank, amount, active, tags, secret_hash, version)
		VALUES ('s1', 'NULLROW', 'us', 'open', NULL, NULL, NULL, NULL, NULL, NULL, 1)`)
	exec("INSERT INTO " + table + ` (scope_id, code, region, state, version, deleted_at)
		VALUES ('s1', 'OLDROW', 'eu', 'archived', 1, now())`)

	require.NoError(t, upsertRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		_, err := items.Bind(s).Get(ctx, 1)
		require.ErrorIs(t, err, tabula.ErrLegacySQL)

		row := rlsItem{ScopeID: "s1", Code: "A1", Region: "us", State: "open", Note: "v1", Rank: 4, Amount: "25.5000", Active: true, Tags: []string{"k1"}, SecretHash: "h1", Version: 1}
		changed, err := items.Bind(s).Upsert(ctx, upsert, &row)
		require.NoError(t, err)
		require.True(t, changed)
		require.Positive(t, row.ID)
		require.Equal(t, "v1", row.Note)

		row.Note = "v2"
		changed, err = items.Bind(s).Upsert(ctx, upsert, &row)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "v2", row.Note)
		return nil
	}))

	require.NoError(t, readerRunner.WithinReadOnly(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		nullRow, err := lookup.Bind(s).One(ctx, codeRegionArgs{Code: "NULLROW", Region: "us"})
		require.NoError(t, err)
		require.Equal(t, "", nullRow.Note)
		require.Equal(t, int16(0), nullRow.Rank)
		require.Equal(t, pgxDecimal("0"), nullRow.Amount)
		require.False(t, nullRow.Active)
		require.Empty(t, nullRow.Tags)
		require.Equal(t, "", nullRow.SecretHash)

		a1, err := lookup.Bind(s).One(ctx, codeRegionArgs{Code: "A1", Region: "us"})
		require.NoError(t, err)
		require.Equal(t, "v2", a1.Note)
		require.Equal(t, pgxDecimal("25.5000"), a1.Amount)

		exists, err := lookup.Bind(s).Exists(ctx, codeRegionArgs{Code: "A1", Region: "us"})
		require.NoError(t, err)
		require.True(t, exists)
		cnt, err := lookup.Bind(s).Count(ctx, codeRegionArgs{Code: "A1", Region: "us"})
		require.NoError(t, err)
		require.EqualValues(t, 1, cnt)
		return nil
	}))

	require.NoError(t, readerRunner.WithinReadOnly(ctx, "s2", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		got, err := lookup.Bind(s).Get(ctx, codeRegionArgs{Code: "A1", Region: "us"})
		require.NoError(t, err)
		require.Nil(t, got)
		return nil
	}))

	require.NoError(t, patchRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		now := time.Now().UTC().Truncate(time.Microsecond)
		err := patch.Bind(s).ExecOne(ctx, patchArgs{
			Code: "A1", State: "done", ExpectedState: "stale", Note: "done-note",
			Version: 2, ExpectedVer: 1, ReleasedAt: &now,
		})
		require.ErrorIs(t, err, tabula.ErrNotFound)

		err = patch.Bind(s).ExecOne(ctx, patchArgs{
			Code: "A1", State: "done", ExpectedState: "open", Note: "done-note",
			Version: 2, ExpectedVer: 1, ReleasedAt: &now,
		})
		require.NoError(t, err)
		return nil
	}))

	require.NoError(t, deleteRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		n, err := purge.Bind(s).Exec(ctx, regionArgs{Region: "eu"})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		return nil
	}))

	require.NoError(t, pureInsertRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		row := rlsItem{ScopeID: "s1", Code: "PURE1", Region: "us", State: "open", Note: "p1", Amount: "1.0000", Version: 1}
		require.NoError(t, insertPure.Bind(s).Exec(ctx, &row))
		return nil
	}))
	err = pureInsertRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		dup := rlsItem{ScopeID: "s1", Code: "PURE1", Region: "us", State: "open", Note: "p2", Amount: "1.0000", Version: 1}
		return insertPure.Bind(s).Exec(ctx, &dup)
	})
	require.ErrorIs(t, err, tabula.ErrUnique)
	require.Equal(t, "23505", tabula.SQLState(err))

	require.NoError(t, insertRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		row := rlsItem{ScopeID: "s1", Code: "RET1", Region: "us", State: "open", Amount: "2.0000", Version: 1}
		require.NoError(t, insertRet.Bind(s).Exec(ctx, &row))
		require.Positive(t, row.ID)
		require.Equal(t, "", row.Note)

		batch := []rlsItem{
			{ScopeID: "s1", Code: "RET2", Region: "us", State: "open", Note: "b1", Amount: "3.0000", Version: 1},
			{ScopeID: "s1", Code: "RET3", Region: "us", State: "open", Note: "b2", Amount: "4.0000", Version: 1},
		}
		n, err := insertRet.Bind(s).ExecMany(ctx, batch)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		require.Positive(t, batch[0].ID)
		require.Positive(t, batch[1].ID)
		require.Equal(t, "b2", batch[1].Note)
		return nil
	}))

	require.NoError(t, partialUpsertRunner.Within(ctx, "s1", func(ctx context.Context, s *pgxdriver.Session[rlsScope]) error {
		ext := "ext-unique-1"
		first := rlsItem{ScopeID: "s1", Code: "EXT1", ExtKey: &ext, Region: "us", State: "open", Note: "first", Amount: "5.0000", Version: 1}
		changed, err := items.Bind(s).Upsert(ctx, upsertPartial, &first)
		require.NoError(t, err)
		require.True(t, changed)
		require.Positive(t, first.ID)

		dup := rlsItem{ScopeID: "s1", Code: "EXT2", ExtKey: &ext, Region: "us", State: "open", Note: "dup", Amount: "5.0000", Version: 1}
		changed, err = items.Bind(s).Upsert(ctx, upsertPartial, &dup)
		require.NoError(t, err)
		require.False(t, changed)

		nullA := rlsItem{ScopeID: "s1", Code: "NULLEXT1", ExtKey: nil, Region: "us", State: "open", Amount: "5.0000", Version: 1}
		changed, err = items.Bind(s).Upsert(ctx, upsertPartial, &nullA)
		require.NoError(t, err)
		require.True(t, changed)

		nullB := rlsItem{ScopeID: "s1", Code: "NULLEXT2", ExtKey: nil, Region: "us", State: "open", Amount: "5.0000", Version: 1}
		changed, err = items.Bind(s).Upsert(ctx, upsertPartial, &nullB)
		require.NoError(t, err)
		require.True(t, changed)
		return nil
	}))
}
