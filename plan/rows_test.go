package plan

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

type rowPlanItem struct {
	ID      int64        `db:"id,key"`
	Scope   customTenant `db:"scope_id,scope"`
	Label   *string      `db:"label,secret"`
	Rank    int32        `db:"rank"`
	Code    string       `db:"code,once"`
	Version int32        `db:"revision,version"`
	Removed bool         `db:"removed,deleted"`
}

type rowPlanResult struct {
	ID   int64 `db:"id"`
	Rank int32 `db:"rank"`
}

type rowPlanSession struct {
	fakeSession
	authority tabula.SQLAuthority
	calls     []tabula.AuthorizedSQL
	readOnly  bool
	failure   error
}

func (s *rowPlanSession) ReadOnly() bool { return s.readOnly }
func (s *rowPlanSession) receive(call tabula.AuthorizedStatement, method tabula.CallMethod) error {
	sql, err := s.authority.Open(s, method, call)
	if err != nil {
		return err
	}
	s.calls = append(s.calls, sql)
	return s.failure
}
func (s *rowPlanSession) ScanAuthorized(_ context.Context, call tabula.AuthorizedStatement, dest ...any) error {
	if err := s.receive(call, tabula.CallScan); err != nil {
		return err
	}
	*dest[0].(*int64) = 8
	return nil
}
func (s *rowPlanSession) EachAuthorized(_ context.Context, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	if err := s.receive(call, tabula.CallEach); err != nil {
		return err
	}
	return visit(func(dest ...any) error {
		*dest[0].(*int64), *dest[1].(*int32) = 4, 5
		return nil
	})
}
func (s *rowPlanSession) ExecAuthorized(_ context.Context, call tabula.AuthorizedStatement) (int64, error) {
	return s.execRows, s.receive(call, tabula.CallExec)
}

func scopedRowSource(reg *tabula.Registry[customTenant], spec tabula.TableSpec[rowPlanItem, int64]) (Rel[rowPlanItem], RowSource[rowPlanItem, customTenant]) {
	table := tabula.Define(reg, spec)
	layout := MapTable(table, ColumnType("scope_id", tabula.CatalogType[customTenant]("pg_catalog", "text", nil)))
	src := layout.As("i")
	return src.Rel(), src
}

