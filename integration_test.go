//go:build integration

package tabula_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/pqdriver"
	"github.com/0xJean/tabula/stdsql"
)

type pgTxSession[S any] struct {
	tx       *sql.Tx
	scope    S
	unscoped bool
}

func (s *pgTxSession[S]) Scope() S       { return s.scope }
func (s *pgTxSession[S]) Unscoped() bool { return s.unscoped }
func (s *pgTxSession[S]) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
func (s *pgTxSession[S]) Scan(ctx context.Context, query string, args []any, dest ...any) error {
	return s.tx.QueryRowContext(ctx, query, args...).Scan(dest...)
}
func (s *pgTxSession[S]) Returning(ctx context.Context, query string, args []any, dest ...any) error {
	return s.tx.QueryRowContext(ctx, query, args...).Scan(dest...)
}
func (s *pgTxSession[S]) Each(ctx context.Context, query string, args []any, decode func(func(...any) error) error) error {
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := decode(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

func openIntegrationDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("TABULA_TEST_DSN")
	require.NotEmpty(t, dsn, "TABULA_TEST_DSN is required for integration tests")
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	schema := fmt.Sprintf("tabula_core_it_%d", time.Now().UnixNano())
	_, err = db.ExecContext(t.Context(), `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	return db, schema
}

func TestV03AgainstRealPostgres(t *testing.T) {
	db, schema := openIntegrationDB(t)
	ctx := t.Context()

	for _, ddl := range []string{
		`CREATE TABLE ` + schema + `.parents (id bigserial PRIMARY KEY, name text NOT NULL)`,
		`CREATE TABLE ` + schema + `.items (
			id bigserial PRIMARY KEY,
			tenant_id text NOT NULL,
			parent_id bigint REFERENCES ` + schema + `.parents(id),
			code text NOT NULL,
			amount integer NOT NULL CHECK (amount >= 0),
			tags text[],
			note text,
			created_by text NOT NULL,
			version integer NOT NULL DEFAULT 1,
			created_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz,
			UNIQUE (tenant_id, code)
		)`,
		`CREATE TABLE ` + schema + `.pairs (
			region_code text NOT NULL,
			code text NOT NULL,
			priority integer NOT NULL,
			created_by text NOT NULL,
			PRIMARY KEY (region_code, code)
		)`,
		`CREATE TABLE ` + schema + `.flags (
			id bigserial PRIMARY KEY,
			name text NOT NULL,
			is_deleted boolean NOT NULL DEFAULT false
		)`,
		`CREATE TABLE ` + schema + `.jobs (
			id bigserial PRIMARY KEY,
			code text NOT NULL,
			status text NOT NULL DEFAULT 'active'
		)`,
	} {
		_, err := db.ExecContext(ctx, ddl)
		require.NoError(t, err, ddl)
	}

	type tenantScope string
	type itemRow struct {
		ID        int64       `db:"id,key,serial"`
		Tenant    tenantScope `db:"tenant_id,scope"`
		ParentID  *int64      `db:"parent_id"`
		Code      string      `db:"code"`
		Amount    int         `db:"amount"`
		Tags      []string    `db:"tags,array"`
		Note      string      `db:"note,zero"`
		CreatedBy string      `db:"created_by,once"`
		Version   int         `db:"version,version"`
		CreatedAt time.Time   `db:"created_at,once"`
		DeletedAt *time.Time  `db:"deleted_at,deleted"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[tenantScope]{
		ScopeID:     func(s tenantScope) any { return string(s) },
		ArrayArg:    pqdriver.Array,
		ArrayColumn: pqdriver.ArrayColumn,
	})
	items := tabula.Define(reg, tabula.TableSpec[itemRow, int64]{
		Name:  schema + ".items",
		Order: "id ASC",
	})
	upsertItem := items.DefineUpsert("upsert_by_code", tabula.UpsertSpec{
		Conflict:  []string{"tenant_id", "code"},
		Update:    []string{"amount", "note", "version"},
		Where:     schema + ".items.deleted_at IS NULL",
		Returning: []string{"id", "version", "created_at"},
	})
	ignoreItem := items.DefineUpsert("ignore_by_code", tabula.UpsertSpec{
		Conflict: []string{"tenant_id", "code"},
	})

	t.Run("insert_returning_upsert_conditional_writes_and_errors", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()

		sess := &pgTxSession[tenantScope]{tx: tx, scope: "t1"}
		r := items.Bind(sess)

		// InsertReturning populates serial id and DB-generated created_at.
		row := itemRow{Tenant: "t1", Code: "alpha", Amount: 100, Tags: []string{"core", "featured"}, CreatedBy: "alice", Version: 1, CreatedAt: time.Now().UTC()}
		require.NoError(t, r.InsertReturning(ctx, &row, "id", "created_at"))
		require.NotZero(t, row.ID)
		require.False(t, row.CreatedAt.IsZero())

		// SaveReturning updates and reads back values.
		row.Amount = 200
		row.Version = 2
		require.NoError(t, r.SaveReturning(ctx, &row, "amount", "version"))
		require.Equal(t, 200, row.Amount)

		// Save updates with version CAS and maps stale version to ErrConflict.
		row.Amount = 250
		row.Note = "verified"
		row.Version = 3
		require.NoError(t, r.Save(ctx, row))
		require.ErrorIs(t, r.Save(ctx, row), tabula.ErrConflict)

		// Upsert DO NOTHING returns false on duplicate.
		dup := itemRow{Tenant: "t1", Code: "alpha", Amount: 1, CreatedBy: "bob", Version: 1, CreatedAt: time.Now().UTC()}
		ok, err := r.Upsert(ctx, ignoreItem, &dup)
		require.NoError(t, err)
		require.False(t, ok)

		// Upsert DO UPDATE updates amount/note/version and returns id.
		up := itemRow{Tenant: "t1", Code: "alpha", Amount: 500, Note: "upserted", CreatedBy: "ignored_once", Version: 4, CreatedAt: time.Now().UTC()}
		ok, err = r.Upsert(ctx, upsertItem, &up)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, row.ID, up.ID)

		got, err := r.Get(ctx, row.ID)
		require.NoError(t, err)
		require.Equal(t, "alice", got.CreatedBy, "once column was not overwritten by upsert")
		require.Equal(t, 500, got.Amount)
		require.Equal(t, []string{"core", "featured"}, got.Tags)

		// InsertMany writes multiple rows in one statement.
		require.NoError(t, r.InsertMany(ctx, []itemRow{
			{Tenant: "t1", Code: "beta", Amount: 10, CreatedBy: "alice", Version: 1, CreatedAt: time.Now().UTC()},
			{Tenant: "t1", Code: "gamma", Amount: 20, CreatedBy: "alice", Version: 1, CreatedAt: time.Now().UTC()},
		}))
		all, err := r.All(ctx)
		require.NoError(t, err)
		require.Len(t, all, 3)

		// Real PostgreSQL constraint errors map to distinct sentinels.
		_, err = tx.ExecContext(ctx, "SAVEPOINT sp_err")
		require.NoError(t, err)
		err = r.Insert(ctx, &itemRow{Tenant: "t1", Code: "beta", Amount: 1, CreatedBy: "a", Version: 1, CreatedAt: time.Now().UTC()})
		require.ErrorIs(t, err, tabula.ErrUnique)
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_err")

		err = r.Insert(ctx, &itemRow{Tenant: "t1", Code: "neg", Amount: -5, CreatedBy: "a", Version: 1, CreatedAt: time.Now().UTC()})
		require.ErrorIs(t, err, tabula.ErrCheck)
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_err")

		badParent := int64(999999)
		err = r.Insert(ctx, &itemRow{Tenant: "t1", ParentID: &badParent, Code: "fk", Amount: 1, CreatedBy: "a", Version: 1, CreatedAt: time.Now().UTC()})
		require.ErrorIs(t, err, tabula.ErrForeignKey)
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp_err")
	})

	t.Run("composite_keys_and_configurable_soft_delete", func(t *testing.T) {
		unscopedReg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})

		type pairKey struct {
			Region string `db:"region_code"`
			Code   string `db:"code"`
		}
		type pairRow struct {
			Region    string `db:"region_code,key"`
			Code      string `db:"code,key"`
			Priority  int    `db:"priority"`
			CreatedBy string `db:"created_by,once"`
		}
		pairs := tabula.Define(unscopedReg, tabula.TableSpec[pairRow, pairKey]{
			Name:  schema + ".pairs",
			Order: "region_code ASC, code ASC",
		})

		type flagRow struct {
			ID        int64  `db:"id,key,serial"`
			Name      string `db:"name"`
			IsDeleted bool   `db:"is_deleted,deleted"`
		}
		flags := tabula.Define(unscopedReg, tabula.TableSpec[flagRow, int64]{
			Name: schema + ".flags",
		})

		type jobRow struct {
			ID     int64  `db:"id,key,serial"`
			Code   string `db:"code"`
			Status string `db:"status,deleted"`
		}
		jobs := tabula.Define(unscopedReg, tabula.TableSpec[jobRow, int64]{
			Name:       schema + ".jobs",
			SoftDelete: &tabula.SoftDelete{DeletedValue: "deleted"},
		})

		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		sess := &pgTxSession[struct{}]{tx: tx}

		pr := pairs.Bind(sess)
		require.NoError(t, pr.InsertMany(ctx, []pairRow{
			{Region: "US", Code: "ALPHA", Priority: 6, CreatedBy: "sys"},
			{Region: "EU", Code: "BETA", Priority: 6, CreatedBy: "sys"},
		}))
		locked, err := pr.LockMany(ctx, []pairKey{
			{Region: "US", Code: "ALPHA"},
			{Region: "EU", Code: "BETA"},
		})
		require.NoError(t, err)
		require.Len(t, locked, 2)
		require.Equal(t, "EU", locked[0].Region)
		locked[0].Priority = 18
		require.NoError(t, pr.Save(ctx, locked[0]))
		gotPair, err := pr.Get(ctx, pairKey{Region: "EU", Code: "BETA"})
		require.NoError(t, err)
		require.Equal(t, 18, gotPair.Priority)

		// Boolean soft delete.
		fr := flags.Bind(sess)
		fRow := flagRow{Name: "beta"}
		require.NoError(t, fr.Insert(ctx, &fRow))
		fRow.IsDeleted = true
		require.NoError(t, fr.SoftDelete(ctx, fRow))
		missingFlag, err := fr.Get(ctx, fRow.ID)
		require.NoError(t, err)
		require.Nil(t, missingFlag)

		// Status-value soft delete.
		boundJobs := jobs.Bind(sess)
		job := jobRow{Code: "job-1", Status: "pending"}
		require.NoError(t, boundJobs.Insert(ctx, &job))
		foundJob, err := boundJobs.Get(ctx, job.ID)
		require.NoError(t, err)
		require.NotNil(t, foundJob)
		job.Status = "deleted"
		require.NoError(t, boundJobs.SoftDelete(ctx, job))
		missingJob, err := boundJobs.Get(ctx, job.ID)
		require.NoError(t, err)
		require.Nil(t, missingJob)
	})

	t.Run("keyset_pagination_count_modes_and_nested_view_join", func(t *testing.T) {
		type listFilterArgs struct {
			Codes []string `db:"codes,array"`
		}
		itemsList := tabula.DefineSQLList[itemRow, listFilterArgs](reg, tabula.SQLListSpec{
			Name:   schema + ".items_list",
			Select: "SELECT " + items.Cols() + " FROM " + schema + ".items",
			Where:  "deleted_at IS NULL",
			Scope:  tabula.ScopeColumns("tenant_id"),
			Filters: []tabula.SQLFilter{
				{Name: "codes", SQL: "code = ANY(@codes)", When: "codes"},
			},
			Order: tabula.QueryOrderSpec{
				Default:          "amount",
				DefaultDirection: tabula.SortDesc,
				Sorts:            []tabula.QuerySort{{Key: "amount", Expr: "amount", Column: "amount"}},
				TieBreaker:       []tabula.QuerySortTerm{{Expr: "id", Column: "id"}},
			},
			MaxLimit: 10,
			Keyset:   true,
		})
		type itemPart struct {
			Code   string `db:"code"`
			Amount int    `db:"amount"`
		}
		type parentPart struct {
			Name string `db:"name"`
		}
		type itemWithParent struct {
			Item   itemPart   `db:"i_"`
			Parent parentPart `db:"p_"`
		}
		joinQuery := tabula.DefineSQL[itemWithParent, tabula.NoArgs](reg, tabula.SQLSpec{
			Name:  schema + ".items_with_parent",
			SQL:   "SELECT i.code AS i_code, i.amount AS i_amount, p.name AS p_name FROM " + schema + ".items i JOIN " + schema + ".parents p ON p.id = i.parent_id WHERE i.tenant_id = @tenant ORDER BY i.code ASC",
			Scope: tabula.ScopeParam("tenant"),
		})

		runner, err := stdsql.NewRunner(db, stdsql.ScopePolicy[tenantScope]{}, stdsql.RunnerOptions{SQLAuthority: reg.SQLAuthority()})
		require.NoError(t, err)
		err = runner.Within(ctx, "tk", func(txCtx context.Context, s *stdsql.Session[tenantScope]) error {
			var parentID int64
			require.NoError(t, s.Scan(txCtx, `INSERT INTO `+schema+`.parents (name) VALUES ('primary') RETURNING id`, nil, &parentID))

			r := items.Bind(s)
			now := time.Now().UTC()
			require.NoError(t, r.InsertMany(txCtx, []itemRow{
				{Tenant: "tk", ParentID: &parentID, Code: "a1", Amount: 10, CreatedBy: "u", Version: 1, CreatedAt: now},
				{Tenant: "tk", ParentID: &parentID, Code: "a2", Amount: 20, CreatedBy: "u", Version: 1, CreatedAt: now},
				{Tenant: "tk", ParentID: &parentID, Code: "a3", Amount: 20, CreatedBy: "u", Version: 1, CreatedAt: now},
				{Tenant: "tk", ParentID: &parentID, Code: "a4", Amount: 30, CreatedBy: "u", Version: 1, CreatedAt: now},
			}))

			// Keyset DESC on (amount, id): page 1 gets a4 (30) and a3 (20), HasMore=true.
			p1, err := itemsList.Bind(s).ListKeyset(txCtx, listFilterArgs{}, tabula.QueryKeyset{Sort: "amount", Direction: tabula.SortDesc, Limit: 2})
			require.NoError(t, err)
			require.True(t, p1.HasMore)
			require.Len(t, p1.Items, 2)
			require.Equal(t, "a4", p1.Items[0].Code)
			require.Equal(t, "a3", p1.Items[1].Code)

			// Page 2 resumes from Next cursor without duplicates.
			p2, err := itemsList.Bind(s).ListKeyset(txCtx, listFilterArgs{}, tabula.QueryKeyset{
				Sort:      "amount",
				Direction: tabula.SortDesc,
				After:     p1.Next,
				Limit:     2,
			})
			require.NoError(t, err)
			require.False(t, p2.HasMore)
			require.Len(t, p2.Items, 2)
			require.Equal(t, "a2", p2.Items[0].Code)
			require.Equal(t, "a1", p2.Items[1].Code)

			// CountNone and CountEstimate.
			listNone, totalNone, err := itemsList.Bind(s).List(txCtx, listFilterArgs{Codes: []string{"a1", "a4"}}, tabula.QueryPage{Size: 10, Count: tabula.CountNone})
			require.NoError(t, err)
			require.Equal(t, int64(-1), totalNone)
			require.Len(t, listNone, 2)

			totalEst, err := r.CountEstimate(txCtx)
			require.NoError(t, err)
			require.GreaterOrEqual(t, totalEst, int64(0))

			// Nested struct prefix Row over real SQL JOIN via DefineSQL.
			joined, err := joinQuery.Bind(s).All(txCtx, tabula.NoArgs{})
			require.NoError(t, err)
			require.Len(t, joined, 4)
			require.Equal(t, "a1", joined[0].Item.Code)
			require.Equal(t, "primary", joined[0].Parent.Name)
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("physical_delete_and_readonly_table", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `CREATE TABLE `+schema+`.entries (id bigserial PRIMARY KEY, tenant_id text NOT NULL, code text NOT NULL)`)
		require.NoError(t, err)
		type entryRow struct {
			ID     int64       `db:"id,key,serial"`
			Tenant tenantScope `db:"tenant_id,scope"`
			Code   string      `db:"code"`
		}
		entryTbl := tabula.Define(reg, tabula.TableSpec[entryRow, int64]{
			Name:        schema + ".entries",
			AllowDelete: true,
		})
		roTbl := tabula.Define(reg, tabula.TableSpec[entryRow, int64]{
			Name:     schema + ".entries",
			ReadOnly: true,
		})
		type delCodeArgs struct {
			Code string `db:"code"`
		}
		delByCode := tabula.DefineSQLExec[delCodeArgs](reg, tabula.SQLSpec{
			Name:  schema + ".delete_entries_by_code",
			SQL:   "DELETE FROM " + schema + ".entries WHERE tenant_id = @tenant AND code = @code",
			Scope: tabula.ScopeParam("tenant"),
		})

		runner, err := stdsql.NewRunner(db, stdsql.ScopePolicy[tenantScope]{}, stdsql.RunnerOptions{SQLAuthority: reg.SQLAuthority()})
		require.NoError(t, err)
		require.NoError(t, runner.Within(ctx, "td", func(txCtx context.Context, s *stdsql.Session[tenantScope]) error {
			er := entryTbl.Bind(s)
			e1 := entryRow{Tenant: "td", Code: "k1"}
			e2 := entryRow{Tenant: "td", Code: "k2"}
			e3 := entryRow{Tenant: "td", Code: "k2"}
			require.NoError(t, er.Insert(txCtx, &e1))
			require.NoError(t, er.Insert(txCtx, &e2))
			require.NoError(t, er.Insert(txCtx, &e3))

			// ReadOnly table can read but refuses writes.
			got, err := roTbl.Bind(s).Get(txCtx, e1.ID)
			require.NoError(t, err)
			require.Equal(t, "k1", got.Code)
			require.ErrorIs(t, roTbl.Bind(s).Delete(txCtx, e1.ID), tabula.ErrReadOnly)

			// Physical Delete by key and filtered delete via DefineSQLExec.
			require.NoError(t, er.Delete(txCtx, e1.ID))
			require.ErrorIs(t, er.Delete(txCtx, e1.ID), tabula.ErrConflict)

			deleted, err := delByCode.Bind(s).Exec(txCtx, delCodeArgs{Code: "k2"})
			require.NoError(t, err)
			require.Equal(t, int64(2), deleted)
			return nil
		}))
	})
}
