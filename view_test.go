package tabula

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

type projectionRow struct {
	ID    int64    `db:"id"`
	Code  string   `db:"code"`
	Note  string   `db:"note,zero"`
	Tags  []string `db:"tags,array"`
	Extra string   `db:"-"`
}

func TestViewDefineColsAndValidation(t *testing.T) {
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
		ArrayColumn: func(ft reflect.Type) (func(any) any, error) {
			return func(p any) any { return p }, nil
		},
	})
	v := DefineView(reg, ViewSpec[projectionRow]{Name: "public.join_view"})
	require.Equal(t, "id, code, note, tags", v.Cols())
	require.Len(t, reg.DefinedViews(), 1)
	require.Empty(t, reg.Defined(), "views stay separate from table Defined()")

	// Invalid declarations fail cleanly.
	_, err := TryDefineView(reg, ViewSpec[projectionRow]{})
	require.EqualError(t, err, "tabula.DefineView: name is required")
	type badRole struct {
		ID int64 `db:"id,key"`
	}
	_, err = TryDefineView(reg, ViewSpec[badRole]{Name: "v"})
	require.EqualError(t, err, "tabula.DefineView v: column id: option key is not supported on a View")
}

func TestLockGetManyAndLockMany(t *testing.T) {
	var wrappedSlices []any
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID: func(s customTenant) any { return string(s) },
		ArrayArg: func(v any) any {
			wrappedSlices = append(wrappedSlices, v)
			return v
		},
	})
	tbl := Define(reg, TableSpec[customRow, int64]{Name: "public.custom_items", Order: "id DESC"})
	sess := &fakeSession{
		tenant:   "t-1",
		execRows: 1,
		scanFn: func(dest ...any) error {
			*dest[0].(*int64) = 10
			*dest[1].(*customTenant) = "t-1"
			*dest[2].(*string) = "beta"
			*dest[3].(*string) = "bob"
			*dest[4].(*int) = 1
			return nil
		},
		eachRows: [][]any{
			{int64(10), customTenant("t-1"), "beta", "bob", 1, nil},
			{int64(20), customTenant("t-1"), "gamma", "carol", 2, nil},
		},
	}
	rows := tbl.Bind(sess)

	// Empty GetMany / LockMany issue no SQL.
	got, err := rows.GetMany(t.Context(), nil)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Empty(t, sess.lastQuery)
	got, err = rows.LockMany(t.Context(), []int64{})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Empty(t, sess.lastQuery)

	// Lock applies scope + FOR UPDATE and remembers once columns.
	locked, err := rows.Lock(t.Context(), 10)
	require.NoError(t, err)
	require.Equal(t, int64(10), locked.ID)
	require.Contains(t, sess.lastQuery, "WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE")
	locked.CreatedBy = "tampered"
	require.ErrorIs(t, rows.Save(t.Context(), *locked), ErrOnce)

	// GetMany uses table order + ANY($1) through ArrayArg.
	got, err = rows.GetMany(t.Context(), []int64{20, 10})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Contains(t, sess.lastQuery, "WHERE id = ANY($1) AND tenant_id = $2 AND deleted_at IS NULL ORDER BY id DESC")
	require.Equal(t, []int64{20, 10}, wrappedSlices[0])

	// LockMany forces deterministic ORDER BY key ASC FOR UPDATE and remembers once columns.
	lockedBatch, err := rows.LockMany(t.Context(), []int64{20, 10})
	require.NoError(t, err)
	require.Len(t, lockedBatch, 2)
	require.Contains(t, sess.lastQuery, "WHERE id = ANY($1) AND tenant_id = $2 AND deleted_at IS NULL ORDER BY id ASC FOR UPDATE")
	lockedBatch[1].CreatedBy = "tampered"
	require.ErrorIs(t, rows.Save(t.Context(), lockedBatch[1]), ErrOnce)
}
