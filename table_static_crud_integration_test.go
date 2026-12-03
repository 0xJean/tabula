//go:build integration

package tabula_test

import (
	"context"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pqdriver"
	"github.com/0xJean/tabula/sqlcheck"
	"github.com/0xJean/tabula/stdsql"
)

type pgDecimal string

func (d *pgDecimal) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*d = "0"
	case string:
		*d = pgDecimal(v)
	case []byte:
		*d = pgDecimal(v)
	default:
		return errors.New("unsupported decimal scan")
	}
	return nil
}

func (d pgDecimal) Value() (driver.Value, error) { return string(d), nil }

func TestStaticTableCRUDAndCoalesceAgainstPostgres(t *testing.T) {
	db, schema := openIntegrationDB(t)
	ctx := t.Context()

	tableName := schema + ".items"
	_, err := db.ExecContext(ctx, `
		CREATE TABLE `+tableName+` (
			id bigserial PRIMARY KEY,
			tenant_id text NOT NULL,
			code text NOT NULL,
			ext_key text,
			region text NOT NULL,
			state text NOT NULL DEFAULT 'open',
			note text,
			rank smallint,
			amount numeric(18,4),
			active boolean,
			tags text[],
			extra text,
			version integer NOT NULL DEFAULT 1,
			released_at timestamptz,
			deleted_at timestamptz,
			UNIQUE (tenant_id, code, region)
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE UNIQUE INDEX items_tenant_ext_key_uidx ON `+tableName+` (tenant_id, ext_key) WHERE ext_key IS NOT NULL`)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		INSERT INTO `+tableName+` (tenant_id, code, region, state, note, rank, amount, active, tags, extra, version)
		VALUES
			('t1', 'C1', 'us', 'open', NULL, NULL, NULL, NULL, NULL, NULL, 1),
			('t1', 'C2', 'us', 'open', 'filled', 7, 12.5000, true, ARRAY['alpha','beta'], 'present', 1),
			('t1', 'C3', 'eu', 'closed', NULL, 2, 0.0000, false, ARRAY[]::text[], NULL, 1),
			('t2', 'C1', 'us', 'open', 'other-tenant', 5, 9.0000, true, ARRAY['t2'], 'other', 1)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO `+tableName+` (tenant_id, code, region, state, version, deleted_at)
		VALUES ('t1', 'C4', 'eu', 'archived', 1, now())`)
	require.NoError(t, err)

	type scopeID string
	type itemRow struct {
		ID         int64      `db:"id,key,serial"`
		Tenant     scopeID    `db:"tenant_id,scope"`
		Code       string     `db:"code"`
		ExtKey     *string    `db:"ext_key"`
		Region     string     `db:"region"`
		State      string     `db:"state"`
		Note       string     `db:"note,coalesce"`
		Rank       int16      `db:"rank,coalesce"`
		Amount     pgDecimal  `db:"amount,coalesce"`
		Active     bool       `db:"active,coalesce"`
		Tags       []string   `db:"tags,array,coalesce"`
		Extra      string     `db:"-"`
		Version    int        `db:"version,version"`
		ReleasedAt *time.Time `db:"released_at"`
		DeletedAt  *time.Time `db:"deleted_at,deleted"`
	}

	key := tabula.NewSessionKey()
	reg := tabula.NewRegistry(tabula.RegistryConfig[scopeID]{
		ScopeID:      func(s scopeID) any { return string(s) },
		ArrayArg:     pqdriver.Array,
		ArrayColumn:  pqdriver.ArrayColumn,
		SessionKey:   key,
		Deny:         tabula.DenyLegacySQL,
		TypeFamilies: []tabula.TypeFamily{tabula.TypeFamilyOf[pgDecimal]("numeric")},
	})

	items := tabula.Define(reg, tabula.TableSpec[itemRow, int64]{
		Name:        tableName,
		Order:       "id ASC",
		AllowDelete: true,
		Columns: []tabula.Column[itemRow]{
			tabula.Col("extra", func(r *itemRow) any { return &r.Extra }).CoalesceZero(),
		},
	})

	type codeRegionArgs struct {
		Code   string `db:"code"`
		Region string `db:"region"`
	}
	type regionArgs struct {
		Region string `db:"region"`
	}
	type casArgs struct {
		Code          string     `db:"code"`
		Region        string     `db:"region"`
		State         string     `db:"state"`
		ExpectedState string     `db:"expected_state"`
		Version       int        `db:"version"`
		ExpectedVer   int        `db:"expected_version"`
		ReleasedAt    *time.Time `db:"released_at"`
	}

	byCodeRegion := tabula.DefineLookup[itemRow, int64, codeRegionArgs](items, "by_code_region", tabula.LookupSpec{
		Where: []string{"code", "region"},
	})
	lockByCodeRegion := tabula.DefineLookup[itemRow, int64, codeRegionArgs](items, "lock_by_code_region", tabula.LookupSpec{
		Where:     []string{"code", "region"},
		ForUpdate: true,
	})
	byRegion := tabula.DefineLookup[itemRow, int64, regionArgs](items, "by_region", tabula.LookupSpec{
		Where:  []string{"region"},
		IsNull: []string{"released_at"},
		Order:  "code ASC",
		Limit:  10,
	})
	deletedInRegion := tabula.DefineLookup[itemRow, int64, regionArgs](items, "deleted_in_region", tabula.LookupSpec{
		Where:          []string{"region"},
		IsNotNull:      []string{"deleted_at"},
		IncludeDeleted: true,
	})
	transition := tabula.DefinePatch[itemRow, int64, casArgs](items, "transition", tabula.PatchSpec{
		Set:   []string{"state", "version", "released_at"},
		Where: []string{"code", "region"},
		WhereParams: []tabula.ColumnParam{
			{Column: "state", Param: "expected_state"},
			{Column: "version", Param: "expected_version"},
		},
		IsNull: []string{"released_at"},
	})
	purgeDeleted := tabula.DefineDeleteBy[itemRow, int64, regionArgs](items, "purge_deleted", tabula.DeleteSpec{
		Where:     []string{"region"},
		IsNotNull: []string{"deleted_at"},
	})
	insertPure := tabula.DefineInsert(items, "insert_pure", tabula.InsertSpec{})
	upsertExt := items.DefineUpsert("put_ext", tabula.UpsertSpec{
		Conflict:          []string{"tenant_id", "ext_key"},
		ConflictIsNotNull: []string{"ext_key"},
	})

	families := sqlcheck.DefaultTypeFamilies()
	families["tabula_test.scopeID"] = []string{"text"}
	families["tabula_test.pgDecimal"] = []string{"numeric"}
	schemaFails, err := sqlcheck.VerifySchema(ctx, db, reg.Defined(), families)
	require.NoError(t, err)
	require.Empty(t, schemaFails)

	stmtFails, err := sqlcheck.VerifyStatements(ctx, db, reg.Defined(), "")
	require.NoError(t, err)
	require.Empty(t, stmtFails)

	runner, err := stdsql.NewRunner(db, stdsql.ScopePolicy[scopeID]{}, stdsql.RunnerOptions{
		SessionKey:   key,
		SQLAuthority: reg.SQLAuthority(),
		Statements:   tabula.StatementPolicy{Read: []string{"select"}, Write: []string{"insert", "update", "delete"}},
	})
	require.NoError(t, err)

	err = runner.Within(ctx, "t1", func(ctx context.Context, s *stdsql.Session[scopeID]) error {
		got, err := byCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
		require.NoError(t, err)
		require.Equal(t, "", got.Note)
		require.Equal(t, int16(0), got.Rank)
		require.Equal(t, pgDecimal("0"), got.Amount)
		require.False(t, got.Active)
		require.Empty(t, got.Tags)
		require.Equal(t, "", got.Extra)

		byPK, err := items.Bind(s).Get(ctx, got.ID)
		require.NoError(t, err)
		require.NotNil(t, byPK)
		require.Equal(t, got, *byPK)

		missing, err := byCodeRegion.Bind(s).Get(ctx, codeRegionArgs{Code: "NOPE", Region: "us"})
		require.NoError(t, err)
		require.Nil(t, missing)
		_, err = byCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "NOPE", Region: "us"})
		require.ErrorIs(t, err, tabula.ErrNotFound)

		usRows, err := byRegion.Bind(s).All(ctx, regionArgs{Region: "us"})
		require.NoError(t, err)
		require.Len(t, usRows, 2)
		require.Equal(t, "C1", usRows[0].Code)
		require.Equal(t, "C2", usRows[1].Code)
		require.Equal(t, []string{"alpha", "beta"}, usRows[1].Tags)
		require.Equal(t, "present", usRows[1].Extra)

		ok, err := byRegion.Bind(s).Exists(ctx, regionArgs{Region: "us"})
		require.NoError(t, err)
		require.True(t, ok)
		cnt, err := byRegion.Bind(s).Count(ctx, regionArgs{Region: "us"})
		require.NoError(t, err)
		require.EqualValues(t, 2, cnt)

		delCount, err := deletedInRegion.Bind(s).Count(ctx, regionArgs{Region: "eu"})
		require.NoError(t, err)
		require.EqualValues(t, 1, delCount)

		locked, err := lockByCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
		require.NoError(t, err)
		require.Equal(t, got.ID, locked.ID)

		now := time.Now().UTC().Truncate(time.Microsecond)
		err = transition.Bind(s).ExecOne(ctx, casArgs{
			Code: "C1", Region: "us",
			State: "released", ExpectedState: "wrong",
			Version: 2, ExpectedVer: 1, ReleasedAt: &now,
		})
		require.ErrorIs(t, err, tabula.ErrNotFound)

		err = transition.Bind(s).ExecOne(ctx, casArgs{
			Code: "C1", Region: "us",
			State: "released", ExpectedState: "open",
			Version: 2, ExpectedVer: 1, ReleasedAt: &now,
		})
		require.NoError(t, err)

		err = transition.Bind(s).ExecOne(ctx, casArgs{
			Code: "C1", Region: "us",
			State: "done", ExpectedState: "released",
			Version: 3, ExpectedVer: 2, ReleasedAt: &now,
		})
		require.ErrorIs(t, err, tabula.ErrNotFound)

		updated, err := byCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
		require.NoError(t, err)
		require.Equal(t, "released", updated.State)
		require.Equal(t, 2, updated.Version)
		require.NotNil(t, updated.ReleasedAt)

		deleted, err := purgeDeleted.Bind(s).Exec(ctx, regionArgs{Region: "eu"})
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)

		delCountAfter, err := deletedInRegion.Bind(s).Count(ctx, regionArgs{Region: "eu"})
		require.NoError(t, err)
		require.Zero(t, delCountAfter)

		newRow := itemRow{Tenant: "t1", Code: "INS1", Region: "ap", State: "open", Amount: "1.5000", Version: 1}
		require.NoError(t, insertPure.Bind(s).Exec(ctx, &newRow))

		batch := []itemRow{
			{Tenant: "t1", Code: "INS2", Region: "ap", State: "open", Amount: "2.5000", Version: 1},
			{Tenant: "t1", Code: "INS3", Region: "ap", State: "open", Amount: "3.5000", Version: 1},
		}
		inserted, err := insertPure.Bind(s).ExecMany(ctx, batch)
		require.NoError(t, err)
		require.EqualValues(t, 2, inserted)

		ext := "ext-k1"
		extRow := itemRow{Tenant: "t1", Code: "EXT1", ExtKey: &ext, Region: "ap", State: "open", Amount: "4.0000", Version: 1}
		changed, err := items.Bind(s).Upsert(ctx, upsertExt, &extRow)
		require.NoError(t, err)
		require.True(t, changed)

		dupExt := itemRow{Tenant: "t1", Code: "EXT2", ExtKey: &ext, Region: "ap", State: "open", Amount: "4.0000", Version: 1}
		changed, err = items.Bind(s).Upsert(ctx, upsertExt, &dupExt)
		require.NoError(t, err)
		require.False(t, changed)

		return nil
	})
	require.NoError(t, err)

	err = runner.Within(ctx, "t1", func(ctx context.Context, s *stdsql.Session[scopeID]) error {
		dup := itemRow{Tenant: "t1", Code: "INS1", Region: "ap", State: "open", Amount: "1.5000", Version: 1}
		return insertPure.Bind(s).Exec(ctx, &dup)
	})
	require.ErrorIs(t, err, tabula.ErrUnique)
	require.Equal(t, "23505", tabula.SQLState(err))

	err = runner.WithinReadOnly(ctx, "t1", func(ctx context.Context, s *stdsql.Session[scopeID]) error {
		_, err := byCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
		require.NoError(t, err)
		_, err = lockByCodeRegion.Bind(s).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
		require.ErrorIs(t, err, tabula.ErrReadOnly)
		_, err = transition.Bind(s).Exec(ctx, casArgs{})
		require.ErrorIs(t, err, tabula.ErrReadOnly)
		_, err = purgeDeleted.Bind(s).Exec(ctx, regionArgs{Region: "eu"})
		require.ErrorIs(t, err, tabula.ErrReadOnly)
		err = insertPure.Bind(s).Exec(ctx, &itemRow{Tenant: "t1", Code: "RO1", Region: "us", State: "open", Version: 1})
		require.ErrorIs(t, err, tabula.ErrReadOnly)
		return nil
	})
	require.NoError(t, err)

	dsn := os.Getenv("TABULA_TEST_DSN")
	directPool, err := stdsql.Direct("postgres", dsn, stdsql.ScopePolicy[scopeID]{},
		stdsql.DirectSessionKey(key), stdsql.DirectSQLAuthority(reg.SQLAuthority()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, directPool.Close()) })
	directSess := directPool.Session("t2")
	t2Item, err := byCodeRegion.Bind(directSess).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
	require.NoError(t, err)
	require.Equal(t, "other-tenant", t2Item.Note)
	_, err = lockByCodeRegion.Bind(directSess).One(ctx, codeRegionArgs{Code: "C1", Region: "us"})
	require.ErrorIs(t, err, tabula.ErrReadOnly)
}

type pgTokenID [16]byte

func (id pgTokenID) Value() (driver.Value, error) {
	var buf [36]byte
	hex.Encode(buf[0:8], id[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], id[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], id[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], id[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], id[10:16])
	return string(buf[:]), nil
}

func (id *pgTokenID) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("unsupported pgTokenID scan %T", src)
	}
	clean := strings.ReplaceAll(s, "-", "")
	b, err := hex.DecodeString(clean)
	if err != nil || len(b) != 16 {
		return fmt.Errorf("invalid pgTokenID %q", s)
	}
	copy(id[:], b)
	return nil
}

func TestStdSQLPointerValuerWriteRoundTrip(t *testing.T) {
	db, schema := openIntegrationDB(t)
	ctx := t.Context()

	tableName := schema + ".ptr_items"
	_, err := db.ExecContext(ctx, `
		CREATE TABLE `+tableName+` (
			id bigserial PRIMARY KEY,
			code text NOT NULL UNIQUE,
			own_token uuid NOT NULL,
			parent_id uuid,
			origin_id uuid,
			amount numeric(18,4),
			note text,
			released_at timestamptz,
			version integer NOT NULL DEFAULT 1,
			deleted_at timestamptz
		)`)
	require.NoError(t, err)

	type ptrItem struct {
		ID         int64      `db:"id,key,serial"`
		Code       string     `db:"code"`
		OwnToken   pgTokenID  `db:"own_token"`
		ParentID   *pgTokenID `db:"parent_id"`
		OriginID   *pgTokenID `db:"origin_id,once"`
		Amount     *pgDecimal `db:"amount"`
		Note       *string    `db:"note"`
		ReleasedAt *time.Time `db:"released_at"`
		Version    int        `db:"version,version"`
		DeletedAt  *time.Time `db:"deleted_at,deleted"`
	}
	type codeArgs struct {
		Code string `db:"code"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{
		TypeFamilies: []tabula.TypeFamily{
			tabula.TypeFamilyOf[pgTokenID]("uuid"),
			tabula.TypeFamilyOf[pgDecimal]("numeric"),
		},
	})
	items := tabula.Define(reg, tabula.TableSpec[ptrItem, int64]{Name: tableName, RelationScope: tabula.Global()})
	lookup := tabula.DefineLookup[ptrItem, int64, codeArgs](items, "by_code", tabula.LookupSpec{Where: []string{"code"}})
	insPure := tabula.DefineInsert(items, "ins_pure", tabula.InsertSpec{})
	insRet := tabula.DefineInsert(items, "ins_ret", tabula.InsertSpec{Returning: []string{"id", "parent_id"}})
	ups := items.DefineUpsert("put_code", tabula.UpsertSpec{Conflict: []string{"code"}, Update: []string{"parent_id", "amount", "note"}})

	runner, err := stdsql.NewRunner(db, stdsql.NoScopePolicy(), stdsql.RunnerOptions{})
	require.NoError(t, err)

	own := pgTokenID{1, 1, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7}
	parent := pgTokenID{7, 7, 6, 6, 5, 5, 4, 4, 3, 3, 2, 2, 1, 1, 1, 1}
	amt := pgDecimal("19.2500")
	note := "stdsql"
	now := time.Now().UTC().Truncate(time.Microsecond)

	require.NoError(t, runner.Within(ctx, struct{}{}, func(ctx context.Context, s *stdsql.Session[struct{}]) error {
		r := items.Bind(s)
		a := ptrItem{Code: "S_NIL", OwnToken: own, Version: 1}
		require.NoError(t, r.Insert(ctx, &a))
		b := ptrItem{Code: "S_FULL", OwnToken: own, ParentID: &parent, Amount: &amt, Note: &note, ReleasedAt: &now, Version: 1}
		require.NoError(t, r.InsertReturning(ctx, &b, "id", "parent_id"))
		require.NotNil(t, b.ParentID)
		require.Equal(t, parent, *b.ParentID)

		require.NoError(t, r.InsertMany(ctx, []ptrItem{
			{Code: "SM_NIL", OwnToken: own, Version: 1},
			{Code: "SM_FULL", OwnToken: own, ParentID: &parent, Version: 1},
		}))

		locked, err := r.Lock(ctx, a.ID)
		require.NoError(t, err)
		locked.ParentID = &parent
		locked.Version++
		require.NoError(t, r.Save(ctx, *locked))
		locked.ParentID = nil
		locked.Version++
		require.NoError(t, r.SaveReturning(ctx, locked, "id", "parent_id"))
		require.Nil(t, locked.ParentID)
		locked.Version++
		locked.DeletedAt = &now
		require.NoError(t, r.SoftDelete(ctx, *locked))

		u := ptrItem{Code: "SU1", OwnToken: own, Version: 1}
		_, err = r.Upsert(ctx, ups, &u)
		require.NoError(t, err)
		_, err = r.UpsertMany(ctx, ups, []ptrItem{
			{Code: "SUM_NIL", OwnToken: own, Version: 1},
			{Code: "SUM_FULL", OwnToken: own, ParentID: &parent, Version: 1},
		})
		require.NoError(t, err)

		bi := ptrItem{Code: "SBI_NIL", OwnToken: own, Version: 1}
		require.NoError(t, insPure.Bind(s).Exec(ctx, &bi))
		biBatch := []ptrItem{
			{Code: "SBIB_NIL", OwnToken: own, Version: 1},
			{Code: "SBIB_FULL", OwnToken: own, ParentID: &parent, Version: 1},
		}
		_, err = insRet.Bind(s).ExecMany(ctx, biBatch)
		require.NoError(t, err)
		require.Nil(t, biBatch[0].ParentID)
		require.NotNil(t, biBatch[1].ParentID)
		require.Equal(t, parent, *biBatch[1].ParentID)

		gotNil, err := lookup.Bind(s).One(ctx, codeArgs{Code: "SBI_NIL"})
		require.NoError(t, err)
		require.Nil(t, gotNil.ParentID)

		gotFull, err := lookup.Bind(s).One(ctx, codeArgs{Code: "S_FULL"})
		require.NoError(t, err)
		require.NotNil(t, gotFull.ParentID)
		require.Equal(t, parent, *gotFull.ParentID)
		require.NotNil(t, gotFull.Amount)
		require.Equal(t, amt, *gotFull.Amount)
		return nil
	}))
}
