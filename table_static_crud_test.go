package tabula

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type customNumeric string

func (c *customNumeric) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*c = "0"
	case string:
		*c = customNumeric(v)
	case []byte:
		*c = customNumeric(v)
	default:
		return errors.New("unsupported numeric scan")
	}
	return nil
}

func (c customNumeric) Value() (driver.Value, error) { return string(c), nil }

type customUUID string

func (u *customUUID) Scan(src any) error {
	if s, ok := src.(string); ok {
		*u = customUUID(s)
	}
	return nil
}

func (u customUUID) Value() (driver.Value, error) { return string(u), nil }

type staticCrudItem struct {
	ID         int64         `db:"id,key,serial"`
	Tenant     customTenant  `db:"tenant_id,scope"`
	Code       string        `db:"code"`
	Region     string        `db:"region"`
	State      string        `db:"state"`
	Note       string        `db:"note,coalesce"`
	Rank       int16         `db:"rank,coalesce"`
	Score      uint32        `db:"score,coalesce"`
	Amount     customNumeric `db:"amount,coalesce"`
	Active     bool          `db:"active,coalesce"`
	Tags       []string      `db:"tags,array,coalesce"`
	CreatedBy  string        `db:"created_by,once"`
	SecretTok  string        `db:"secret_tok,secret"`
	Version    int           `db:"version,version"`
	ReleasedAt *time.Time    `db:"released_at"`
	DeletedAt  *time.Time    `db:"deleted_at,deleted"`
}

func newTestArrayRegistry[S any](cfg RegistryConfig[S]) *Registry[S] {
	cfg.ArrayColumn = func(ft reflect.Type) (func(any) any, error) {
		if ft.Kind() != reflect.Slice {
			return nil, errors.New("slice required")
		}
		return func(p any) any { return p }, nil
	}
	return NewRegistry(cfg)
}

type authFakeSession[S any] struct {
	scope      S
	unscoped   bool
	readOnly   bool
	authority  SQLAuthority
	lastQuery  string
	lastArgs   []any
	lastMethod CallMethod
	execRows   int64
	execErr    error
	scanFn     func(dest ...any) error
	eachRows   [][]any
}

