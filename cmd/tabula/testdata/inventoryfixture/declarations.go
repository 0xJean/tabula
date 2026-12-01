// Package inventoryfixture supplies real descriptors for the inventory CLI test.
package inventoryfixture

import (
	"context"

	"github.com/0xJean/tabula"
)

type projection struct {
	ID int64 `db:"id"`
}

type record struct {
	ID       int64  `db:"id,key"`
	Category string `db:"category"`
}

var defaultOrder = tabula.QueryOrderSpec{
	Default: "id",
	Sorts:   []tabula.QuerySort{{Key: "id", Expr: "id", Column: "id"}},
}

func Registry() *tabula.Registry[struct{}] {
	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tabula.DefineSQLList[projection, tabula.NoArgs](reg, tabula.SQLListSpec{
		Name: "notes.list", Select: "SELECT id FROM notes", Scope: tabula.ScopeGlobal(), MaxLimit: 10, Order: defaultOrder,
	})
	tabula.DefineSQLList[projection, tabula.NoArgs](reg, tabula.SQLListSpec{
		Name: "labels.list", Select: "SELECT id FROM labels", Scope: tabula.ScopeGlobal(), MaxLimit: 10, Order: defaultOrder,
	})
	tabula.DefineSQLList[projection, tabula.NoArgs](reg, tabula.SQLListSpec{
		Name: "notes.list.recent", Select: "SELECT id FROM recent_notes", Scope: tabula.ScopeGlobal(), MaxLimit: 10, Order: defaultOrder,
	})
	tabula.Define(reg, tabula.TableSpec[record, int64]{Name: "records", ReadOnly: true})
	return reg
}

func anyRecord(ctx context.Context, rows *tabula.Rows[record, int64, struct{}]) (bool, error) {
	return rows.Exists(ctx)
}
