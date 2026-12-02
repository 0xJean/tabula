package plan

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

type lockFlag struct {
	Held bool `db:"held"`
}

func TestTypedRowLockModes(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	table := tabula.Define(reg, tabula.TableSpec[typedItem, int64]{Name: "public.items", RelationScope: tabula.Global()})
	layout := MapTable(table)
	source := layout.As(`i"d`)
	src := source.Rel()
	id := FieldOf(src, "id", Int8()).Expr()
	slot := Input("id", Int8())
	projection := Project(Output(view, "id", Int8()), id)
	base := Select(projection).From(source).Where(Eq(id, slot.Expr()))
	for strength, prefix := range map[RowLockStrength]string{ForUpdate: "UPDATE", ForNoKeyUpdate: "NO KEY UPDATE", ForShare: "SHARE", ForKeyShare: "KEY SHARE"} {
		for wait, suffix := range map[LockWait]string{Wait: "", SkipLocked: " SKIP LOCKED", NoWait: " NOWAIT"} {
			key := fmt.Sprintf("lock_%d_%d", strength, wait)
			p := DefineRead(view, key, base.Lock(ForRows(strength, src, wait)))
			shape, err := p.family.variant(false, nil, "data")
			require.NoError(t, err)
			require.Equal(t, `SELECT "_tabula_0"."id" AS "id" FROM "public"."items" AS "_tabula_0" WHERE ("_tabula_0"."id" OPERATOR(pg_catalog.=) CAST($1 AS "pg_catalog"."int8")) FOR `+prefix+` OF "_tabula_0"`+suffix, shape.compiled.SQL)
			require.Equal(t, []string{`"public"."items"`}, shape.shape.AnyColumnUpdate)
			require.Equal(t, tabula.EffectRowLock|tabula.EffectRead, shape.shape.Effects)
			require.Contains(t, shape.shape.Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"id"}})
			require.Equal(t, []tabula.ShapeAccess{{Relation: `"public"."items"`, Command: "SELECT"}}, shape.shape.Access)
			require.Equal(t, key, view.Definition().StatementQueries[shape.compiled.Key])
		}
	}

	before := view.Definition()
	for _, lock := range []RowLock{ForRows(0, src, Wait), ForRows(ForUpdate, src, Try), ForRows(0, Rel[typedItem]{}, 0)} {
		_, err := TryDefineRead(view, "invalid", base.Lock(lock))
		require.Error(t, err)
	}
	another := FromTable(table, `i"d`, tabula.Global())
	badLock := ForRows(ForUpdate, another, Wait)
	_, err := TryDefineRead(view, "invalid", base.Lock(badLock))
	require.ErrorContains(t, err, "visible physical occurrence")
	c, err := newTestCompiler(false, src.source)
	require.NoError(t, err)
	_, err = badLock.clause(c, new(tabula.StatementShape))
	require.ErrorContains(t, err, "outside")
	require.Equal(t, before, view.Definition())
	shareLock := ForRows(ForShare, src, Wait)
	_, err = TryDefineRead(view, "aggregate", Select(Project(Output(view, "id", Int8()), CountAll())).From(source).Lock(shareLock))
	require.ErrorContains(t, err, "row locks")
	_, err = TryDefineRead(view, "grouped", base.GroupBy(FieldOf(src, "id", Int8()).Column()).Lock(shareLock))
	require.ErrorContains(t, err, "ungrouped")
	_, err = TryDefineRead(view, "summary", base.Lock(shareLock).WithList(ReadListSpec{WithExists: true}))
	require.ErrorContains(t, err, "WithExists")
	_, err = TryDefineRead(view, "not_boolean", Select(projection).From(source).Where(Input("flag", tabula.CatalogType[bool]("public", "choice", nil)).Expr()).Lock(shareLock))
	require.ErrorContains(t, err, "pg_catalog.bool")
	require.Equal(t, before, view.Definition())

	for _, mode := range []tabula.TableSpec[typedItem, int64]{
		{Name: "public.jobs", RelationScope: tabula.Global(), ReadOnly: true},
		{Name: "public.notes", RelationScope: tabula.Global(), WriteMode: tabula.WriteInsertOnly},
	} {
		table := tabula.Define(reg, mode)
		s := MapTable(table).As("i")
		_, err := TryDefineRead(view, "denied",
			Select(Project(Output(view, "id", Int8()), FieldOf(s.Rel(), "id", Int8()).Expr())).From(s).Lock(ForRows(ForShare, s.Rel(), Wait)))
		if mode.ReadOnly {
			require.ErrorIs(t, err, tabula.ErrReadOnly)
		} else {
			require.ErrorIs(t, err, tabula.ErrOperationDenied)
		}
	}
}