func TestRowsPlanBindingAndObservation(t *testing.T) {
	tracer := new(fakeTracer)
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{Tracer: tracer})
	rel, src := scopedRowSource(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.items"})
	id, rank := FieldOf(rel, "id", Int8()), FieldOf(rel, "rank", Int4())
	label := FieldOf(rel, "label", Text())
	view := tabula.DefineView(reg, tabula.ViewSpec[rowPlanResult]{Name: "entries"})
	minimum, projected := Input("minimum", Int8()), Input("projected", Int4())
	listSpec := ReadListSpec{
		Optional:   []RowPredicate{{"match", Or(Ge(id.Expr(), minimum.Expr()), Eq(id.Expr(), minimum.Expr()))}, {"label", IsNull(label.Expr())}},
		Orders:     []RowOrder{{"by_id", []RowTerm{Desc(id)}}},
		Pages:      RowPages{Unpaged: true, Offset: true, Keyset: true, MaxLimit: 10, MaxOffset: 20},
		ExactCount: true,
	}
	project := []Projection{Project(Output(view, "id", Int8()), id.Expr()), Project(Output(view, "rank", Int4()), projected.Expr())}
	q := Select(project...).From(src).AllowUnscoped().WithList(listSpec)
	p := DefineRead(view, "search", q)
	def := view.Definition()
	// 2 scopes * (1 fixed data + 4 filter combinations * (4 page forms + 1 count)) = 2 * 21 = 42
	require.Len(t, def.StatementShapes, 2*(1+4*(4+1)))
	key := "search.scoped.list.data.sort.by_id.offset.where.match+label"
	count := "search.scoped.list.count.where.match+label"
	require.Equal(t, "search", def.StatementQueries[key])
	require.Equal(t, []tabula.ShapeInput{
		{Name: "scope", Type: typeID(Text()).Qualified(), Scope: true, Secret: true},
		{Name: "@2:minimum", Type: typeID(Int8()).Qualified(), Secret: true},
		{Name: "@3:projected", Type: typeID(Int4()).Qualified(), Secret: true},
		{Name: "@4:@limit", Type: typeID(Int8()).Qualified(), Secret: true},
		{Name: "@5:@offset", Type: typeID(Int8()).Qualified(), Secret: true},
	}, def.StatementShapes[key].Inputs)
	require.Len(t, def.StatementShapes[count].Inputs, 2)
	require.NotContains(t, def.Statements[count], "ORDER BY")
	require.NotContains(t, def.Statements[count], "$3")
	require.Contains(t, def.StatementShapes[key].Privileges, tabula.DefinedPrivilege{Table: `"public"."items"`, Privilege: "SELECT", Columns: []string{"id", "label", "removed", "scope_id"}})
	require.NotContains(t, def.Statements[key], `"rank" >`)
	require.Contains(t, def.Statements[key], `CAST($3 AS "pg_catalog"."int4") AS "rank"`)

	s := &rowPlanSession{fakeSession: fakeSession{tenant: "first"}, authority: reg.SQLAuthority()}
	b := p.Bind(s)
	ctx := t.Context()
	choice := RowChoice{Filters: []string{"label", "match"}, Order: "by_id", Page: OffsetPage, Limit: 5, Offset: 2}
	bindings := []Binding{BindValue(minimum, 1), BindValue(projected, 3)}
	rows, total, err := b.List(ctx, choice, bindings...)
	require.NoError(t, err)
	require.Equal(t, []rowPlanResult{{4, 5}}, rows)
	require.EqualValues(t, 8, total)
	require.Len(t, s.calls, 2)
	require.Equal(t, []any{customTenant("first"), int64(1)}, s.calls[0].Args)
	require.Equal(t, []any{customTenant("first"), int64(1), int32(3), int64(5), int64(2)}, s.calls[1].Args)
	require.Equal(t, "entries."+key, s.calls[1].Key)
	require.Equal(t, "entries."+count, tracer.spans[0].info.Key)
	require.Equal(t, s.calls[1].Key, tracer.spans[1].info.Key)

	other := DefineRead(view, "other", q)
	boundary, err := p.Cursor("by_id", At(id, 4))
	require.NoError(t, err)
	next := RowChoice{Order: "by_id", Page: AfterPage, Limit: 1, After: boundary}
	_, _, err = other.Bind(s).List(ctx, next, BindValue(projected, 2))
	require.ErrorContains(t, err, "different plan")
	_, err = p.Cursor("by_id", At(rank, 4))
	require.Error(t, err)
	_, err = p.Cursor("by_id", NullAt(id))
	require.Error(t, err)
	for _, c := range []RowChoice{
		{Order: "by_id", Page: AfterPage, Limit: 1}, {Order: "by_id", Page: FirstPage, Limit: 11},
		{Order: "by_id", Page: OffsetPage, Limit: 2, Offset: 21}, {Order: "by_id", Page: RowPage(99)},
		{Order: "by_id", Filters: []string{"unknown"}}, {Order: "by_id", Filters: []string{"label", "label"}},
		{Order: "by_id.offset"}, {Order: "by_id", After: boundary},
	} {
		_, _, err = b.List(ctx, c, BindValue(projected, 2))
		require.Error(t, err)
	}
	for _, args := range [][]Binding{nil, {BindValue(minimum, 1)}, {BindValue(projected, 1), BindValue(Input("minimum", Int8()), 1)},
		{BindValue(projected, 1), BindValue(minimum, 1), BindValue(minimum, 2)}} {
		_, _, err = b.List(ctx, choice, args...)
		require.Error(t, err)
	}
	require.Len(t, s.calls, 2)
	_, err = b.Page(ctx, next, BindValue(projected, 3))
	require.NoError(t, err)
	require.Equal(t, []any{customTenant("first"), int64(4), int32(3), int64(1)}, s.calls[2].Args)
	s.unscoped = true
	_, err = b.Count(ctx, nil)
	require.NoError(t, err)
	require.Contains(t, s.calls[3].Key, ".unscoped.")
	require.Empty(t, s.calls[3].Args)
	s.failure = errors.New("driver error")
	_, _, err = b.List(ctx, choice, bindings...)
	require.ErrorIs(t, err, s.failure)
	require.Len(t, s.calls, 5)
	_, err = p.Bind(&fakeSession{}).Count(ctx, nil)
	require.ErrorIs(t, err, tabula.ErrStatementAuthority)
}

