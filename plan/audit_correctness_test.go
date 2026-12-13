package plan

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

func TestAuditItem7_CountAndExistsRejectNestedRowLock(t *testing.T) {
	type item struct {
		ID   int64  `db:"id,key"`
		Code string `db:"code"`
	}
	type outRow struct {
		ID int64 `db:"id"`
	}

	newSetup := func() (*tabula.Registry[struct{}], *tabula.Table[item, int64, struct{}], *tabula.View[outRow, struct{}]) {
		reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
		tbl := tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{
			Name:          "public.items",
			RelationScope: tabula.Global(),
		})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_ids"})
		return reg, tbl, out
	}

	t.Run("derived table with row lock rejects ExactCount", func(t *testing.T) {
		_, tbl, out := newSetup()
		layout := MapTable(tbl)
		inner := layout.As("inner_i")
		innerID := MappedColumn[int64](layout, "id").On(inner.Rel())
		expID := Export("id", innerID.Expr())
		lockedInner := Select(expID.Project()).From(inner).Lock(ForRows(ForUpdate, inner.Rel(), SkipLocked))
		der := Derived("d", lockedInner)
		derID := expID.From(der)
		query := Select(Project(Output(out, "id", Int8()), derID)).From(der).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{AscExpr(derID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 10},
			ExactCount: true,
		})
		_, err := TryDefineRead(out, "locked_derived_count", query)
		require.Error(t, err)
	})

	t.Run("derived table with row lock rejects WithExists", func(t *testing.T) {
		_, tbl, out := newSetup()
		layout := MapTable(tbl)
		inner := layout.As("inner_i")
		innerID := MappedColumn[int64](layout, "id").On(inner.Rel())
		expID := Export("id", innerID.Expr())
		lockedInner := Select(expID.Project()).From(inner).Lock(ForRows(ForUpdate, inner.Rel(), SkipLocked))
		der := Derived("d", lockedInner)
		derID := expID.From(der)
		query := Select(Project(Output(out, "id", Int8()), derID)).From(der).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{AscExpr(derID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 10},
			WithExists: true,
		})
		_, err := TryDefineRead(out, "locked_derived_exists", query)
		require.Error(t, err)
	})

	t.Run("CTE with row lock rejects ExactCount", func(t *testing.T) {
		_, tbl, out := newSetup()
		layout := MapTable(tbl)
		inner := layout.As("inner_i")
		innerID := MappedColumn[int64](layout, "id").On(inner.Rel())
		expID := Export("id", innerID.Expr())
		lockedCTE := CTE("locked", Select(expID.Project()).From(inner).Lock(ForRows(ForUpdate, inner.Rel(), SkipLocked)), Materialized)
		ref := lockedCTE.As("l")
		cteID := expID.From(ref)
		query := Select(Project(Output(out, "id", Int8()), cteID)).With(lockedCTE).From(ref).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{AscExpr(cteID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 10},
			ExactCount: true,
		})
		_, err := TryDefineRead(out, "locked_cte_count", query)
		require.Error(t, err)
	})

	t.Run("WHERE EXISTS subquery with row lock rejects ExactCount and TryDefineExists", func(t *testing.T) {
		_, tbl, out := newSetup()
		layout := MapTable(tbl)
		outer := layout.As("o")
		outerID := MappedColumn[int64](layout, "id").On(outer.Rel())
		sub := layout.As("s")
		subID := MappedColumn[int64](layout, "id").On(sub.Rel())
		lockedSub := Select(Export("id", subID.Expr()).Project()).From(sub).Where(Eq(subID.Expr(), Outer(outerID.Expr()))).Lock(ForRows(ForUpdate, sub.Rel(), SkipLocked))

		query := Select(Project(Output(out, "id", Int8()), outerID.Expr())).From(outer).Where(ExistsQuery(lockedSub)).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{Asc(outerID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 10},
			ExactCount: true,
		})
		_, err := TryDefineRead(out, "locked_subquery_count", query)
		require.Error(t, err)

		_, err = TryDefineExists(outer, "locked_exists_plan", RowFilter{Where: ExistsQuery(lockedSub)})
		require.Error(t, err)
	})
}