func TestTypedRowLockScopeAndVisibility(t *testing.T) {
	type scoped struct {
		ID     int64        `db:"id,key"`
		Group  customTenant `db:"group_id,scope"`
		Status string       `db:"status,deleted"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	table := tabula.Define(reg, tabula.TableSpec[scoped, int64]{Name: "public.items", SoftDelete: &tabula.SoftDelete{DeletedValue: "removed", AliveValue: `open'\entry`}})
	require.Panics(t, func() { MapTable(table) })
	source := MapTable(table, ColumnType("group_id", tabula.CatalogType[customTenant]("pg_catalog", "text", nil))).As("i")
	src := source.Rel()
	id := FieldOf(src, "id", Int8()).Expr()
	slot := Input("id", Int8())
	plan := DefineRead(view, "scoped", Select(Project(Output(view, "id", Int8()), id)).From(source).Where(Eq(id, slot.Expr())).Lock(ForRows(ForUpdate, src, Wait)))
	def := view.Definition()
	require.Contains(t, def.Statements["scoped.scoped.data"], `("_tabula_0"."group_id" OPERATOR(pg_catalog.=) CAST($1 AS "pg_catalog"."text")) AND ("_tabula_0"."status" OPERATOR(pg_catalog.=) CAST($2 AS "pg_catalog"."text")) AND ("_tabula_0"."id" OPERATOR(pg_catalog.=) CAST($3 AS "pg_catalog"."int8"))`)
	require.Contains(t, def.StatementShapes["scoped.scoped.data"].Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"group_id", "id", "status"}})
	s := &routineSession{authority: reg.SQLAuthority(), method: tabula.CallEach}
	s.unscoped = true
	_, err := plan.Bind(s).Find(t.Context(), BindValue(slot, 1))
	require.ErrorContains(t, err, "unregistered")
	require.Zero(t, s.calls)
}

