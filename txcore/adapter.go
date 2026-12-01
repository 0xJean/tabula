// Package txcore provides the shared standard-library-only transaction runner,
// guarded session, savepoint/operation lease, and read-only direct-pool engine
// used by tabula driver packages such as stdsql and pgxdriver.
package txcore

import (
	"context"
	"errors"
	"strings"

	"github.com/0xJean/tabula"
)

// Rows is the driver-neutral streaming cursor contract. *sql.Rows satisfies
// Rows natively without a wrapper.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

// Queryer executes read-only queries against a connection or pool.
// QueryRowScan must map driver-specific no-rows errors to sql.ErrNoRows.
type Queryer interface {
	QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error
	Query(ctx context.Context, query string, args []any) (Rows, error)
}

// Tx is the driver-neutral transaction contract.
type Tx interface {
	Queryer
	Exec(ctx context.Context, query string, args []any) (int64, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// Beginner starts transactions with driver-specific transaction options O.
type Beginner[O any] interface {
	BeginTx(ctx context.Context, opts O) (Tx, error)
	IsReadOnly(opts O) bool
	ReadOnlyOptions() O
}

// DriverHooks supplies driver-specific prefixing and bind-argument validation.
type DriverHooks struct {
	Prefix              string
	CheckRawArgs        func(args []any) error
	CheckAuthorizedArgs func(args []any) error
}

// WrapReadOnlyErr joins tabula.ErrReadOnly when err carries PostgreSQL SQLSTATE 25006.
func WrapReadOnlyErr(err error) error {
	if tabula.SQLState(err) == "25006" {
		return errors.Join(tabula.ErrReadOnly, err)
	}
	return err
}

// QuoteIdent quotes a PostgreSQL identifier with doubled double-quotes.
func QuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
