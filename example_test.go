package tabula_test

import (
	"context"
	"fmt"
	"time"

	"github.com/0xJean/tabula"
)

func ExampleDefine() {
	type item struct {
		ID        int64      `db:"id,key,serial"`
		Code      string     `db:"code"`
		CreatedBy string     `db:"created_by,once"`
		Version   int        `db:"version,version"`
		DeletedAt *time.Time `db:"deleted_at,deleted"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[item, int64]{
		Name:  "public.items",
		Order: "id ASC",
	})

	fmt.Println(tbl.Cols())
	fmt.Println(tbl.Definition().Statements["get"])
	// Output:
	// id, code, created_by, version, deleted_at
	// SELECT id, code, created_by, version, deleted_at FROM public.items WHERE id = $1 AND deleted_at IS NULL
}

func ExampleTable_DefineUpsert() {
	type entry struct {
		Key   string `db:"entry_key,key"`
		Value string `db:"entry_value"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	tbl := tabula.Define(reg, tabula.TableSpec[entry, string]{Name: "public.entries"})
	plan := tbl.DefineUpsert("upsert_entry", tabula.UpsertSpec{
		Conflict: []string{"entry_key"},
		Update:   []string{"entry_value"},
	})

	fmt.Println(plan.SQL())
	// Output:
	// INSERT INTO public.entries (entry_key, entry_value) VALUES ($1, $2) ON CONFLICT (entry_key) DO UPDATE SET entry_value = EXCLUDED.entry_value
}

func ExampleDefineView() {
	type jobPart struct {
		ID   int64  `db:"id"`
		Code string `db:"code"`
	}
	type groupPart struct {
		Name string `db:"name,zero"`
	}
	type summary struct {
		Job   jobPart   `db:"j_"`
		Group groupPart `db:"g_"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	view := tabula.DefineView(reg, tabula.ViewSpec[summary]{Name: "public.job_summary"})

	fmt.Println(view.Cols())
	// Output:
	// j_id, j_code, g_name
}

func ExampleDefineSQL() {
	type row struct {
		ID   int64  `db:"id"`
		Code string `db:"code"`
	}
	type args struct {
		Code string `db:"code"`
	}

	reg := tabula.NewRegistry(tabula.RegistryConfig[struct{}]{})
	q := tabula.DefineSQL[row, args](reg, tabula.SQLSpec{
		Name: "items_by_code",
		SQL:  "SELECT id, code FROM public.items WHERE code = @code ORDER BY id",
	})

	fmt.Println(q.SQL())
	// Output:
	// SELECT id, code FROM public.items WHERE code = $1 ORDER BY id
}

func ExampleRetry() {
	attempts := 0
	err := tabula.Retry(context.Background(), tabula.RetryConfig{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	}, func(context.Context) error {
		attempts++
		if attempts == 1 {
			return tabula.ErrSerialization
		}
		return nil
	})
	fmt.Println(attempts, err)
	// Output:
	// 2 <nil>
}
