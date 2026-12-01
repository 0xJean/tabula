package plan

import (
	"testing"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

func TestTableSelectionOrderAndOwnership(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	table := tabula.DefinePlanSource(reg, tabula.TableSpec[layoutItem, int64]{Name: "public.items", RelationScope: tabula.ByRLS()})
	labelType := tabula.CatalogType[layoutLabel]("pg_catalog", "text", nil)
	layout := MapTable(table, ColumnType("note", labelType), ColumnType("label", labelType))
	src := layout.As("i")
	id := MappedColumn[int64](layout, "id").On(src.Rel())
	note := MappedColumn[layoutLabel](layout, "note").On(src.Rel())
	arg := Input("id", Int8())
	rest := []RowColumn{id.Column()}
	selection := SelectColumns(note.Column(), rest...)
	rest[0] = note.Column()
	query := Select().Where(Eq(id.Expr(), arg.Expr())).WithList(ReadListSpec{ExactCount: true})
	p := DefineTableRead(src, "notes", selection, query)
	require.Equal(t, []int{2, 0}, p.indexes)
	d := table.Definition()
	require.Empty(t, d.Privileges)
	require.Empty(t, reg.DefinedViews())
	require.Equal(t, `SELECT "_tabula_0"."note" AS "note", "_tabula_0"."id" AS "id" FROM "public"."items" AS "_tabula_0" WHERE ("_tabula_0"."id" OPERATOR(pg_catalog.=) CAST($1 AS "pg_catalog"."int8"))`, d.Statements["notes.rls.data"])
	shape := d.StatementShapes["notes.rls.data"]
	require.Equal(t, []tabula.ShapeField{{Name: "note", Type: typeID(labelType).Qualified(), Nullable: true}, {Name: "id", Type: typeID(Int8()).Qualified()}}, shape.Result)
	require.Contains(t, shape.Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"id", "note"}})
	require.Equal(t, []string{`"public"."items"`}, shape.ForceRLS)
	require.True(t, shape.Inputs[0].Secret)
	count := d.StatementShapes["notes.rls.list.count"]
	require.False(t, count.Inputs[0].Secret)
	require.Contains(t, count.Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"id"}})

	other := layout.As("i")
	for _, sel := range []TableSelection{{}, SelectColumns(RowColumn{}), SelectColumns(id.Column(), id.Column()),
		SelectColumns(MappedColumn[int64](layout, "id").On(other.Rel()).Column()),
		SelectColumns(FieldOf(src.Rel(), "note", tabula.CatalogType[layoutLabel]("pg_catalog", "varchar", nil)).Column()),
	} {
		plan, err := TryDefineTableRead(src, "invalid", sel, query)
		require.Error(t, err)
		require.Nil(t, plan)
		require.Panics(t, func() { DefineTableRead(src, "invalid", sel, query) })
	}
	plan, err := TryDefineTableRead(src, "notes", SelectAll(), query)
	require.Error(t, err)
	require.Nil(t, plan)
	_, err = TryDefineTableRead(RowSource[layoutItem, struct{}]{}, "invalid", SelectAll(), query)
	require.Error(t, err)
	plan, err = TryDefineTableRead(src, "overflow", SelectAll(), Select().Where(Eq(id.Expr(), arg.Expr())).WithList(ReadListSpec{ExactCount: true, Budget: 1}))
	require.Error(t, err)
	require.Nil(t, plan)
	plan, err = TryDefineTableRead(src, "missing_key", SelectColumns(note.Column()), Select().Where(Eq(id.Expr(), arg.Expr())).WithList(ReadListSpec{
		Orders: []RowOrder{{Name: "by_id", Terms: []RowTerm{Asc(id)}}},
		Pages:  RowPages{Keyset: true, MaxLimit: 10},
	}))
	require.ErrorContains(t, err, "must be projected")
	require.Nil(t, plan)
	require.Equal(t, d, table.Definition())

	// An explicitly typed field on an unmapped layout must agree with previously registered shapes.
	raw := MapTable(table).As("j")
	_, err = TryDefineTableRead(raw, "drift", SelectColumns(FieldOf(raw.Rel(), "note", tabula.CatalogType[layoutLabel]("public", "label", nil)).Column()), Select())
	require.ErrorContains(t, err, "conflicting PostgreSQL types")
	require.Equal(t, d, table.Definition())
	_, err = TryDefineTableRead(raw, "explicit", SelectColumns(FieldOf(raw.Rel(), "label", labelType).Column()), Select())
	require.NoError(t, err)
}

func TestTableLayoutExactPointerDefaultAndModifier(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{DefaultTypes: []tabula.TypeDefault{
		tabula.TypeMapping(tabula.CatalogType[*layoutLabel]("public", "nullable_label", nil)),
		tabula.TypeMapping(tabula.CatalogType[layoutLabel]("public", "label", nil)),
		tabula.TypeMapping(Varchar(8)),
	}})
	table := tabula.DefinePlanSource(reg, tabula.TableSpec[layoutItem, int64]{Name: "public.items", RelationScope: tabula.Global()})
	layout := MapTable(table)
	src := layout.As("i")
	require.Equal(t, "nullable_label", typeID(MappedColumn[*layoutLabel](layout, "note").kind).Name)
	require.Equal(t, "label", typeID(MappedColumn[layoutLabel](layout, "label").kind).Name)
	require.Panics(t, func() { MappedColumn[layoutLabel](layout, "note") })
	plain := tabula.CatalogType[string]("pg_catalog", "varchar", nil)
	DefineTableRead(src, "labels", SelectColumns(FieldOf(src.Rel(), "extra", plain).Column()), Select())
	cols := table.Definition().StatementShapes["labels.global.data"].PhysicalColumns
	require.Len(t, cols, 1)
	require.EqualValues(t, 12, *cols[0].TypeMod)
	_, err := TryDefineTableRead(src, "bad_length", SelectColumns(FieldOf(src.Rel(), "extra", Varchar(4)).Column()), Select())
	require.Error(t, err)
}

func TestMappedSecretInputWithoutSourceColumn(t *testing.T) {
	label := tabula.CatalogType[layoutLabel]("pg_catalog", "text", nil)
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{DefaultTypes: []tabula.TypeDefault{tabula.TypeMapping(label)}})
	tab := tabula.DefinePlanSource(reg, tabula.TableSpec[layoutItem, int64]{Name: "public.items", RelationScope: tabula.Global()})
	l := MapTable(tab)
	src := l.As("i")
	arg := MappedColumn[layoutLabel](l, "note").Input("value")
	// The secret column supplies only its input metadata. Reading label
	// requires a grant for label and redacts the private comparison value.
	field := MappedColumn[layoutLabel](l, "label").On(src.Rel())
	DefineTableRead(src, "search", SelectColumns(field.Column()), Select().Where(Eq(field.Expr(), arg.Expr())))
	shape := tab.Definition().StatementShapes["search.global.data"]
	require.Contains(t, shape.Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"label"}})
	require.True(t, shape.Inputs[0].Secret)
	type publicRow struct {
		Label layoutLabel `db:"label"`
	}
	out := tabula.DefineView(reg, tabula.ViewSpec[publicRow]{Name: "entries"})
	DefineRead(out, "echo", Select(Project(Output(out, "label", label), arg.Expr())).From(src))
	shape = out.Definition().StatementShapes["echo.global.data"]
	require.True(t, shape.Inputs[0].Secret)
	require.Empty(t, shape.Privileges)
	require.Equal(t, []string{`"public"."items"`}, shape.AnyColumnSelect)
}
