package tabula

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditItem10_TableDefinitionIncludesUpsertShape(t *testing.T) {
	type item struct {
		ID   int64  `db:"id,key"`
		Code string `db:"code"`
	}
	reg := NewRegistry(RegistryConfig[struct{}]{})
	tbl := Define(reg, TableSpec[item, int64]{Name: "public.items"})
	plan := tbl.DefineUpsert("upsert_item", UpsertSpec{
		Conflict:  []string{"id"},
		Update:    []string{"code"},
		Returning: []string{"id", "code"},
	})

	planDef := plan.Definition()
	tblDef := tbl.Definition()
	require.Contains(t, planDef.StatementShapes, "upsert_item")
	require.Contains(t, tblDef.StatementShapes, "upsert_item")
	require.Equal(t, "upsert_item", tblDef.StatementQueries["upsert_item"])
	require.Equal(t, planDef.StatementShapes["upsert_item"].Inputs, tblDef.StatementShapes["upsert_item"].Inputs)
	require.Equal(t, planDef.StatementShapes["upsert_item"].Result, tblDef.StatementShapes["upsert_item"].Result)
}

func TestAuditItem11_PKOnlyTableNoInvalidUpdate(t *testing.T) {
	type tag struct {
		ID int64 `db:"id,key"`
	}
	reg := NewRegistry(RegistryConfig[customTenant]{ScopeID: func(s customTenant) any { return string(s) }})
	tbl := Define(reg, TableSpec[tag, int64]{Name: "public.tags"})
	def := tbl.Definition()
	require.NotContains(t, def.Statements, "update")
	require.NotContains(t, def.Statements, "update_returning")
	for _, priv := range def.Privileges {
		if priv.Privilege == "UPDATE" {
			require.NotEmpty(t, priv.Columns, "UPDATE privilege must not have empty columns")
		}
	}

	sess := &fakeSession{tenant: "t1", execRows: 1}
	rows := tbl.Bind(sess)
	err := rows.Save(t.Context(), tag{ID: 1})
	require.ErrorIs(t, err, ErrOperationDenied)
	row := tag{ID: 1}
	err = rows.SaveReturning(t.Context(), &row)
	require.ErrorIs(t, err, ErrOperationDenied)
}

func TestAuditItem15_SoftDeleteOutOfRangeMarkerRejected(t *testing.T) {
	reg := NewRegistry(RegistryConfig[struct{}]{})

	type rowInt8 struct {
		ID     int64 `db:"id,key"`
		Status int8  `db:"status,deleted"`
	}
	for _, bad := range []any{256, 128, -129, int64(300), uint8(200)} {
		_, err := TryDefine[rowInt8, int64](reg, TableSpec[rowInt8, int64]{
			Name:       "public.items",
			SoftDelete: &SoftDelete{DeletedValue: bad},
		})
		require.Error(t, err, "int8 DeletedValue %v must fail", bad)
	}
	_, err := TryDefine[rowInt8, int64](reg, TableSpec[rowInt8, int64]{
		Name:       "public.items",
		SoftDelete: &SoftDelete{DeletedValue: 1, AliveValue: 256},
	})
	require.Error(t, err)

	_, err = TryDefine[rowInt8, int64](reg, TableSpec[rowInt8, int64]{
		Name:       "public.items",
		SoftDelete: &SoftDelete{DeletedValue: 1, AliveValue: 0},
	})
	require.NoError(t, err)

	type rowUint8 struct {
		ID     int64 `db:"id,key"`
		Status uint8 `db:"status,deleted"`
	}
	for _, bad := range []any{-1, 256, int64(-10), uint64(300)} {
		_, err := TryDefine[rowUint8, int64](reg, TableSpec[rowUint8, int64]{
			Name:       "public.items",
			SoftDelete: &SoftDelete{DeletedValue: bad},
		})
		require.Error(t, err, "uint8 DeletedValue %v must fail", bad)
	}

	type rowInt64 struct {
		ID     int64 `db:"id,key"`
		Status int64 `db:"status,deleted"`
	}
	_, err = TryDefine[rowInt64, int64](reg, TableSpec[rowInt64, int64]{
		Name:       "public.items",
		SoftDelete: &SoftDelete{DeletedValue: uint64(math.MaxUint64)},
	})
	require.Error(t, err)
}