func lockStatusSnapshot[V any](t *testing.T, kind tabula.PGType[V], deleted, alive any, operator string, want any) tabula.ViewDefinition {
	t.Helper()
	type record struct {
		ID     int64 `db:"id,key"`
		Status V     `db:"status,deleted"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	table := tabula.Define(reg, tabula.TableSpec[record, int64]{Name: "public.items", RelationScope: tabula.Global(), SoftDelete: &tabula.SoftDelete{DeletedValue: deleted, AliveValue: alive}})
	source := MapTable(table, ColumnType("status", kind)).As("i")
	id := FieldOf(source.Rel(), "id", Int8())
	p := DefineRead(view, "visible", Select(Project(Output(view, "id", Int8()), id.Expr())).From(source).Lock(ForRows(ForUpdate, source.Rel(), Wait)))
	def := view.Definition()
	shape := def.StatementShapes["visible.global.data"]
	require.Contains(t, def.Statements["visible.global.data"], `("_tabula_0"."status" OPERATOR(pg_catalog.`+operator+`) CAST($1 AS `+typeID(kind).Qualified()+`))`)
	require.Equal(t, []tabula.ShapeInput{{Name: "@1:@live", Type: typeID(kind).Qualified(), Secret: true}}, shape.Inputs)
	require.Contains(t, shape.PhysicalColumns, tabula.ShapeColumn{Relation: `"public"."items"`, Name: "status", Type: typeID(kind).Qualified()})
	require.Contains(t, shape.SchemaUsage, typeID(kind).Schema)
	s := &routineSession{authority: reg.SQLAuthority(), method: tabula.CallEach}
	_, err := p.Bind(s).Find(t.Context())
	require.NoError(t, err)
	require.Equal(t, []any{want}, s.lastArgs)
	_, err = p.Bind(s).Find(t.Context(), BindValue(Input("@live", kind), *new(V)))
	require.Error(t, err)
	require.Equal(t, 1, s.calls)
	return def
}

func TestTypedLockBindsSoftDeleteStatus(t *testing.T) {
	type state string
	kind := tabula.CatalogType[state]("public", "state", func(s state) any { return string(s) })
	first := lockStatusSnapshot(t, kind, state("closed"), state(`one'\value`), "=", `one'\value`)
	second := lockStatusSnapshot(t, kind, state("closed"), state("two"), "=", "two")
	require.Equal(t, first, second)
	first = lockStatusSnapshot(t, Int4(), int32(3), nil, "<>", int32(3))
	second = lockStatusSnapshot(t, Int4(), int32(7), nil, "<>", int32(7))
	require.Equal(t, first, second)
}

func TestTypedLockTimestampVisibility(t *testing.T) {
	type record struct {
		ID      int64      `db:"id,key"`
		Removed *time.Time `db:"removed,deleted"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	table := tabula.Define(reg, tabula.TableSpec[record, int64]{Name: "public.items", RelationScope: tabula.Global()})
	source := MapTable(table).As("i")
	id := FieldOf(source.Rel(), "id", Int8()).Expr()
	DefineRead(view, "visible", Select(Project(Output(view, "id", Int8()), id)).From(source).Lock(ForRows(ForShare, source.Rel(), Wait)))
	def := view.Definition()
	const key = "visible.global.data"
	require.Contains(t, def.Statements[key], `("_tabula_0"."removed" IS NULL)`)
	require.Empty(t, def.StatementShapes[key].Inputs)
	require.Contains(t, def.StatementShapes[key].PhysicalColumns, tabula.ShapeColumn{Relation: `"public"."items"`, Name: "removed", Type: typeID(Timestamptz()).Qualified()})
}

func TestTypedAdvisoryOverloads(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[lockFlag]{Name: "entries"})
	big, a, b := Input("key", Int8()), Input("first", Int4()), Input("second", Int4())
	for _, mode := range []AdvisoryMode{Exclusive, Shared} {
		for _, wait := range []LockWait{Wait, Try} {
			locks := []AdvisoryLock{
				AdvisoryXactLock(mode, wait, big.Expr()),
				AdvisoryXactLockPair(mode, wait, a.Expr(), b.Expr()),
			}
			for i, lock := range locks {
				name := "pg_advisory_xact_lock"
				if wait == Try {
					name = "pg_try_advisory_xact_lock"
				}
				if mode == Shared {
					name += "_shared"
				}
				args := `"pg_catalog"."int8"`
				if i == 1 {
					args = `"pg_catalog"."int4", "pg_catalog"."int4"`
				}
				sig := `"pg_catalog"."` + name + `"(` + args + `)`
				p := DefineAdvisoryLock(view, fmt.Sprintf("lock_%d_%d_%d", mode, wait, i), lock)
				meta := p.query.shape.shape
				require.Equal(t, tabula.EffectRead|tabula.EffectAdvisoryLock, meta.Effects)
				require.Equal(t, []tabula.DefinedPrivilege{{Function: sig, Privilege: "EXECUTE"}}, meta.Privileges)
				require.Len(t, meta.Inputs, i+1)
				require.Contains(t, p.query.shape.compiled.SQL, `"`+name+`"(CAST($1 AS "pg_catalog".`)
				require.Equal(t, wait == Wait, strings.Contains(p.query.shape.compiled.SQL, " FROM "))
			}
		}
	}
	domain := tabula.CatalogType[int64]("public", "key", nil)
	nullable := tabula.CatalogType[int64]("pg_catalog", "int8", func(v int64) any { return v })
	for _, lock := range []AdvisoryLock{
		{}, AdvisoryXactLock(0, Try, big.Expr()), AdvisoryXactLock(Shared, NoWait, big.Expr()),
		AdvisoryXactLock(Shared, Wait, Input("key", domain).Expr()), AdvisoryXactLock(Shared, Wait, Input("key", nullable).Expr()),
	} {
		_, err := TryDefineAdvisoryLock(view, "invalid", lock)
		require.Error(t, err)
	}
}
