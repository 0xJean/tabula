package txcore

import (
	"context"
	"errors"
	"strings"

	"github.com/0xJean/tabula"
)

type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type Queryer interface {
	QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error
	Query(ctx context.Context, query string, args []any) (Rows, error)
}

type Tx interface {
	Queryer
	Exec(ctx context.Context, query string, args []any) (int64, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type Beginner[O any] interface {
	BeginTx(ctx context.Context, opts O) (Tx, error)
	IsReadOnly(opts O) bool
	ReadOnlyOptions() O
}

type DriverHooks struct {
	Prefix              string
	CheckRawArgs        func(args []any) error
	CheckAuthorizedArgs func(args []any) error
}

func WrapReadOnlyErr(err error) error {
	if tabula.SQLState(err) == "25006" {
		return errors.Join(tabula.ErrReadOnly, err)
	}
	return err
}

func QuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
