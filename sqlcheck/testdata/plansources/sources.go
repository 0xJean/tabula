package plansources

import (
	"context"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/plan"
)

type item struct {
	ID   int64 `db:"id,key"`
	Rank int32 `db:"rank"`
}

var reg = tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
var items, _ = tabula.TryDefinePlanSource(reg, tabula.TableSpec[item, int64]{Name: "public.items", RelationScope: tabula.ByRLS()})
var groups = tabula.DefinePlanSource(reg, tabula.TableSpec[item, int64]{Name: "public.groups", AllowDelete: true, RelationScope: tabula.Global()})
var itemLayout = plan.MapTable(items)
var groupLayout = plan.MapTable(groups)
var i = itemLayout.As("i")
var g = groupLayout.As("g")
var id = plan.Input("id", plan.Int8())
var rank = plan.Input("rank", plan.Int4())
var itemID = plan.MappedColumn[int64](itemLayout, "id").On(i.Rel())
var itemRank = plan.MappedColumn[int32](itemLayout, "rank").On(i.Rel())
var groupID = plan.MappedColumn[int64](groupLayout, "id").On(g.Rel())
var change = plan.DefineWrite(i, "change", plan.UpdateOf(i).Where(plan.Eq(itemID.Expr(), id.Expr())).Sets(
	plan.RowSet{Name: "rank", Assignments: []plan.RowAssignment{plan.Assign(itemRank, rank.Expr())}}))
var remove = plan.DefineWrite(g, "remove", plan.DeleteFrom(g).Where(plan.Eq(groupID.Expr(), id.Expr())))

func use(ctx context.Context, s tabula.Session[struct{}]) {
	_, _ = change.Bind(s).ExecFor(ctx, plan.WriteChoice{Set: "rank"}, plan.BindValue(id, 1), plan.BindValue(rank, 2))
	_, _ = remove.Bind(s).Exec(ctx, plan.BindValue(id, 1))
}

// Definitions supplies the physical sources for the inventory round trip.
func Definitions() []tabula.Definition { return reg.Defined() }