func (s *authFakeSession[S]) Scope() S                   { return s.scope }
func (s *authFakeSession[S]) Unscoped() bool             { return s.unscoped }
func (s *authFakeSession[S]) ReadOnly() bool             { return s.readOnly }
func (s *authFakeSession[S]) SQLAuthority() SQLAuthority { return s.authority }
func (s *authFakeSession[S]) Exec(_ context.Context, query string, args ...any) (int64, error) {
	s.lastQuery, s.lastArgs = query, args
	return s.execRows, s.execErr
}
func (s *authFakeSession[S]) Scan(_ context.Context, query string, args []any, dest ...any) error {
	s.lastQuery, s.lastArgs = query, args
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}
func (s *authFakeSession[S]) Returning(_ context.Context, query string, args []any, dest ...any) error {
	s.lastQuery, s.lastArgs = query, args
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}
func (s *authFakeSession[S]) Each(_ context.Context, query string, args []any, decode func(func(...any) error) error) error {
	s.lastQuery, s.lastArgs = query, args
	for _, r := range s.eachRows {
		if err := decode(func(dest ...any) error {
			for i := range dest {
				reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(r[i]))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
func (s *authFakeSession[S]) ExecAuthorized(_ context.Context, call AuthorizedStatement) (int64, error) {
	q, err := s.authority.Open(s, CallExec, call)
	if err != nil {
		return 0, err
	}
	s.lastMethod, s.lastQuery, s.lastArgs = CallExec, q.Query, q.Args
	return s.execRows, s.execErr
}
func (s *authFakeSession[S]) ScanAuthorized(_ context.Context, call AuthorizedStatement, dest ...any) error {
	method := CallScan
	if call.Method() == CallReturning {
		method = CallReturning
	}
	q, err := s.authority.Open(s, method, call)
	if err != nil {
		return err
	}
	s.lastMethod, s.lastQuery, s.lastArgs = method, q.Query, q.Args
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}
func (s *authFakeSession[S]) EachAuthorized(_ context.Context, call AuthorizedStatement, decode func(func(...any) error) error) error {
	method := CallEach
	if call.Method() == CallReturningEach {
		method = CallReturningEach
	}
	q, err := s.authority.Open(s, method, call)
	if err != nil {
		return err
	}
	s.lastMethod, s.lastQuery, s.lastArgs = method, q.Query, q.Args
	for _, r := range s.eachRows {
		if err := decode(func(dest ...any) error {
			for i := range dest {
				reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(r[i]))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func TestCoalesceProjectionAndValidation(t *testing.T) {
	reg := newTestArrayRegistry(RegistryConfig[customTenant]{
		ScopeID:      func(s customTenant) any { return string(s) },
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("numeric", "decimal")},
	})
	tbl := Define(reg, TableSpec[staticCrudItem, int64]{
		Name:  "public.items",
		Order: "id ASC",
	})

	cols := tbl.Cols()
	require.Contains(t, cols, "COALESCE(note, '') AS note")
	require.Contains(t, cols, "COALESCE(rank, 0) AS rank")
	require.Contains(t, cols, "COALESCE(score, 0) AS score")
	require.Contains(t, cols, "COALESCE(amount, 0) AS amount")
	require.Contains(t, cols, "COALESCE(active, false) AS active")
	require.Contains(t, cols, "COALESCE(tags, '{}') AS tags")
	require.NotContains(t, cols, "COALESCE(id,")
	require.NotContains(t, cols, "COALESCE(code,")

	def := tbl.Definition()
	require.Contains(t, def.Statements["get"], "SELECT "+cols+" FROM public.items WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL")
	require.Contains(t, def.Statements["list"], "SELECT "+cols+" FROM public.items WHERE tenant_id = $1 AND deleted_at IS NULL ORDER BY id ASC")
	require.Contains(t, def.Statements["lock"], "SELECT "+cols+" FROM public.items WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE")
	require.NotContains(t, def.Statements["insert"], "COALESCE(")
	require.Contains(t, def.Statements["insert"], "INSERT INTO public.items (tenant_id, code, region, state, note, rank, score, amount, active, tags, created_by, secret_tok, version, released_at) VALUES")
	require.Contains(t, def.Statements["insert_returning"], "RETURNING "+cols)
	require.NotContains(t, def.Statements["update"], "COALESCE(")
	require.Contains(t, def.Statements["update_returning"], "RETURNING "+cols)

	colNullable := map[string]bool{}
	for _, c := range def.Columns {
		colNullable[c.Name] = c.Nullable
	}
	require.True(t, colNullable["note"])
	require.True(t, colNullable["rank"])
	require.True(t, colNullable["amount"])
	require.True(t, colNullable["active"])
	require.True(t, colNullable["tags"])
	require.False(t, colNullable["code"])

	type escapeRow struct {
		ID     int64         `db:"id,key"`
		Label  string        `db:"-"`
		Total  int64         `db:"-"`
		Amount customNumeric `db:"-"`
		Flag   bool          `db:"-"`
	}
	escReg := NewRegistry(RegistryConfig[struct{}]{
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("pg_catalog.numeric(18,4)")},
	})
	escTbl := Define(escReg, TableSpec[escapeRow, int64]{
		Name: "public.entries",
		Columns: []Column[escapeRow]{
			Col("label", func(r *escapeRow) any { return &r.Label }).CoalesceZero(),
			Col("total", func(r *escapeRow) any { return &r.Total }).CoalesceZero(),
			Col("amount", func(r *escapeRow) any { return &r.Amount }).CoalesceZero(),
			Col("flag", func(r *escapeRow) any { return &r.Flag }).CoalesceZero(),
		},
	})
	require.Equal(t, "id, COALESCE(label, '') AS label, COALESCE(total, 0) AS total, COALESCE(amount, 0) AS amount, COALESCE(flag, false) AS flag", escTbl.Cols())

	type viewRow struct {
		ID   int64  `db:"id"`
		Note string `db:"note,coalesce"`
		Flag bool   `db:"flag,coalesce"`
	}
	v := DefineView(escReg, ViewSpec[viewRow]{Name: "public.item_view"})
	require.Equal(t, "id, COALESCE(note, '') AS note, COALESCE(flag, false) AS flag", v.Cols())

	sqlQ := DefineSQL[staticCrudItem, NoArgs](reg, SQLSpec{
		Name:  "items.all_coalesced",
		SQL:   "SELECT " + tbl.Cols() + " FROM public.items",
		Scope: ScopeByRLS(),
	})
	require.Contains(t, sqlQ.SQL(), "COALESCE(note, '') AS note")

	t.Run("rejects invalid coalesce declarations", func(t *testing.T) {
		badReg := newTestArrayRegistry(RegistryConfig[customTenant]{
			TypeFamilies: []TypeFamily{
				TypeFamilyOf[customUUID]("uuid"),
			},
			DefaultTypes: []TypeDefault{
				TypeMapping(CatalogType[customNumeric]("pg_catalog", "numeric", nil)),
			},
		})
		type okDefaultNum struct {
			ID  int64         `db:"id,key"`
			Amt customNumeric `db:"amt,coalesce"`
		}
		okTbl, err := TryDefine(badReg, TableSpec[okDefaultNum, int64]{Name: "public.entries"})
		require.NoError(t, err)
		require.Contains(t, okTbl.Cols(), "COALESCE(amt, 0) AS amt")

		type ptrField struct {
			ID   int64   `db:"id,key"`
			Note *string `db:"note,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[ptrField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "nullable")

		type nullField struct {
			ID   int64          `db:"id,key"`
			Note sql.NullString `db:"note,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[nullField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "nullable")

		type genericNullField struct {
			ID   int64            `db:"id,key"`
			Note sql.Null[string] `db:"note,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[genericNullField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "nullable")

		type netField struct {
			ID int64      `db:"id,key"`
			IP netip.Addr `db:"ip,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[netField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "nullable")

		type keyRole struct {
			ID int64 `db:"id,key,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[keyRole, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type scopeRole struct {
			ID     int64        `db:"id,key"`
			Tenant customTenant `db:"tenant_id,scope,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[scopeRole, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type verRole struct {
			ID  int64 `db:"id,key"`
			Ver int   `db:"ver,version,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[verRole, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type delRole struct {
			ID  int64 `db:"id,key"`
			Del bool  `db:"del,deleted,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[delRole, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type jsonCombo struct {
			ID   int64          `db:"id,key"`
			Meta map[string]any `db:"meta,json,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[jsonCombo, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type zeroCombo struct {
			ID   int64  `db:"id,key"`
			Note string `db:"note,zero,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[zeroCombo, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "cannot combine")

		type timeField struct {
			ID int64     `db:"id,key"`
			At time.Time `db:"at,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[timeField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "not supported")

		type bytesField struct {
			ID   int64  `db:"id,key"`
			Data []byte `db:"data,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[bytesField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "not supported")

		type floatField struct {
			ID    int64   `db:"id,key"`
			Ratio float64 `db:"ratio,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[floatField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "not supported")

		type uuidField struct {
			ID  int64      `db:"id,key"`
			UID customUUID `db:"uid,coalesce"`
		}
		_, err = TryDefine(badReg, TableSpec[uuidField, int64]{Name: "public.items"})
		require.ErrorContains(t, err, "not supported")

		type escPtr struct {
			ID   int64   `db:"id,key"`
			Note *string `db:"-"`
		}
		_, err = TryDefine(badReg, TableSpec[escPtr, int64]{
			Name:    "public.items",
			Columns: []Column[escPtr]{Col("note", func(r *escPtr) any { return &r.Note }).CoalesceZero()},
		})
		require.ErrorContains(t, err, "nullable")
	})
}

func TestDefineLookupValidationAndExecution(t *testing.T) {
	reg := newTestArrayRegistry(RegistryConfig[customTenant]{
		ScopeID:      func(s customTenant) any { return string(s) },
		Deny:         DenyLegacySQL,
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("numeric")},
	})
	tbl := Define(reg, TableSpec[staticCrudItem, int64]{
		Name: "public.items",
	})

	type compositeArgs struct {
		Code   string `db:"code"`
		Region string `db:"region"`
	}
	byCodeRegion := DefineLookup[staticCrudItem, int64, compositeArgs](tbl, "by_code_region", LookupSpec{
		Where:     []string{"code", "region"},
		IsNull:    []string{"released_at"},
		IsNotNull: []string{"created_by"},
		Order:     "id DESC NULLS LAST, code ASC",
		Limit:     5,
		ForUpdate: true,
	}, Secret())

	require.Equal(t, "by_code_region", byCodeRegion.Key())
	wantSQL := "SELECT " + tbl.Cols() + " FROM public.items WHERE code = $1 AND region = $2 AND tenant_id = $3 AND released_at IS NULL AND created_by IS NOT NULL AND deleted_at IS NULL ORDER BY id DESC NULLS LAST, code ASC LIMIT 5 FOR UPDATE"
	require.Equal(t, wantSQL, byCodeRegion.SQL())

	def := byCodeRegion.Definition()
	require.Equal(t, "public.items", def.Name)
	require.Len(t, def.Statements, 1)
	require.Equal(t, wantSQL, def.Statements["by_code_region"])
	require.Equal(t, "by_code_region", def.StatementQueries["by_code_region"])
	require.Len(t, def.Privileges, 1)
	require.Equal(t, "SELECT", def.Privileges[0].Privilege)
	require.Len(t, def.Privileges[0].Columns, len(tbl.cols))
	shape := def.StatementShapes["by_code_region"]
	require.Equal(t, EffectRead|EffectRowLock, shape.Effects)
	require.True(t, shape.StructSQL)
	require.Len(t, shape.Inputs, 3)
	require.Equal(t, "code", shape.Inputs[0].Name)
	require.True(t, shape.Inputs[0].Secret)
	require.Equal(t, "region", shape.Inputs[1].Name)
	require.True(t, shape.Inputs[2].Scope)
	require.Equal(t, []string{"public.items"}, shape.AnyColumnUpdate)
	require.Equal(t, []string{"public"}, shape.SchemaUsage)
	require.Equal(t, []ShapeAccess{{Relation: "public.items", Command: "SELECT"}, {Relation: "public.items", Command: "UPDATE"}}, shape.Access)
	require.Len(t, shape.Result, len(tbl.cols))
	require.Contains(t, shape.Result[6].AllowedTypes, "integer")

	require.Equal(t, wantSQL, tbl.Definition().Statements["by_code_region"])

	sess := &authFakeSession[customTenant]{
		scope:     "t1",
		authority: reg.SQLAuthority(),
		scanFn: func(dest ...any) error {
			switch d := dest[0].(type) {
			case *bool:
				*d = true
			case *int64:
				*d = 3
			}
			return nil
		},
		eachRows: [][]any{
			{int64(7), customTenant("t1"), "A", "us", "open", "", int16(1), uint32(2), customNumeric("10"), true, []string{"x"}, "alice", "sec", 1, (*time.Time)(nil), (*time.Time)(nil)},
		},
	}

	bound := byCodeRegion.Bind(sess).WithLogger(slog.Default())
	gotOne, err := bound.One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.Equal(t, int64(7), gotOne.ID)
	require.Equal(t, CallEach, sess.lastMethod)
	require.Equal(t, []any{"A", "us", "t1"}, sess.lastArgs)

	gotPtr, err := bound.Get(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.NotNil(t, gotPtr)
	require.Equal(t, int64(7), gotPtr.ID)

	gotAll, err := bound.All(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.Len(t, gotAll, 1)

	exists, err := bound.Exists(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, CallScan, sess.lastMethod)
	require.Equal(t, "SELECT EXISTS (SELECT 1 FROM public.items WHERE code = $1 AND region = $2 AND tenant_id = $3 AND released_at IS NULL AND created_by IS NOT NULL AND deleted_at IS NULL)", sess.lastQuery)

	count, err := bound.Count(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.Equal(t, int64(3), count)
	require.Equal(t, "SELECT count(*) FROM public.items WHERE code = $1 AND region = $2 AND tenant_id = $3 AND released_at IS NULL AND created_by IS NOT NULL AND deleted_at IS NULL", sess.lastQuery)

	sess.eachRows = nil
	_, err = bound.One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrNotFound)
	gotPtr, err = bound.Get(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.NoError(t, err)
	require.Nil(t, gotPtr)

	rowVals := []any{int64(7), customTenant("t1"), "A", "us", "open", "", int16(1), uint32(2), customNumeric("10"), true, []string{"x"}, "alice", "sec", 1, (*time.Time)(nil), (*time.Time)(nil)}
	sess.eachRows = [][]any{rowVals, rowVals}
	_, err = bound.One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrMultipleRows)
	_, err = bound.Get(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrMultipleRows)

	sess.readOnly = true
	_, err = byCodeRegion.Bind(sess).One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrReadOnly)
	sess.readOnly = false

	sess.unscoped = true
	_, err = byCodeRegion.Bind(sess).One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrStatementAuthority)
	sess.unscoped = false

	plainFake := &fakeSession{tenant: "t1"}
	_, err = byCodeRegion.Bind(plainFake).One(t.Context(), compositeArgs{Code: "A", Region: "us"})
	require.ErrorIs(t, err, ErrStatementAuthority)

	var nilLookup *LookupPlan[staticCrudItem, int64, compositeArgs, customTenant]
	_, err = nilLookup.Bind(sess).One(t.Context(), compositeArgs{})
	require.ErrorIs(t, err, ErrStatementAuthority)

	t.Run("ByRLS and IncludeDeleted", func(t *testing.T) {
		type rlsItem struct {
			ID        int64      `db:"id,key"`
			Code      string     `db:"code"`
			DeletedAt *time.Time `db:"deleted_at,deleted"`
		}
		rlsReg := NewRegistry(RegistryConfig[customTenant]{})
		rlsTbl := Define(rlsReg, TableSpec[rlsItem, int64]{Name: "public.items", RelationScope: ByRLS()})
		allWithDeleted := DefineLookup[rlsItem, int64, NoArgs](rlsTbl, "all_including_deleted", LookupSpec{
			IncludeDeleted: true,
			Order:          "id ASC",
		})
		require.Equal(t, "SELECT id, code, deleted_at FROM public.items ORDER BY id ASC", allWithDeleted.SQL())
		require.Equal(t, []string{"public.items"}, allWithDeleted.Definition().StatementShapes["all_including_deleted"].ForceRLS)
	})

	t.Run("validation errors", func(t *testing.T) {
		_, err := TryDefineLookup[staticCrudItem, int64, compositeArgs]((*Table[staticCrudItem, int64, customTenant])(nil), "x", LookupSpec{Where: []string{"code", "region"}})
		require.Error(t, err)

		unregTbl, err := TryDefine(reg, TableSpec[staticCrudItem, int64]{Name: "public.items"})
		require.NoError(t, err)
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](unregTbl, "x", LookupSpec{Where: []string{"code", "region"}})
		require.ErrorContains(t, err, "not registered")

		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "", LookupSpec{Where: []string{"code", "region"}})
		require.Error(t, err)
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "by_code_region", LookupSpec{Where: []string{"code", "region"}})
		require.ErrorContains(t, err, "already registered")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "bad_limit", LookupSpec{Where: []string{"code", "region"}, Limit: -1})
		require.ErrorContains(t, err, "Limit")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "bad_order", LookupSpec{Where: []string{"code", "region"}, Order: "lower(code)"})
		require.ErrorContains(t, err, "Order")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "dup_where", LookupSpec{Where: []string{"code", "code"}})
		require.ErrorContains(t, err, "declared twice")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "unknown_where", LookupSpec{Where: []string{"missing"}})
		require.ErrorContains(t, err, "not declared")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "scope_where", LookupSpec{Where: []string{"tenant_id"}})
		require.ErrorContains(t, err, "scope")
		_, err = TryDefineLookup[staticCrudItem, int64, NoArgs](tbl, "missing_arg", LookupSpec{Where: []string{"code"}})
		require.ErrorContains(t, err, "missing field")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "unused_arg", LookupSpec{Where: []string{"code"}})
		require.ErrorContains(t, err, "not referenced")

		type wrongTypeArgs struct {
			Code int64 `db:"code"`
		}
		_, err = TryDefineLookup[staticCrudItem, int64, wrongTypeArgs](tbl, "bad_type", LookupSpec{Where: []string{"code"}})
		require.ErrorContains(t, err, "does not match")

		_, err = TryDefineLookup[staticCrudItem, int64, NoArgs](tbl, "overlap_null", LookupSpec{IsNull: []string{"released_at"}, IsNotNull: []string{"released_at"}})
		require.ErrorContains(t, err, "both IsNull and IsNotNull")
		_, err = TryDefineLookup[staticCrudItem, int64, compositeArgs](tbl, "overlap_where_null", LookupSpec{Where: []string{"code", "region"}, IsNull: []string{"code"}})
		require.ErrorContains(t, err, "both Where and IsNull")

		roReg := NewRegistry(RegistryConfig[struct{}]{})
		roTbl := Define(roReg, TableSpec[strictItem, int64]{Name: "public.items", ReadOnly: true})
		_, err = TryDefineLookup[strictItem, int64, NoArgs](roTbl, "lock_ro", LookupSpec{ForUpdate: true})
		require.ErrorIs(t, err, ErrReadOnly)

		insTbl := Define(roReg, TableSpec[strictItem, int64]{Name: "public.entries", WriteMode: WriteInsertOnly})
		_, err = TryDefineLookup[strictItem, int64, NoArgs](insTbl, "read_ins", LookupSpec{})
		require.ErrorIs(t, err, ErrOperationDenied)

		planSrc := DefinePlanSource(roReg, TableSpec[strictItem, int64]{Name: "public.notes", RelationScope: Global()})
		_, err = TryDefineLookup[strictItem, int64, NoArgs](planSrc, "read_ps", LookupSpec{})
		require.ErrorIs(t, err, ErrOperationDenied)
	})
}

func TestDefinePatchValidationAndExecution(t *testing.T) {
	reg := newTestArrayRegistry(RegistryConfig[customTenant]{
		ScopeID:      func(s customTenant) any { return string(s) },
		Deny:         DenyLegacySQL | DenyUnscopedWrites,
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("numeric")},
	})
	tbl := Define(reg, TableSpec[staticCrudItem, int64]{
		Name:          "public.items",
		WriteMode:     WriteUpdateOnly,
		UpdateColumns: []string{"state", "note", "version", "released_at"},
	})

	type casArgs struct {
		ID            int64      `db:"id"`
		State         string     `db:"state"`
		ExpectedState string     `db:"expected_state"`
		Note          *string    `db:"note"`
		Version       int        `db:"version"`
		ExpectedVer   int        `db:"expected_version"`
		ReleasedAt    *time.Time `db:"released_at"`
	}
	transition := DefinePatch[staticCrudItem, int64, casArgs](tbl, "transition_state", PatchSpec{
		Set:   []string{"state", "note", "version", "released_at"},
		Where: []string{"id"},
		WhereParams: []ColumnParam{
			{Column: "state", Param: "expected_state"},
			{Column: "version", Param: "expected_version"},
		},
		IsNull: []string{"released_at"},
	})

	wantSQL := "UPDATE public.items SET state = $1, note = $2, version = $3, released_at = $4 WHERE id = $5 AND state = $6 AND version = $7 AND tenant_id = $8 AND released_at IS NULL AND deleted_at IS NULL"
	require.Equal(t, "transition_state", transition.Key())
	require.Equal(t, wantSQL, transition.SQL())

	def := transition.Definition()
	require.Equal(t, "public.items", def.Name)
	require.Len(t, def.Statements, 1)
	require.Equal(t, wantSQL, def.Statements["transition_state"])
	require.Len(t, def.Privileges, 2)
	require.Equal(t, DefinedPrivilege{Table: "public.items", Privilege: "UPDATE", Columns: []string{"state", "note", "version", "released_at"}}, def.Privileges[0])
	require.Equal(t, DefinedPrivilege{Table: "public.items", Privilege: "SELECT", Columns: []string{"id", "state", "version", "tenant_id", "released_at", "deleted_at"}}, def.Privileges[1])
	shape := def.StatementShapes["transition_state"]
	require.Equal(t, EffectWrite, shape.Effects)
	require.Len(t, shape.Inputs, 8)
	require.Empty(t, shape.Result)
	require.True(t, shape.Inputs[7].Scope)

	sess := &authFakeSession[customTenant]{
		scope:     "t1",
		authority: reg.SQLAuthority(),
		execRows:  1,
	}
	now := time.Now().UTC()
	bound := transition.Bind(sess).WithLogger(slog.Default())
	n, err := bound.Exec(t.Context(), casArgs{
		ID: 42, State: "closed", ExpectedState: "open", Version: 2, ExpectedVer: 1, ReleasedAt: &now,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Equal(t, CallExec, sess.lastMethod)
	require.Equal(t, []any{"closed", nil, 2, now, int64(42), "open", 1, "t1"}, sess.lastArgs)

	require.NoError(t, bound.ExecOne(t.Context(), casArgs{ID: 42, State: "closed", ExpectedState: "open", Version: 2, ExpectedVer: 1}))

	sess.execRows = 0
	require.ErrorIs(t, bound.ExecOne(t.Context(), casArgs{ID: 42, State: "closed", ExpectedState: "open", Version: 2, ExpectedVer: 1}), ErrNotFound)

	sess.execRows = 2
	require.ErrorIs(t, bound.ExecOne(t.Context(), casArgs{ID: 42, State: "closed", ExpectedState: "open", Version: 2, ExpectedVer: 1}), ErrRowCount)

	sess.readOnly = true
	_, err = transition.Bind(sess).Exec(t.Context(), casArgs{})
	require.ErrorIs(t, err, ErrReadOnly)
	sess.readOnly = false

	sess.unscoped = true
	_, err = transition.Bind(sess).Exec(t.Context(), casArgs{})
	require.ErrorIs(t, err, ErrCapabilityDenied)
	sess.unscoped = false

	t.Run("validation errors", func(t *testing.T) {
		type simpleArgs struct {
			ID    int64  `db:"id"`
			State string `db:"state"`
			Code  string `db:"code"`
		}
		_, err := TryDefinePatch[staticCrudItem, int64, simpleArgs](tbl, "empty_set", PatchSpec{Where: []string{"id"}})
		require.ErrorContains(t, err, "Set requires")
		_, err = TryDefinePatch[staticCrudItem, int64, simpleArgs](tbl, "full_table", PatchSpec{Set: []string{"state"}})
		require.ErrorContains(t, err, "at least one")
		_, err = TryDefinePatch[staticCrudItem, int64, simpleArgs](tbl, "disallowed_col", PatchSpec{Set: []string{"code"}, Where: []string{"id"}})
		require.ErrorIs(t, err, ErrOperationDenied)

		fullReg := newTestArrayRegistry(RegistryConfig[customTenant]{ScopeID: func(s customTenant) any { return string(s) }})
		fullTbl := Define(fullReg, TableSpec[staticCrudItem, int64]{Name: "public.items"})
		type protectedArgs struct {
			ID        int64        `db:"id"`
			Tenant    customTenant `db:"tenant_id"`
			CreatedBy string       `db:"created_by"`
			State     string       `db:"state"`
		}
		_, err = TryDefinePatch[staticCrudItem, int64, protectedArgs](fullTbl, "set_key", PatchSpec{Set: []string{"id"}, Where: []string{"state"}})
		require.ErrorContains(t, err, "protected")
		_, err = TryDefinePatch[staticCrudItem, int64, protectedArgs](fullTbl, "set_scope", PatchSpec{Set: []string{"tenant_id"}, Where: []string{"id"}})
		require.ErrorContains(t, err, "protected")
		_, err = TryDefinePatch[staticCrudItem, int64, protectedArgs](fullTbl, "set_once", PatchSpec{Set: []string{"created_by"}, Where: []string{"id"}})
		require.ErrorContains(t, err, "protected")
		_, err = TryDefinePatch[staticCrudItem, int64, protectedArgs](fullTbl, "set_and_where_same", PatchSpec{Set: []string{"state"}, Where: []string{"state"}})
		require.ErrorContains(t, err, "WhereParams")
		_, err = TryDefinePatch[staticCrudItem, int64, protectedArgs](fullTbl, "param_collision", PatchSpec{
			Set:         []string{"state"},
			WhereParams: []ColumnParam{{Column: "state", Param: "state"}},
		})
		require.ErrorContains(t, err, "already bound")

		roTbl := Define(fullReg, TableSpec[strictItem, int64]{Name: "public.ro", ReadOnly: true})
		_, err = TryDefinePatch[strictItem, int64, struct {
			ID    int64  `db:"id"`
			Label string `db:"label"`
		}](roTbl, "ro_patch", PatchSpec{Set: []string{"label"}, Where: []string{"id"}})
		require.ErrorIs(t, err, ErrReadOnly)

		insTbl := Define(fullReg, TableSpec[strictItem, int64]{Name: "public.ins", WriteMode: WriteInsertOnly})
		_, err = TryDefinePatch[strictItem, int64, struct {
			ID    int64  `db:"id"`
			Label string `db:"label"`
		}](insTbl, "ins_patch", PatchSpec{Set: []string{"label"}, Where: []string{"id"}})
		require.ErrorIs(t, err, ErrOperationDenied)

		psTbl := DefinePlanSource(fullReg, TableSpec[strictItem, int64]{Name: "public.ps", RelationScope: Global()})
		_, err = TryDefinePatch[strictItem, int64, struct {
			ID    int64  `db:"id"`
			Label string `db:"label"`
		}](psTbl, "ps_patch", PatchSpec{Set: []string{"label"}, Where: []string{"id"}})
		require.ErrorIs(t, err, ErrOperationDenied)
	})
}

func TestDefineDeleteByValidationAndExecution(t *testing.T) {
	reg := newTestArrayRegistry(RegistryConfig[customTenant]{
		ScopeID:      func(s customTenant) any { return string(s) },
		Deny:         DenyLegacySQL,
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("numeric")},
	})
	tbl := Define(reg, TableSpec[staticCrudItem, int64]{
		Name:        "public.items",
		AllowDelete: true,
	})

	type delArgs struct {
		Region string `db:"region"`
	}
	purge := DefineDeleteBy[staticCrudItem, int64, delArgs](tbl, "purge_region", DeleteSpec{
		Where:     []string{"region"},
		IsNotNull: []string{"deleted_at"},
		IsNull:    []string{"released_at"},
	})
	wantSQL := "DELETE FROM public.items WHERE region = $1 AND tenant_id = $2 AND released_at IS NULL AND deleted_at IS NOT NULL"
	require.Equal(t, "purge_region", purge.Key())
	require.Equal(t, wantSQL, purge.SQL())

	def := purge.Definition()
	require.Equal(t, "public.items", def.Name)
	require.Len(t, def.Statements, 1)
	require.Equal(t, wantSQL, def.Statements["purge_region"])
	require.Equal(t, []DefinedPrivilege{
		{Table: "public.items", Privilege: "DELETE"},
		{Table: "public.items", Privilege: "SELECT", Columns: []string{"region", "tenant_id", "released_at", "deleted_at"}},
	}, def.Privileges)
	shape := def.StatementShapes["purge_region"]
	require.Equal(t, EffectWrite, shape.Effects)
	require.Len(t, shape.Inputs, 2)
	require.Empty(t, shape.Result)

	sess := &authFakeSession[customTenant]{scope: "t1", authority: reg.SQLAuthority(), execRows: 4}
	n, err := purge.Bind(sess).WithLogger(slog.Default()).Exec(t.Context(), delArgs{Region: "eu"})
	require.NoError(t, err)
	require.EqualValues(t, 4, n)
	require.Equal(t, CallExec, sess.lastMethod)
	require.Equal(t, []any{"eu", "t1"}, sess.lastArgs)

	sess.readOnly = true
	_, err = purge.Bind(sess).Exec(t.Context(), delArgs{Region: "eu"})
	require.ErrorIs(t, err, ErrReadOnly)

	t.Run("validation errors", func(t *testing.T) {
		_, err := TryDefineDeleteBy[staticCrudItem, int64, NoArgs](tbl, "empty_pred", DeleteSpec{})
		require.ErrorContains(t, err, "at least one")

		noDelTbl := Define(reg, TableSpec[strictItem, int64]{Name: "public.nodel"})
		_, err = TryDefineDeleteBy[strictItem, int64, struct {
			Label string `db:"label"`
		}](noDelTbl, "del", DeleteSpec{Where: []string{"label"}})
		require.ErrorIs(t, err, ErrOperationDenied)

		denyDelReg := NewRegistry(RegistryConfig[struct{}]{Deny: DenyDelete})
		denyTbl := Define(denyDelReg, TableSpec[strictItem, int64]{Name: "public.items"})
		_, err = TryDefineDeleteBy[strictItem, int64, struct {
			Label string `db:"label"`
		}](denyTbl, "del", DeleteSpec{Where: []string{"label"}})
		require.ErrorIs(t, err, ErrCapabilityDenied)

		roTbl := Define(reg, TableSpec[strictItem, int64]{Name: "public.ro", ReadOnly: true})
		_, err = TryDefineDeleteBy[strictItem, int64, struct {
			Label string `db:"label"`
		}](roTbl, "del", DeleteSpec{Where: []string{"label"}})
		require.ErrorIs(t, err, ErrReadOnly)

		updTbl := Define(reg, TableSpec[strictItem, int64]{Name: "public.upd", WriteMode: WriteUpdateOnly})
		_, err = TryDefineDeleteBy[strictItem, int64, struct {
			Label string `db:"label"`
		}](updTbl, "del", DeleteSpec{Where: []string{"label"}})
		require.ErrorIs(t, err, ErrOperationDenied)

		psTbl := DefinePlanSource(reg, TableSpec[strictItem, int64]{Name: "public.ps", RelationScope: Global(), AllowDelete: true})
		_, err = TryDefineDeleteBy[strictItem, int64, struct {
			Label string `db:"label"`
		}](psTbl, "del", DeleteSpec{Where: []string{"label"}})
		require.ErrorIs(t, err, ErrOperationDenied)
	})
}

func TestOmitDefaultStatementsAndUpsertDefinition(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{Deny: DenyLegacySQL})
	type minimalItem struct {
		ID    int64  `db:"id,key,serial"`
		Code  string `db:"code"`
		State string `db:"state"`
		Note  string `db:"note,coalesce"`
	}
	tbl := Define(reg, TableSpec[minimalItem, int64]{
		Name:                  "public.items",
		RelationScope:         ByRLS(),
		AllowDelete:           true,
		OmitDefaultStatements: true,
	})

	initial := tbl.Definition()
	require.Empty(t, initial.Statements)
	require.NotNil(t, initial.Privileges)
	require.Empty(t, initial.Privileges)
	require.Len(t, initial.Columns, 4)

	sess := &authFakeSession[struct{}]{authority: reg.SQLAuthority(), execRows: 1}
	_, err := tbl.Bind(sess).Get(t.Context(), 1)
	require.ErrorIs(t, err, ErrLegacySQL)

	type codeArgs struct {
		Code string `db:"code"`
	}
	type patchArgs struct {
		Code  string `db:"code"`
		State string `db:"state"`
	}
	lookup := DefineLookup[minimalItem, int64, codeArgs](tbl, "by_code", LookupSpec{Where: []string{"code"}})
	patch := DefinePatch[minimalItem, int64, patchArgs](tbl, "set_state", PatchSpec{Set: []string{"state"}, Where: []string{"code"}})
	del := DefineDeleteBy[minimalItem, int64, codeArgs](tbl, "delete_by_code", DeleteSpec{Where: []string{"code"}})
	ups := tbl.DefineUpsert("put_code", UpsertSpec{
		Conflict:  []string{"code"},
		Update:    []string{"state", "note"},
		Returning: []string{"id", "note"},
	})

	require.Contains(t, ups.SQL(), "RETURNING id, COALESCE(note, '') AS note")

	upsDef := ups.Definition()
	require.Equal(t, "public.items", upsDef.Name)
	require.Len(t, upsDef.Statements, 1)
	require.Equal(t, ups.SQL(), upsDef.Statements["put_code"])
	require.Equal(t, []DefinedPrivilege{
		{Table: "public.items", Privilege: "INSERT", Columns: []string{"code", "state", "note"}},
		{Table: "public.items", Privilege: "USAGE", Sequence: "id"},
		{Table: "public.items", Privilege: "SELECT", Columns: []string{"code", "state", "note", "id"}},
		{Table: "public.items", Privilege: "UPDATE", Columns: []string{"state", "note"}},
	}, upsDef.Privileges)
	upsShape := upsDef.StatementShapes["put_code"]
	require.Equal(t, EffectWrite, upsShape.Effects)
	require.Len(t, upsShape.Inputs, 3)
	require.Len(t, upsShape.Result, 2)
	require.Equal(t, []string{"public.items"}, upsShape.ForceRLS)

	after := tbl.Definition()
	require.ElementsMatch(t, []string{"by_code", "set_state", "delete_by_code", "put_code"}, []string{
		lookup.Key(), patch.Key(), del.Key(), ups.Key(),
	})
	require.Len(t, after.Statements, 4)
	require.Contains(t, after.Statements, "by_code")
	require.Contains(t, after.Statements, "set_state")
	require.Contains(t, after.Statements, "delete_by_code")
	require.Contains(t, after.Statements, "put_code")

	sess.scanFn = func(dest ...any) error {
		*dest[0].(*int64) = 9
		*dest[1].(*string) = "ok"
		return nil
	}
	row := minimalItem{Code: "C1", State: "open", Note: "hi"}
	changed, err := tbl.Bind(sess).Upsert(t.Context(), ups, &row)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(9), row.ID)
	require.Equal(t, "ok", row.Note)
}

type plainFakeSession[S any] struct {
	scope     S
	unscoped  bool
	readOnly  bool
	lastQuery string
	lastArgs  []any
	execRows  int64
	execErr   error
	scanFn    func(dest ...any) error
	eachRows  [][]any
	eachErr   error
}

func (s *plainFakeSession[S]) Scope() S       { return s.scope }
func (s *plainFakeSession[S]) Unscoped() bool { return s.unscoped }
func (s *plainFakeSession[S]) ReadOnly() bool { return s.readOnly }
func (s *plainFakeSession[S]) Exec(_ context.Context, query string, args ...any) (int64, error) {
	s.lastQuery, s.lastArgs = query, args
	return s.execRows, s.execErr
}
func (s *plainFakeSession[S]) Scan(_ context.Context, query string, args []any, dest ...any) error {
	s.lastQuery, s.lastArgs = query, args
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}
func (s *plainFakeSession[S]) Returning(_ context.Context, query string, args []any, dest ...any) error {
	s.lastQuery, s.lastArgs = query, args
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}
func (s *plainFakeSession[S]) Each(_ context.Context, query string, args []any, decode func(func(...any) error) error) error {
	s.lastQuery, s.lastArgs = query, args
	if s.eachErr != nil {
		return s.eachErr
	}
	for _, r := range s.eachRows {
		if err := decode(func(dest ...any) error {
			for i := range dest {
				reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(r[i]))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func TestStaticTablePlansDirectSessionAndNilSafety(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{})
	type plainItem struct {
		ID    int64  `db:"id,key,serial"`
		Code  string `db:"code"`
		State string `db:"state"`
	}
	type codeArgs struct {
		Code string `db:"code"`
	}
	type patchArgs struct {
		Code  string `db:"code"`
		State string `db:"state"`
	}
	tbl := Define(reg, TableSpec[plainItem, int64]{
		Name:          "public.items",
		RelationScope: Global(),
		AllowDelete:   true,
	})
	lookup := DefineLookup[plainItem, int64, codeArgs](tbl, "by_code", LookupSpec{Where: []string{"code"}})
	patch := DefinePatch[plainItem, int64, patchArgs](tbl, "set_state", PatchSpec{Set: []string{"state"}, Where: []string{"code"}})
	del := DefineDeleteBy[plainItem, int64, codeArgs](tbl, "del_code", DeleteSpec{Where: []string{"code"}})

	sess := &plainFakeSession[struct{}]{
		execRows: 1,
		eachRows: [][]any{
			{int64(11), "A1", "open"},
			{int64(12), "A1", "closed"},
		},
	}

	_, err := lookup.Bind(sess).One(t.Context(), codeArgs{Code: "A1"})
	require.ErrorIs(t, err, ErrMultipleRows)
	_, err = lookup.Bind(sess).Get(t.Context(), codeArgs{Code: "A1"})
	require.ErrorIs(t, err, ErrMultipleRows)

	rows, err := lookup.Bind(sess).All(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.Len(t, rows, 2)

	sess.eachRows = [][]any{{int64(11), "A1", "open"}}
	one, err := lookup.Bind(sess).One(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.Equal(t, plainItem{ID: 11, Code: "A1", State: "open"}, one)

	got, err := lookup.Bind(sess).Get(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, int64(11), got.ID)

	sess.scanFn = func(dest ...any) error {
		*dest[0].(*bool) = true
		return nil
	}
	exists, err := lookup.Bind(sess).Exists(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.True(t, exists)

	sess.scanFn = func(dest ...any) error {
		*dest[0].(*int64) = 2
		return nil
	}
	cnt, err := lookup.Bind(sess).Count(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.EqualValues(t, 2, cnt)

	sess.eachRows = nil
	_, err = lookup.Bind(sess).One(t.Context(), codeArgs{Code: "Z"})
	require.ErrorIs(t, err, ErrNotFound)
	missing, err := lookup.Bind(sess).Get(t.Context(), codeArgs{Code: "Z"})
	require.NoError(t, err)
	require.Nil(t, missing)

	n, err := patch.Bind(sess).Exec(t.Context(), patchArgs{Code: "A1", State: "done"})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, patch.Bind(sess).ExecOne(t.Context(), patchArgs{Code: "A1", State: "done"}))
	sess.execRows = 0
	require.ErrorIs(t, patch.Bind(sess).ExecOne(t.Context(), patchArgs{Code: "A1", State: "done"}), ErrNotFound)
	sess.execRows = 2
	require.ErrorIs(t, patch.Bind(sess).ExecOne(t.Context(), patchArgs{Code: "A1", State: "done"}), ErrRowCount)

	sess.execRows = 3
	deleted, err := del.Bind(sess).Exec(t.Context(), codeArgs{Code: "A1"})
	require.NoError(t, err)
	require.EqualValues(t, 3, deleted)

	var nilLookup *LookupPlan[plainItem, int64, codeArgs, struct{}]
	var nilPatch *PatchPlan[plainItem, int64, patchArgs, struct{}]
	var nilDel *DeletePlan[plainItem, int64, codeArgs, struct{}]
	var nilUpsert *UpsertPlan[plainItem, int64, struct{}]
	_, err = nilLookup.Bind(sess).One(t.Context(), codeArgs{})
	require.ErrorIs(t, err, ErrStatementAuthority)
	_, err = nilPatch.Bind(sess).Exec(t.Context(), patchArgs{})
	require.ErrorIs(t, err, ErrStatementAuthority)
	_, err = nilDel.Bind(sess).Exec(t.Context(), codeArgs{})
	require.ErrorIs(t, err, ErrStatementAuthority)
	require.Empty(t, nilUpsert.Definition().Name)

	strictReg := NewRegistry(RegistryConfig[struct{}]{Deny: DenyLegacySQL})
	strictTbl := Define(strictReg, TableSpec[plainItem, int64]{Name: "public.items", RelationScope: Global()})
	strictLookup := DefineLookup[plainItem, int64, codeArgs](strictTbl, "by_code", LookupSpec{Where: []string{"code"}})
	_, err = strictLookup.Bind(sess).One(t.Context(), codeArgs{Code: "A1"})
	require.ErrorIs(t, err, ErrStatementAuthority)
}

func TestDefineInsertValidationAndExecution(t *testing.T) {
	reg := newTestArrayRegistry(RegistryConfig[customTenant]{
		ScopeID:      func(s customTenant) any { return string(s) },
		Deny:         DenyLegacySQL | DenyUnscopedWrites,
		TypeFamilies: []TypeFamily{TypeFamilyOf[customNumeric]("numeric")},
	})
	tbl := Define(reg, TableSpec[staticCrudItem, int64]{
		Name:                  "public.items",
		OmitDefaultStatements: true,
	})

	pureIns := DefineInsert(tbl, "insert_pure", InsertSpec{})
	wantPureSQL := "INSERT INTO public.items (tenant_id, code, region, state, note, rank, score, amount, active, tags, created_by, secret_tok, version, released_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)"
	require.Equal(t, "insert_pure", pureIns.Key())
	require.Equal(t, wantPureSQL, pureIns.SQL())

	pureDef := pureIns.Definition()
	require.Equal(t, "public.items", pureDef.Name)
	require.Equal(t, wantPureSQL, pureDef.Statements["insert_pure"])
	require.Len(t, pureDef.Privileges, 2)
	require.Equal(t, "INSERT", pureDef.Privileges[0].Privilege)
	require.Equal(t, DefinedPrivilege{Table: "public.items", Privilege: "USAGE", Sequence: "id"}, pureDef.Privileges[1])
	pureShape := pureDef.StatementShapes["insert_pure"]
	require.Equal(t, EffectWrite, pureShape.Effects)
	require.Len(t, pureShape.Inputs, 14)
	require.True(t, pureShape.Inputs[0].Scope)
	require.Empty(t, pureShape.Result)
	require.Equal(t, []ShapeAccess{{Relation: "public.items", Command: "INSERT"}}, pureShape.Access)

	retIns := DefineInsert(tbl, "insert_ret", InsertSpec{Returning: []string{"id", "note"}})
	wantRetSQL := wantPureSQL + " RETURNING id, COALESCE(note, '') AS note"
	require.Equal(t, wantRetSQL, retIns.SQL())
	retDef := retIns.Definition()
	require.Len(t, retDef.Privileges, 3)
	require.Equal(t, DefinedPrivilege{Table: "public.items", Privilege: "SELECT", Columns: []string{"id", "note"}}, retDef.Privileges[2])
	retShape := retDef.StatementShapes["insert_ret"]
	require.Len(t, retShape.Result, 2)
	require.Equal(t, "id", retShape.Result[0].Name)
	require.Equal(t, "note", retShape.Result[1].Name)
	require.Equal(t, []ShapeAccess{
		{Relation: "public.items", Command: "INSERT"},
		{Relation: "public.items", Command: "SELECT"},
	}, retShape.Access)

	sess := &authFakeSession[customTenant]{
		scope:     "t1",
		authority: reg.SQLAuthority(),
		execRows:  1,
	}
	row := staticCrudItem{Tenant: "t1", Code: "C1", Region: "us", State: "open", CreatedBy: "u1", Version: 1}
	require.NoError(t, pureIns.Bind(sess).WithLogger(slog.Default()).Exec(t.Context(), &row))
	require.Equal(t, CallExec, sess.lastMethod)
	require.Equal(t, wantPureSQL, sess.lastQuery)

	batch := []staticCrudItem{
		{Tenant: "t1", Code: "C2", Region: "us", State: "open", CreatedBy: "u1", Version: 1},
		{Tenant: "t1", Code: "C3", Region: "eu", State: "open", CreatedBy: "u1", Version: 1},
	}
	n, err := pureIns.Bind(sess).ExecMany(t.Context(), batch)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)

	n, err = pureIns.Bind(sess).ExecMany(t.Context(), nil)
	require.NoError(t, err)
	require.Zero(t, n)

	sess.execRows = 0
	require.ErrorIs(t, pureIns.Bind(sess).Exec(t.Context(), &row), ErrRowCount)
	sess.execRows = 1

	wrongScope := row
	wrongScope.Tenant = "t2"
	require.ErrorIs(t, pureIns.Bind(sess).Exec(t.Context(), &wrongScope), ErrScopeMismatch)
	_, err = pureIns.Bind(sess).ExecMany(t.Context(), []staticCrudItem{row, wrongScope})
	require.ErrorIs(t, err, ErrScopeMismatch)

	require.ErrorContains(t, pureIns.Bind(sess).Exec(t.Context(), nil), "row is required")

	sess.readOnly = true
	require.ErrorIs(t, pureIns.Bind(sess).Exec(t.Context(), &row), ErrReadOnly)
	_, err = pureIns.Bind(sess).ExecMany(t.Context(), batch)
	require.ErrorIs(t, err, ErrReadOnly)
	sess.readOnly = false

	sess.unscoped = true
	require.ErrorIs(t, pureIns.Bind(sess).Exec(t.Context(), &row), ErrCapabilityDenied)
	sess.unscoped = false

	var nextID int64 = 100
	sess.scanFn = func(dest ...any) error {
		nextID++
		*dest[0].(*int64) = nextID
		*dest[1].(*string) = "coalesced"
		return nil
	}
	require.NoError(t, retIns.Bind(sess).Exec(t.Context(), &row))
	require.Equal(t, CallReturning, sess.lastMethod)
	require.Equal(t, int64(101), row.ID)
	require.Equal(t, "coalesced", row.Note)

	n, err = retIns.Bind(sess).ExecMany(t.Context(), batch)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.Equal(t, int64(102), batch[0].ID)
	require.Equal(t, int64(103), batch[1].ID)
	require.Equal(t, "coalesced", batch[1].Note)

	plainReg := NewRegistry(RegistryConfig[struct{}]{})
	type simpleRow struct {
		ID   int64  `db:"id,key,serial"`
		Code string `db:"code"`
		Note string `db:"note,coalesce"`
	}
	plainTbl := Define(plainReg, TableSpec[simpleRow, int64]{Name: "public.items", RelationScope: Global()})
	directPure := DefineInsert(plainTbl, "ins_pure", InsertSpec{})
	directRet := DefineInsert(plainTbl, "ins_ret", InsertSpec{Returning: []string{"id", "note"}})
	plainSess := &plainFakeSession[struct{}]{
		execRows: 1,
		scanFn: func(dest ...any) error {
			*dest[0].(*int64) = 55
			*dest[1].(*string) = "hi"
			return nil
		},
	}
	sr := simpleRow{Code: "X"}
	require.NoError(t, directPure.Bind(plainSess).Exec(t.Context(), &sr))
	require.NoError(t, directRet.Bind(plainSess).Exec(t.Context(), &sr))
	require.Equal(t, int64(55), sr.ID)
	require.Equal(t, "hi", sr.Note)
	plainSess.execRows = 0
	require.ErrorIs(t, directPure.Bind(plainSess).Exec(t.Context(), &sr), ErrRowCount)

	var nilPlan *InsertPlan[simpleRow, int64, struct{}]
	require.Empty(t, nilPlan.Definition().Name)
	require.ErrorIs(t, nilPlan.Bind(plainSess).Exec(t.Context(), &sr), ErrStatementAuthority)
	_, err = nilPlan.Bind(plainSess).ExecMany(t.Context(), []simpleRow{sr})
	require.ErrorIs(t, err, ErrStatementAuthority)

	require.ErrorIs(t, pureIns.Bind(&plainFakeSession[customTenant]{scope: "t1"}).Exec(t.Context(), &row), ErrStatementAuthority)

	t.Run("validation errors", func(t *testing.T) {
		_, err := TryDefineInsert[simpleRow, int64, struct{}](nil, "k", InsertSpec{})
		require.ErrorContains(t, err, "table is required")

		_, err = TryDefineInsert(tbl, "", InsertSpec{})
		require.ErrorContains(t, err, "statement key is required")

		_, err = TryDefineInsert(tbl, "insert_pure", InsertSpec{})
		require.ErrorContains(t, err, "already registered")

		_, err = TryDefineInsert(tbl, "bad_ret", InsertSpec{Returning: []string{"missing"}})
		require.ErrorContains(t, err, "not declared")

		_, err = TryDefineInsert(tbl, "dup_ret", InsertSpec{Returning: []string{"id", "id"}})
		require.ErrorContains(t, err, "declared twice")

		roReg := NewRegistry(RegistryConfig[struct{}]{})
		roTbl := Define(roReg, TableSpec[simpleRow, int64]{Name: "public.ro", RelationScope: Global(), ReadOnly: true})
		_, err = TryDefineInsert(roTbl, "ins", InsertSpec{})
		require.ErrorIs(t, err, ErrReadOnly)

		updTbl := Define(roReg, TableSpec[simpleRow, int64]{Name: "public.upd", RelationScope: Global(), WriteMode: WriteUpdateOnly})
		_, err = TryDefineInsert(updTbl, "ins", InsertSpec{})
		require.ErrorIs(t, err, ErrOperationDenied)

		insOnlyTbl := Define(roReg, TableSpec[simpleRow, int64]{Name: "public.ins", RelationScope: Global(), WriteMode: WriteInsertOnly, OmitDefaultStatements: true})
		okPlan, err := TryDefineInsert(insOnlyTbl, "ins_only", InsertSpec{})
		require.NoError(t, err)
		require.Len(t, okPlan.Definition().Privileges, 2)
		_, err = TryDefineInsert(insOnlyTbl, "ins_only_ret", InsertSpec{Returning: []string{"id"}})
		require.ErrorIs(t, err, ErrOperationDenied)

		psTbl := DefinePlanSource(roReg, TableSpec[simpleRow, int64]{Name: "public.ps", RelationScope: Global()})
		_, err = TryDefineInsert(psTbl, "ins", InsertSpec{})
		require.ErrorIs(t, err, ErrOperationDenied)
	})
}

func TestUpsertConflictNullabilityPredicates(t *testing.T) {
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
		Deny:    DenyLegacySQL,
	})
	type extItem struct {
		ID        int64        `db:"id,key,serial"`
		Tenant    customTenant `db:"tenant_id,scope"`
		ExtKey    *string      `db:"ext_key"`
		State     string       `db:"state"`
		Note      string       `db:"note,coalesce"`
		DeletedAt *time.Time   `db:"deleted_at,deleted"`
	}
	tbl := Define(reg, TableSpec[extItem, int64]{
		Name:                  "public.items",
		OmitDefaultStatements: true,
	})

	dnPlan := tbl.DefineUpsert("put_ext_dn", UpsertSpec{
		Conflict:          []string{"tenant_id", "ext_key"},
		ConflictIsNull:    []string{"deleted_at"},
		ConflictIsNotNull: []string{"ext_key"},
	})
	require.Contains(t, dnPlan.SQL(), "ON CONFLICT (tenant_id, ext_key) WHERE deleted_at IS NULL AND ext_key IS NOT NULL DO NOTHING")
	dnDef := dnPlan.Definition()
	require.Equal(t, DefinedPrivilege{
		Table:     "public.items",
		Privilege: "SELECT",
		Columns:   []string{"tenant_id", "ext_key", "deleted_at"},
	}, dnDef.Privileges[2])

	duPlan := tbl.DefineUpsert("put_ext_du", UpsertSpec{
		Conflict:          []string{"tenant_id", "ext_key"},
		ConflictIsNull:    []string{"deleted_at"},
		ConflictIsNotNull: []string{"ext_key"},
		Update:            []string{"state", "note"},
		Returning:         []string{"id", "note"},
	})
	require.Contains(t, duPlan.SQL(), "ON CONFLICT (tenant_id, ext_key) WHERE deleted_at IS NULL AND ext_key IS NOT NULL DO UPDATE SET state = EXCLUDED.state, note = EXCLUDED.note RETURNING id, COALESCE(note, '') AS note")
	duDef := duPlan.Definition()
	require.Equal(t, DefinedPrivilege{
		Table:     "public.items",
		Privilege: "SELECT",
		Columns:   []string{"tenant_id", "ext_key", "deleted_at", "state", "note", "id"},
	}, duDef.Privileges[2])

	t.Run("validation errors", func(t *testing.T) {
		_, err := tbl.TryDefineUpsert("undecl_null", UpsertSpec{
			Conflict:       []string{"ext_key"},
			ConflictIsNull: []string{"missing"},
		})
		require.ErrorContains(t, err, "not declared")

		_, err = tbl.TryDefineUpsert("dup_null", UpsertSpec{
			Conflict:       []string{"ext_key"},
			ConflictIsNull: []string{"deleted_at", "deleted_at"},
		})
		require.ErrorContains(t, err, "declared twice")

		_, err = tbl.TryDefineUpsert("undecl_notnull", UpsertSpec{
			Conflict:          []string{"ext_key"},
			ConflictIsNotNull: []string{"missing"},
		})
		require.ErrorContains(t, err, "not declared")

		_, err = tbl.TryDefineUpsert("dup_notnull", UpsertSpec{
			Conflict:          []string{"ext_key"},
			ConflictIsNotNull: []string{"ext_key", "ext_key"},
		})
		require.ErrorContains(t, err, "declared twice")

		_, err = tbl.TryDefineUpsert("overlap", UpsertSpec{
			Conflict:          []string{"ext_key"},
			ConflictIsNull:    []string{"ext_key"},
			ConflictIsNotNull: []string{"ext_key"},
		})
		require.ErrorContains(t, err, "both ConflictIsNull and ConflictIsNotNull")

		_, err = tbl.TryDefineUpsert("scope_null", UpsertSpec{
			Conflict:       []string{"ext_key"},
			ConflictIsNull: []string{"tenant_id"},
		})
		require.ErrorContains(t, err, "scope column")

		_, err = tbl.TryDefineUpsert("scope_notnull", UpsertSpec{
			Conflict:          []string{"ext_key"},
			ConflictIsNotNull: []string{"tenant_id"},
		})
		require.ErrorContains(t, err, "scope column")

		insReg := NewRegistry(RegistryConfig[struct{}]{})
		type insRow struct {
			ID     int64   `db:"id,key,serial"`
			ExtKey *string `db:"ext_key"`
		}
		insTbl := Define(insReg, TableSpec[insRow, int64]{Name: "public.entries", RelationScope: Global(), WriteMode: WriteInsertOnly})
		_, err = insTbl.TryDefineUpsert("ins_only_pred", UpsertSpec{ConflictIsNotNull: []string{"ext_key"}})
		require.ErrorIs(t, err, ErrOperationDenied)
	})
}

type tokenID [16]byte

func (id tokenID) Value() (driver.Value, error) {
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

func (id *tokenID) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("unsupported tokenID scan %T", src)
	}
	clean := strings.ReplaceAll(s, "-", "")
	b, err := hex.DecodeString(clean)
	if err != nil || len(b) != 16 {
		return fmt.Errorf("invalid tokenID %q", s)
	}
	copy(id[:], b)
	return nil
}

type ptrOnlyValuer struct {
	s string
}

func (p *ptrOnlyValuer) Value() (driver.Value, error) {
	if p == nil {
		return nil, errors.New("nil ptrOnlyValuer")
	}
	return p.s, nil
}

func (p *ptrOnlyValuer) Scan(src any) error {
	switch v := src.(type) {
	case string:
		p.s = v
	case []byte:
		p.s = string(v)
	default:
		return fmt.Errorf("unsupported ptrOnlyValuer scan %T", src)
	}
	return nil
}

type registeredTag struct {
	v string
}

type registeredTagCodec struct {
	p *registeredTag
}

func (c registeredTagCodec) Scan(src any) error {
	switch v := src.(type) {
	case string:
		c.p.v = v
	case []byte:
		c.p.v = string(v)
	default:
		return fmt.Errorf("unsupported registeredTag scan %T", src)
	}
	return nil
}

func (c registeredTagCodec) Value() (driver.Value, error) { return c.p.v, nil }

func TestPointerValuerWriteArgUnwrapping(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{
		TypeFamilies: []TypeFamily{
			TypeFamilyOf[tokenID]("uuid"),
			TypeFamilyOf[customNumeric]("numeric"),
			TypeFamilyOf[ptrOnlyValuer]("text"),
			TypeFamilyOf[registeredTag]("text"),
		},
	})
	RegisterType(reg, func(p *registeredTag) any { return registeredTagCodec{p: p} })

	type ptrRow struct {
		ID         int64          `db:"id,key,serial"`
		Code       string         `db:"code"`
		OwnToken   tokenID        `db:"own_token"`
		ParentID   *tokenID       `db:"parent_id"`
		OriginID   *tokenID       `db:"origin_id,once"`
		Amount     *customNumeric `db:"amount"`
		Note       *string        `db:"note"`
		Count      *int64         `db:"count"`
		ReleasedAt *time.Time     `db:"released_at"`
		PtrVal     *ptrOnlyValuer `db:"ptr_val"`
		RegTag     *registeredTag `db:"reg_tag"`
		ExtraRef   *tokenID       `db:"-"`
		Version    int            `db:"version,version"`
		DeletedAt  *time.Time     `db:"deleted_at,deleted"`
	}

	tbl := Define(reg, TableSpec[ptrRow, int64]{
		Name:          "public.items",
		RelationScope: Global(),
		Columns: []Column[ptrRow]{
			Col("extra_ref", func(r *ptrRow) any { return &r.ExtraRef }),
		},
	})
	insPure := DefineInsert(tbl, "ins_pure", InsertSpec{})
	insRet := DefineInsert(tbl, "ins_ret", InsertSpec{Returning: []string{"id", "parent_id"}})
	ups := tbl.DefineUpsert("put_code", UpsertSpec{Conflict: []string{"code"}, Update: []string{"parent_id", "amount", "note"}})

	verifyDriverSafe := func(args []any) {
		t.Helper()
		for i, a := range args {
			if a == nil {
				continue
			}
			rv := reflect.ValueOf(a)
			if rv.Kind() == reflect.Pointer && rv.Elem().Kind() == reflect.Pointer {
				t.Fatalf("arg[%d] is a double pointer %T", i, a)
			}
			if v, ok := a.(driver.Valuer); ok {
				_, err := v.Value()
				require.NoError(t, err, "arg[%d] (%T) Value() failed", i, a)
			}
		}
	}

	own := tokenID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	parent := tokenID{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	origin := tokenID{9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9}
	extra := tokenID{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}
	amt := customNumeric("12.3400")
	note := "hello"
	cnt := int64(99)
	now := time.Now().UTC().Truncate(time.Microsecond)
	pv := ptrOnlyValuer{s: "pv1"}
	rt := registeredTag{v: "tag1"}

	nilRow := ptrRow{ID: 1, Code: "NIL", OwnToken: own, Version: 1}
	fullRow := ptrRow{
		ID: 2, Code: "FULL", OwnToken: own, ParentID: &parent, OriginID: &origin,
		Amount: &amt, Note: &note, Count: &cnt, ReleasedAt: &now,
		PtrVal: &pv, RegTag: &rt, ExtraRef: &extra, Version: 1,
	}

	sess := &plainFakeSession[struct{}]{execRows: 1}
	rows := tbl.Bind(sess)

	nilArgs := rows.Args(nilRow)
	verifyDriverSafe(nilArgs)
	require.Nil(t, nilArgs[2])
	require.Nil(t, nilArgs[3])
	require.Nil(t, nilArgs[4])
	require.Nil(t, nilArgs[5])
	require.Nil(t, nilArgs[6])
	require.Nil(t, nilArgs[7])
	require.Nil(t, nilArgs[8])
	require.Nil(t, nilArgs[9])
	require.Nil(t, nilArgs[11])

	fullArgs := rows.Args(fullRow)
	verifyDriverSafe(fullArgs)
	require.Equal(t, parent, fullArgs[2])
	require.Equal(t, origin, fullArgs[3])
	require.Equal(t, amt, fullArgs[4])
	require.Equal(t, &note, fullArgs[5])
	require.Equal(t, &cnt, fullArgs[6])
	require.Equal(t, &now, fullArgs[7])
	require.Equal(t, &pv, fullArgs[8])
	require.IsType(t, registeredTagCodec{}, fullArgs[9])
	require.Equal(t, extra, fullArgs[11])

	sess.scanFn = func(dest ...any) error {
		if len(dest) == 1 {
			*dest[0].(*int64) = 10
		} else if len(dest) == 2 {
			*dest[0].(*int64) = 10
			*dest[1].(**tokenID) = nil
		}
		return nil
	}
	rNil := nilRow
	require.NoError(t, rows.Insert(t.Context(), &rNil))
	verifyDriverSafe(sess.lastArgs)
	rFull := fullRow
	require.NoError(t, rows.Insert(t.Context(), &rFull))
	verifyDriverSafe(sess.lastArgs)

	require.NoError(t, rows.InsertReturning(t.Context(), &rNil, "id", "parent_id"))
	verifyDriverSafe(sess.lastArgs)
	require.Nil(t, rNil.ParentID)

	sess.execRows = 2
	require.NoError(t, rows.InsertMany(t.Context(), []ptrRow{nilRow, fullRow}))
	verifyDriverSafe(sess.lastArgs)
	_, err := rows.UpsertMany(t.Context(), ups, []ptrRow{nilRow, fullRow})
	require.NoError(t, err)
	verifyDriverSafe(sess.lastArgs)

	sess.execRows = 1
	_, err = rows.Upsert(t.Context(), ups, &rNil)
	require.NoError(t, err)
	verifyDriverSafe(sess.lastArgs)
	_, err = rows.Upsert(t.Context(), ups, &rFull)
	require.NoError(t, err)
	verifyDriverSafe(sess.lastArgs)

	require.NoError(t, rows.Save(t.Context(), nilRow))
	verifyDriverSafe(sess.lastArgs)
	require.NoError(t, rows.Save(t.Context(), fullRow))
	verifyDriverSafe(sess.lastArgs)

	require.NoError(t, rows.SaveReturning(t.Context(), &rNil, "id", "parent_id"))
	verifyDriverSafe(sess.lastArgs)

	softRow := nilRow
	softRow.DeletedAt = &now
	require.NoError(t, rows.SoftDelete(t.Context(), softRow))
	verifyDriverSafe(sess.lastArgs)

	rows.remember(nilRow)
	require.NoError(t, rows.unchanged(t.Context(), nilRow))
	rows.remember(fullRow)
	require.NoError(t, rows.unchanged(t.Context(), fullRow))
	changedOnce := fullRow
	changedOnce.OriginID = nil
	require.ErrorIs(t, rows.unchanged(t.Context(), changedOnce), ErrOnce)

	require.NoError(t, insPure.Bind(sess).Exec(t.Context(), &rNil))
	verifyDriverSafe(sess.lastArgs)
	require.NoError(t, insPure.Bind(sess).Exec(t.Context(), &rFull))
	verifyDriverSafe(sess.lastArgs)
	_, err = insPure.Bind(sess).ExecMany(t.Context(), []ptrRow{nilRow, fullRow})
	require.NoError(t, err)
	verifyDriverSafe(sess.lastArgs)

	require.NoError(t, insRet.Bind(sess).Exec(t.Context(), &rNil))
	verifyDriverSafe(sess.lastArgs)
	_, err = insRet.Bind(sess).ExecMany(t.Context(), []ptrRow{nilRow, fullRow})
	require.NoError(t, err)
	verifyDriverSafe(sess.lastArgs)

	var scanTarget *registeredTag
	codec := wrapPtrType(reflect.TypeFor[registeredTag](), func(p any) any { return registeredTagCodec{p: p.(*registeredTag)} })(&scanTarget).(*ptrTypeCodec)
	vNil, err := codec.Value()
	require.NoError(t, err)
	require.Nil(t, vNil)
	require.NoError(t, codec.Scan("tag-scanned"))
	require.NotNil(t, scanTarget)
	require.Equal(t, "tag-scanned", scanTarget.v)
	vNonNil, err := codec.Value()
	require.NoError(t, err)
	require.Equal(t, "tag-scanned", vNonNil)
	require.NoError(t, codec.Scan(nil))
	require.Nil(t, scanTarget)
}