func TestAuditItem14_CrossTableListWithExactCountAndOptionalSubquery(t *testing.T) {
	type groupScope string
	scopePGType := tabula.CatalogType("pg_catalog", "text", func(s groupScope) any { return string(s) })
	type item struct {
		ID      int64      `db:"id,key"`
		Code    string     `db:"code"`
		GroupID groupScope `db:"group_id,scope"`
	}
	type note struct {
		ID      int64      `db:"id,key"`
		ItemID  int64      `db:"item_id"`
		GroupID groupScope `db:"group_id,scope"`
	}
	type itemGlobal struct {
		ID   int64  `db:"id,key"`
		Code string `db:"code"`
	}
	type outRow struct {
		ID        int64  `db:"id"`
		NoteCount *int64 `db:"note_count"`
	}

	t.Run("global second table in projection subquery with ExactCount", func(t *testing.T) {
		reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
		items := tabula.DefinePlanSource(reg, tabula.TableSpec[itemGlobal, int64]{
			Name:          "public.items",
			RelationScope: tabula.Global(),
		})
		type globalNote struct {
			ID     int64 `db:"id,key"`
			ItemID int64 `db:"item_id"`
		}
		notes := tabula.DefinePlanSource(reg, tabula.TableSpec[globalNote, int64]{
			Name:          "public.notes",
			RelationScope: tabula.Global(),
		})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "global_cross_summary"})

		iLayout := MapTable(items)
		nLayout := MapTable(notes)
		iSrc := iLayout.As("i")
		nSrc := nLayout.As("n")
		iID := MappedColumn[int64](iLayout, "id").On(iSrc.Rel())
		nItemID := MappedColumn[int64](nLayout, "item_id").On(nSrc.Rel())

		sub := SelectValue(CountAll()).From(nSrc).Where(Eq(nItemID.Expr(), Outer(iID.Expr())))
		noteCount := ScalarSubquery(sub)

		query := Select(
			Project(Output(out, "id", Int8()), iID.Expr()),
			Project(Output(out, "note_count", Int8()), noteCount),
		).From(iSrc).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{Asc(iID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 20},
			ExactCount: true,
			WithExists: true,
		})
		_, err := TryDefineRead(out, "global_cross_exact_count", query)
		require.NoError(t, err)
	})

	t.Run("projection subquery on second table with ExactCount and WithExists", func(t *testing.T) {
		reg := tabula.NewRegistry(tabula.RegistryConfig[groupScope]{
			ScopeID: func(s groupScope) any { return string(s) },
		})
		items := tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{
			Name:          "public.items",
			RelationScope: tabula.ByScopeColumn(),
		})
		notes := tabula.DefinePlanSource(reg, tabula.TableSpec[note, int64]{
			Name:          "public.notes",
			RelationScope: tabula.ByScopeColumn(),
		})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "item_summary"})

		iLayout := MapTable(items, ColumnType("group_id", scopePGType))
		nLayout := MapTable(notes, ColumnType("group_id", scopePGType))
		iSrc := iLayout.As("i")
		nSrc := nLayout.As("n")
		iID := MappedColumn[int64](iLayout, "id").On(iSrc.Rel())
		nItemID := MappedColumn[int64](nLayout, "item_id").On(nSrc.Rel())

		sub := SelectValue(CountAll()).From(nSrc).Where(Eq(nItemID.Expr(), Outer(iID.Expr())))
		noteCount := ScalarSubquery(sub)

		query := Select(
			Project(Output(out, "id", Int8()), iID.Expr()),
			Project(Output(out, "note_count", Int8()), noteCount),
		).From(iSrc).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{Asc(iID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 20},
			ExactCount: true,
			WithExists: true,
		})
		_, err := TryDefineRead(out, "cross_table_exact_count", query)
		require.NoError(t, err)
	})

	t.Run("global outer table with scoped projection subquery and parameter in ExactCount", func(t *testing.T) {
		reg := tabula.NewRegistry(tabula.RegistryConfig[groupScope]{
			ScopeID: func(s groupScope) any { return string(s) },
		})
		items := tabula.DefinePlanSource(reg, tabula.TableSpec[itemGlobal, int64]{
			Name:          "public.items",
			RelationScope: tabula.Global(),
		})
		notes := tabula.DefinePlanSource(reg, tabula.TableSpec[note, int64]{
			Name:          "public.notes",
			RelationScope: tabula.ByScopeColumn(),
		})
		out := tabula.DefineView(reg, tabula.ViewSpec[outRow]{Name: "global_item_summary"})

		iLayout := MapTable(items)
		nLayout := MapTable(notes, ColumnType("group_id", scopePGType))
		iSrc := iLayout.As("i")
		nSrc := nLayout.As("n")
		iID := MappedColumn[int64](iLayout, "id").On(iSrc.Rel())
		iCode := MappedColumn[string](iLayout, "code").On(iSrc.Rel())
		nItemID := MappedColumn[int64](nLayout, "item_id").On(nSrc.Rel())
		codeIn := Input("code", Text())

		sub := SelectValue(CountAll()).From(nSrc).Where(Eq(nItemID.Expr(), Outer(iID.Expr())))
		noteCount := ScalarSubquery(sub)

		query := Select(
			Project(Output(out, "id", Int8()), iID.Expr()),
			Project(Output(out, "note_count", Int8()), noteCount),
		).From(iSrc).Where(Eq(iCode.Expr(), codeIn.Expr())).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{Asc(iID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 20},
			ExactCount: true,
		})
		_, err := TryDefineRead(out, "global_with_scoped_sub", query)
		require.NoError(t, err)
		countSQL := out.Definition().Statements["global_with_scoped_sub.scoped.list.count"]
		require.Contains(t, countSQL, "$1")
		require.NotContains(t, countSQL, "$2")
	})

	t.Run("optional filter referencing second scoped table", func(t *testing.T) {
		reg := tabula.NewRegistry(tabula.RegistryConfig[groupScope]{
			ScopeID: func(s groupScope) any { return string(s) },
		})
		items := tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{
			Name:          "public.items",
			RelationScope: tabula.ByScopeColumn(),
		})
		notes := tabula.DefinePlanSource(reg, tabula.TableSpec[note, int64]{
			Name:          "public.notes",
			RelationScope: tabula.ByScopeColumn(),
		})
		out := tabula.DefineView(reg, tabula.ViewSpec[struct {
			ID int64 `db:"id"`
		}]{Name: "filtered_items"})

		iLayout := MapTable(items, ColumnType("group_id", scopePGType))
		nLayout := MapTable(notes, ColumnType("group_id", scopePGType))
		iSrc := iLayout.As("i")
		nSrc := nLayout.As("n")
		iID := MappedColumn[int64](iLayout, "id").On(iSrc.Rel())
		nItemID := MappedColumn[int64](nLayout, "item_id").On(nSrc.Rel())
		hasNotes := ExistsQuery(Select(Export("item_id", nItemID.Expr()).Project()).From(nSrc).Where(Eq(nItemID.Expr(), Outer(iID.Expr()))))

		query := Select(Project(Output(out, "id", Int8()), iID.Expr())).From(iSrc).WithList(ReadListSpec{
			Orders:     []RowOrder{{Name: "id", Terms: []RowTerm{Asc(iID)}}},
			Pages:      RowPages{Offset: true, MaxLimit: 20},
			Optional:   []RowPredicate{{Name: "has_notes", When: hasNotes}},
			ExactCount: true,
		})
		_, err := TryDefineRead(out, "optional_note_filter", query)
		require.NoError(t, err)
	})
}
