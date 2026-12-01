// Package rowplans exercises source inventory for typed plan declarations and executions.
package rowplans

import (
	"context"

	tb "github.com/0xJean/tabula"
	tplan "github.com/0xJean/tabula/plan"
)

type item struct {
	ID   int64 `db:"id,key"`
	Rank int32 `db:"rank"`
}

type result struct {
	ID int64 `db:"id"`
}

var reg = tb.NewRegistry(tb.RegistryConfig[struct{}]{})
var table = tb.Define(reg, tb.TableSpec[item, int64]{Name: "public.items", RelationScope: tb.Global(), AllowDelete: true})
var out = tb.DefineView(reg, tb.ViewSpec[result]{Name: "entries"})
var layout = tplan.MapTable(table)
var src = layout.As("i")
var id = tplan.MappedColumn[int64](layout, "id").On(src.Rel())
var rank = tplan.MappedColumn[int32](layout, "rank").On(src.Rel())
var value = tplan.Input("rank", tplan.Int4())
var predicate = tplan.Ge(rank.Expr(), value.Expr())
var plan = tplan.DefineRead(out, "items_by_rank",
	tplan.Select(tplan.Project(tplan.Output(out, "id", tplan.Int8()), id.Expr())).
		From(src).Where(predicate).
		WithList(tplan.ReadListSpec{
			ExactCount: true, WithExists: true,
			Orders: []tplan.RowOrder{{Name: "forward", Terms: []tplan.RowTerm{tplan.Asc(id)}}, {Name: "reverse", Terms: []tplan.RowTerm{tplan.Desc(id)}}},
		}))
var change, _ = tplan.TryDefineWrite(src, "change_rank",
	tplan.UpdateOf(src).Where(predicate).Sets(tplan.RowSet{
		Name: "rank", Assignments: []tplan.RowAssignment{tplan.Assign(rank, value.Expr())},
	}))
var remove = tplan.DefineWrite(src, "remove_items", tplan.DeleteFrom(src).Where(predicate))

// Definitions returns the matching snapshot inputs.
func Definitions() ([]tb.Definition, []tb.ViewDefinition) { return reg.Defined(), reg.DefinedViews() }

func use(ctx context.Context, s tb.Session[struct{}], indirect *tplan.BoundReadPlan[result, struct{}]) {
	bound := plan.Bind(s)
	_, _, _ = bound.List(ctx, tplan.RowChoice{Order: "forward"}, tplan.BindValue(value, 1))
	_, _ = (*tplan.BoundReadPlan[result, struct{}]).Count(bound, ctx, nil, tplan.BindValue(value, 1))
	_, _ = bound.Exists(ctx, nil, tplan.BindValue(value, 1))
	_, _ = indirect.Page(ctx, tplan.RowChoice{}, tplan.BindValue(value, 1))
	_, _ = change.Bind(s).ExecFor(ctx, tplan.WriteChoice{Set: "rank"}, tplan.BindValue(value, 2))
	_, _ = remove.Bind(s).Exec(ctx, tplan.BindValue(value, 3))
}