func TestRowsPlanBudgetAndGrouping(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	rel, src := scopedRowSource(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.items"})
	id, rank := FieldOf(rel, "id", Int8()), FieldOf(rel, "rank", Int4())
	type summary struct {
		Rank int32  `db:"rank"`
		Sum  *int64 `db:"sum"`
	}
	view := tabula.DefineView(reg, tabula.ViewSpec[summary]{Name: "entries"})
	cols := []Projection{Project(Output(view, "rank", Int4()), rank.Expr()), Project(Output(view, "sum", Int8()), SumOf(rank.Expr(), Int8()))}
	_, err := TryDefineRead(view, "grouped", Select(cols...).From(src))
	require.ErrorContains(t, err, "ungrouped")
	var optional []RowPredicate
	for i := range 8 {
		optional = append(optional, RowPredicate{fmt.Sprintf("option_%d", i), IsNull(id.Expr())})
	}
	listSpec := ReadListSpec{Optional: optional, ExactCount: true}
	_, err = TryDefineRead(view, "grouped", Select(cols...).From(src).GroupBy(rank.Column()).WithList(listSpec))
	require.ErrorContains(t, err, "exceeds 256 shapes")
	require.ErrorContains(t, err, "filter.option_1=on")
	require.Empty(t, view.Definition().Statements)
	listSpec.Optional = nil
	_, err = TryDefineRead(view, "grouped", Select(cols...).From(src).GroupBy(rank.Column()).WithList(listSpec))
	require.NoError(t, err)
	d := view.Definition()
	require.Contains(t, d.Statements["grouped.scoped.list.count"], "GROUP BY")
	require.Contains(t, d.Statements["grouped.scoped.list.data"], `pg_catalog.sum("_tabula_0"."rank")`)
	require.True(t, d.StatementShapes["grouped.scoped.list.data"].Result[1].Nullable)
	listSpec.Orders = []RowOrder{{"id", []RowTerm{Asc(id)}}}
	_, err = TryDefineRead(view, "invalid", Select(cols...).From(src).GroupBy(rank.Column()).WithList(listSpec))
	require.ErrorContains(t, err, "ungrouped")
	_, err = TryDefineRead(view, "invalid", Select(cols...).From(src).GroupBy(rank.Column()).Where(Eq(CountOf(id.Expr()), CountAll())))
	require.ErrorContains(t, err, "aggregate outside")
}

func TestRowsPlanBooleanPredicates(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	rel, src := scopedRowSource(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.items"})
	view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	id := FieldOf(rel, "id", Int8())
	col := Project(Output(view, "id", Int8()), id.Expr())
	flag := Input("enabled", Bool()).Expr()
	text := tabula.CatalogType[bool]("pg_catalog", "text", nil)
	other := Input("flag", text).Expr()
	for _, pred := range []Pred{other, Or(flag, other), Not(other), And(flag, Or(flag, Not(other))), And(flag, other)} {
		_, err := TryDefineRead(view, "invalid", Select(col).From(src).Where(pred))
		require.ErrorContains(t, err, "pg_catalog.bool")
		_, err = TryDefineRead(view, "invalid", Select(col).From(src).WithList(ReadListSpec{Optional: []RowPredicate{{"flag", pred}}}))
		require.ErrorContains(t, err, "pg_catalog.bool")
	}
	require.Empty(t, view.Definition().StatementShapes)
	DefineRead(view, "valid", Select(col).From(src).Where(Not(flag)))
	require.Contains(t, view.Definition().Statements["valid.scoped.data"], "(NOT ")
	require.Panics(t, func() {
		table := tabula.Define(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.notes"})
		MapTable(table, ColumnType("scope_id", tabula.CatalogType[customTenant]("pg_catalog", "text", nil)), ColumnType("removed", text))
	})
}

func TestRowsMutationRestrictions(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{Deny: tabula.DenyUnscopedWrites})
	rel, src := scopedRowSource(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.items", WriteMode: tabula.WriteUpdateOnly, UpdateColumns: []string{"rank", "revision"}})
	key, rank := FieldOf(rel, "id", Int8()), FieldOf(rel, "rank", Int4())
	version := FieldOf(rel, "revision", Int4())
	input, minimum, expected := Input("rank", Int4()), Input("minimum", Int8()), Input("expected", Int4())
	ver := ExpectVersion(version, expected)
	baseUpdate := UpdateOf(src).Where(Ge(key.Expr(), minimum.Expr())).AllowUnscoped().Version(ver)
	update := func(a RowAssignment) error {
		_, err := TryDefineWrite(src, "set_rank", baseUpdate.Sets(RowSet{"rank", []RowAssignment{a}}))
		return err
	}
	code, group := FieldOf(rel, "code", Text()), FieldOf(rel, "scope_id", tabula.CatalogType[customTenant]("pg_catalog", "text", nil))
	for _, a := range []RowAssignment{
		Assign(key, minimum.Expr()), Assign(group, group.Expr()), Assign(code, code.Expr()), Assign(version, input.Expr()),
		Assign(FieldOf(rel, "removed", Bool()), Input("removed", Bool()).Expr()), {},
	} {
		require.ErrorIs(t, update(a), tabula.ErrOperationDenied)
	}
	set := RowSet{"rank", []RowAssignment{Assign(rank, input.Expr())}}
	_, err := TryDefineWrite(src, "no_version", UpdateOf(src).Where(Ge(key.Expr(), minimum.Expr())).AllowUnscoped().Sets(set))
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	_, err = TryDefineWrite(src, "no_where", UpdateOf(src).Version(ver).Sets(set))
	require.ErrorContains(t, err, "fixed predicate")
	_, err = TryDefineWrite(src, "remove", DeleteFrom(src).Where(Ge(key.Expr(), minimum.Expr())).AllowUnscoped().Version(ver))
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	p := DefineWrite(src, "set_rank", baseUpdate.Sets(set))
	sh := tableDef(reg, "public.items").StatementShapes["set_rank.scoped.set.rank"]
	require.Contains(t, sh.Privileges, tabula.DefinedPrivilege{Table: src.rel.table.SQL(), Privilege: "UPDATE", Columns: []string{"rank", "revision"}})
	require.Contains(t, sh.Privileges, tabula.DefinedPrivilege{Table: src.rel.table.SQL(), Privilege: "SELECT", Columns: []string{"id", "removed", "revision", "scope_id"}})
	s := &rowPlanSession{authority: reg.SQLAuthority(), readOnly: true}
	args := []Binding{BindValue(expected, 3), BindValue(input, 2), BindValue(minimum, 1)}
	b := p.Bind(s)
	_, err = b.ExecFor(t.Context(), WriteChoice{Set: "rank"}, args...)
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	s.unscoped, s.readOnly = true, false
	_, err = b.ExecFor(t.Context(), WriteChoice{Set: "rank"}, args...)
	require.ErrorIs(t, err, tabula.ErrCapabilityDenied)
	s.unscoped = false
	_, err = b.Exec(t.Context(), args...)
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	_, err = b.ExecFor(t.Context(), WriteChoice{Set: "other"}, args...)
	require.Error(t, err)
	require.Empty(t, s.calls)
	s.execRows = 11
	n, err := b.ExecFor(t.Context(), WriteChoice{Set: "rank"}, args...)
	require.NoError(t, err)
	require.EqualValues(t, 11, n)
	require.Equal(t, []any{customTenant(""), int32(2), int64(1), int32(3)}, s.calls[0].Args)

	for _, spec := range []tabula.TableSpec[rowPlanItem, int64]{
		{Name: "public.jobs", WriteMode: tabula.WriteInsertOnly}, {Name: "public.jobs", ReadOnly: true},
	} {
		_, src := scopedRowSource(reg, spec)
		_, err := TryDefineWrite(src, "change", UpdateOf(src).Sets(set))
		if spec.ReadOnly {
			require.ErrorIs(t, err, tabula.ErrReadOnly)
		} else {
			require.ErrorIs(t, err, tabula.ErrOperationDenied)
			view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "notes"})
			_, err = TryDefineRead(view, "read", Select(Project(Output(view, "id", Int8()), CountAll())).From(src))
			require.ErrorIs(t, err, tabula.ErrOperationDenied)
		}
	}
}

func TestRowsSourceStatusAndTypes(t *testing.T) {
	type state string
	type entry struct {
		ID     int64 `db:"id,key"`
		Status state `db:"status,deleted"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	for _, alive := range []any{nil, state("active")} {
		tab := tabula.Define(reg, tabula.TableSpec[entry, int64]{Name: "public.items", RelationScope: tabula.Global(),
			SoftDelete: &tabula.SoftDelete{DeletedValue: state("closed"), AliveValue: alive}})
		kind := tabula.CatalogType[state]("pg_catalog", "text", func(v state) any { return string(v) })
		require.Panics(t, func() { MapTable(tab) })
		src := MapTable(tab, ColumnType("status", kind)).As("i")
		id := FieldOf(src.Rel(), "id", Int8())
		view := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
		p := DefineRead(view, "status", Select(Project(Output(view, "id", Int8()), id.Expr())).From(src).WithList(ReadListSpec{ExactCount: true}))
		s := &rowPlanSession{authority: reg.SQLAuthority()}
		_, err := p.Bind(s).Count(t.Context(), nil)
		require.NoError(t, err)
		q := s.calls[0]
		require.NotContains(t, q.Query, "closed")
		require.NotContains(t, q.Query, "active")
		if alive == nil {
			require.Contains(t, q.Query, "OPERATOR(pg_catalog.<>) CAST($1 AS ")
			require.Equal(t, []any{"closed"}, q.Args)
		} else {
			require.Contains(t, q.Query, "OPERATOR(pg_catalog.=) CAST($1 AS ")
			require.Equal(t, []any{"active"}, q.Args)
		}
	}
}

func TestRowsPlanRegistrationOrder(t *testing.T) {
	build := func(reverse bool) tabula.ViewDefinition {
		reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
		rel, src := scopedRowSource(reg, tabula.TableSpec[rowPlanItem, int64]{Name: "public.items"})
		out := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
		id := FieldOf(rel, "id", Int8())
		slot := Input("id", Int8())
		listSpec := ReadListSpec{
			Optional:   []RowPredicate{{Name: "id", When: Eq(id.Expr(), slot.Expr())}},
			Orders:     []RowOrder{{"later", []RowTerm{Desc(id)}}, {"earlier", []RowTerm{Asc(id)}}},
			Pages:      RowPages{Offset: true, Keyset: true, MaxLimit: 20},
			ExactCount: true,
		}
		names := []string{"read_items", "read_entries"}
		if reverse {
			names[0], names[1] = names[1], names[0]
			listSpec.Orders[0], listSpec.Orders[1] = listSpec.Orders[1], listSpec.Orders[0]
		}
		for _, name := range names {
			DefineRead(out, name, Select(Project(Output(out, "id", Int8()), id.Expr())).From(src).AllowUnscoped().WithList(listSpec))
		}
		return out.Definition()
	}
	require.Equal(t, build(false), build(true))
}

func TestRowsMutationTargetModifier(t *testing.T) {
	type entry struct {
		ID    int64  `db:"id,key"`
		Label string `db:"label"`
	}
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	tab := tabula.Define(reg, tabula.TableSpec[entry, int64]{Name: "public.items", RelationScope: tabula.Global()})
	src := MapTable(tab, ColumnType("label", Varchar(4))).As("i")
	rel := src.Rel()
	label := FieldOf(rel, "label", Varchar(4))
	other := FieldOf(rel, "label", Varchar(5))
	id := FieldOf(rel, "id", Int8())
	base := UpdateOf(src).Where(Eq(id.Expr(), Input("id", Int8()).Expr()))
	set := func(value Expr[string]) RowSet {
		return RowSet{Name: "label", Assignments: []RowAssignment{Assign(label, value)}}
	}
	_, err := TryDefineWrite(src, "conflict", base.Sets(set(other.Expr())))
	require.Error(t, err)
	DefineWrite(src, "change", base.Sets(set(Input("next", Varchar(4)).Expr())))
	shape := tab.Definition().StatementShapes["change.global.set.label"]
	require.Contains(t, shape.PhysicalColumns, tabula.ShapeColumn{Relation: src.rel.table.SQL(), Name: "label", Type: typeID(Varchar(4)).Qualified(), TypeMod: new(int32(8))})
	require.Contains(t, shape.Privileges, tabula.DefinedPrivilege{Table: src.rel.table.SQL(), Privilege: "SELECT", Columns: []string{"id"}})
}
