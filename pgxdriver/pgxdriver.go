// Package pgxdriver integrates github.com/jackc/pgx/v5 with tabula:
// PostgreSQL array column converters, role-bound transaction Runners, guarded
// Sessions, savepoints, binary COPY, and read-only Direct pools.
package pgxdriver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/txcore"
)

// Type aliases expose txcore's driver-neutral policy and option types directly
// from pgxdriver.
type (
	UnscopedMode       = txcore.UnscopedMode
	Timeouts           = txcore.Timeouts
	ScopePolicy[S any] = txcore.ScopePolicy[S]
	RunnerOptions      = txcore.RunnerOptions
	RunOptions[S any]  = txcore.RunOptions[pgx.TxOptions, *Session[S]]
	Shared[S any]      = txcore.Shared[S, *Session[S]]
)

// Unscoped mode constants.
const (
	UnscopedDenied    = txcore.UnscopedDenied
	UnscopedReadOnly  = txcore.UnscopedReadOnly
	UnscopedReadWrite = txcore.UnscopedReadWrite
)

// NoScopePolicy returns an empty ScopePolicy for applications that do not use
// row-level scoping.
func NoScopePolicy() ScopePolicy[struct{}] { return txcore.NoScopePolicy() }

var (
	_ tabula.Session[struct{}]          = (*Session[struct{}])(nil)
	_ tabula.Session[struct{}]          = (*RawSession[struct{}])(nil)
	_ tabula.AuthorizedSession          = (*Session[struct{}])(nil)
	_ tabula.AuthorizedSession          = (*RawSession[struct{}])(nil)
	_ tabula.OperationSession[struct{}] = (*Session[struct{}])(nil)
	_ tabula.OperationSession[struct{}] = (*RawSession[struct{}])(nil)
)

var driverHooks = txcore.DriverHooks{
	Prefix: "pgxdriver",
	CheckRawArgs: func(args []any) error {
		for _, arg := range args {
			if _, ok := arg.(pgx.QueryRewriter); ok {
				return fmt.Errorf("%w: statement policy requires positional bind values", tabula.ErrForbiddenStatement)
			}
		}
		return nil
	},
	CheckAuthorizedArgs: authorizedBindArgs,
}

func authorizedBindArgs(args []any) error {
	for _, arg := range args {
		switch arg.(type) {
		case pgx.QueryRewriter, pgx.QueryExecMode, pgx.QueryResultFormats, pgx.QueryResultFormatsByOID:
			return tabula.ErrStatementAuthority
		}
	}
	return nil
}

// ArrayColumn selects pgx's native one-dimensional array codec. Its type map
// handles built-in and named Go slices, including pointer elements that
// distinguish a SQL NULL from the scalar's zero value.
func ArrayColumn(ft reflect.Type) (func(any) any, error) {
	if ft.Kind() != reflect.Slice {
		return nil, fmt.Errorf("array option requires a slice type, got %s", ft)
	}
	elem := ft.Elem()
	if elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}
	switch elem.Kind() {
	case reflect.Bool, reflect.String, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint32, reflect.Float32, reflect.Float64:
		return func(p any) any { return p }, nil
	default:
		return nil, fmt.Errorf("unsupported array element type %s", ft.Elem())
	}
}

// SetLocalConfig sets a PostgreSQL transaction-local GUC via set_config(..., true).
func SetLocalConfig(ctx context.Context, tx pgx.Tx, key, value string) error {
	return txcore.SetLocalConfig(ctx, "pgxdriver", pgxTx{tx}, key, value)
}

// SetLocalRole switches the PostgreSQL role for the duration of tx.
func SetLocalRole(ctx context.Context, tx pgx.Tx, role string) error {
	return txcore.SetLocalRole(ctx, "pgxdriver", pgxTx{tx}, role)
}

type pgxRows struct{ pgx.Rows }

func (r pgxRows) Close() error {
	r.Rows.Close()
	return nil
}

type pgxQueryer struct {
	db interface {
		QueryRow(context.Context, string, ...any) pgx.Row
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}
}

func (q pgxQueryer) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	err := q.db.QueryRow(ctx, query, args...).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}

func (q pgxQueryer) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	rows, err := q.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgxRows{rows}, nil
}

type pgxTx struct{ tx pgx.Tx }

func (t pgxTx) QueryRowScan(ctx context.Context, query string, args []any, dest ...any) error {
	err := t.tx.QueryRow(ctx, query, args...).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return sql.ErrNoRows
	}
	return err
}

func (t pgxTx) Query(ctx context.Context, query string, args []any) (txcore.Rows, error) {
	rows, err := t.tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgxRows{rows}, nil
}

func (t pgxTx) Exec(ctx context.Context, query string, args []any) (int64, error) {
	tag, err := t.tx.Exec(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (t pgxTx) Commit(ctx context.Context) error   { return t.tx.Commit(ctx) }
func (t pgxTx) Rollback(ctx context.Context) error { return t.tx.Rollback(ctx) }

type pgxBeginner struct{ pool *pgxpool.Pool }

func (b pgxBeginner) BeginTx(ctx context.Context, opts pgx.TxOptions) (txcore.Tx, error) {
	tx, err := b.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return pgxTx{tx}, nil
}

func (pgxBeginner) IsReadOnly(opts pgx.TxOptions) bool { return opts.AccessMode == pgx.ReadOnly }
func (pgxBeginner) ReadOnlyOptions() pgx.TxOptions     { return pgx.TxOptions{AccessMode: pgx.ReadOnly} }

// Session implements tabula.Session[S] over one pgx.Tx without exposing the raw
// transaction.
type Session[S any] struct {
	*txcore.Session[S]
}

func wrapSession[S any](core *txcore.Session[S]) *Session[S] {
	s := &Session[S]{Session: core}
	core.SealOwner(s)
	return s
}

// WithinOperation delegates to the embedded txcore.Session with nil-receiver safety.
func (s *Session[S]) WithinOperation(ctx context.Context, fn func(context.Context, tabula.Session[S]) error) error {
	if s == nil || s.Session == nil {
		return tabula.ErrSessionClosed
	}
	return s.Session.WithinOperation(ctx, fn)
}

// Savepoint runs fn inside a nested pgx transaction (PostgreSQL SAVEPOINT).
// The child *Session[S] receives a fresh instance-bound SessionProof and is
// closed when Savepoint returns.
func (s *Session[S]) Savepoint(ctx context.Context, fn func(context.Context, *Session[S]) error) error {
	if err := s.CheckContext(ctx); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("pgxdriver.Savepoint: callback is required")
	}
	return s.SavepointNested(ctx, func(ctx context.Context) (txcore.Tx, error) {
		nested, err := s.Tx().(pgxTx).tx.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return pgxTx{nested}, nil
	}, func(ctx context.Context, childCore *txcore.Session[S]) error {
		return fn(ctx, wrapSession(childCore))
	})
}

// NewSession wraps an existing pgx.Tx with scope and policy as an unsealed
// migration handle. Keyed registries require a Runner or keyed DirectPool.
func NewSession[S any](tx pgx.Tx, scope S, policy ScopePolicy[S]) *Session[S] {
	if tx == nil {
		panic("pgxdriver.NewSession: tx is required")
	}
	core := txcore.NewSession(pgxTx{tx}, scope, policy, driverHooks, func(c *txcore.Session[S]) tabula.Session[S] {
		return wrapSession(c)
	})
	return wrapSession(core)
}

// RawSession wraps a *Session[S] with explicit raw pgx.Tx escape access. It is
// constructed only when RunnerOptions.ExposeTx is true via Runner.WithinRaw.
type RawSession[S any] struct {
	*txcore.RawSession[S]
	sess *Session[S]
}

// Tx returns the underlying pgx.Tx. Only available on *RawSession[S].
func (s *RawSession[S]) Tx() pgx.Tx {
	if s == nil || s.sess == nil || s.sess.Tx() == nil {
		return nil
	}
	return s.sess.Tx().(pgxTx).tx
}

// Session returns the underlying guarded *Session[S].
func (s *RawSession[S]) Session() *Session[S] {
	if s == nil {
		return nil
	}
	return s.sess
}

// WithinOperation delegates to the guarded session handle.
func (s *RawSession[S]) WithinOperation(ctx context.Context, fn func(context.Context, tabula.Session[S]) error) error {
	if s == nil || s.RawSession == nil {
		return tabula.ErrSessionClosed
	}
	return s.RawSession.WithinOperation(ctx, fn)
}

// Savepoint runs fn inside a nested pgx transaction (PostgreSQL SAVEPOINT).
func (s *RawSession[S]) Savepoint(ctx context.Context, fn func(context.Context, *Session[S]) error) error {
	if s == nil || s.sess == nil {
		return tabula.ErrSessionClosed
	}
	return s.sess.Savepoint(ctx, fn)
}

// Runner opens role-bound, guarded PostgreSQL transactions on a *pgxpool.Pool
// and binds them to Session[S] handles.
type Runner[S any] struct {
	*txcore.Runner[S, pgx.TxOptions, *Session[S], *RawSession[S]]
}

// NewRunner validates policy and opts and creates a guarded Runner backed by pool.
func NewRunner[S any](pool *pgxpool.Pool, policy ScopePolicy[S], opts RunnerOptions) (*Runner[S], error) {
	if pool == nil {
		return nil, errors.New("pgxdriver.NewRunner: pool is required")
	}
	core, err := txcore.NewRunner(
		pgxBeginner{pool},
		driverHooks,
		policy,
		opts,
		wrapSession[S],
		func(raw *txcore.RawSession[S], sess *Session[S]) *RawSession[S] {
			return &RawSession[S]{RawSession: raw, sess: sess}
		},
	)
	if err != nil {
		return nil, err
	}
	return &Runner[S]{Runner: core}, nil
}

// WithinTxOptions runs fn inside a transaction started with txOpts.
func (r *Runner[S]) WithinTxOptions(ctx context.Context, scope S, txOpts pgx.TxOptions, fn func(context.Context, *Session[S]) error) error {
	return r.WithinWith(ctx, scope, RunOptions[S]{TxOptions: txOpts}, fn)
}

// WithinRaw runs fn with a *RawSession[S] exposing Tx() pgx.Tx.
func (r *Runner[S]) WithinRaw(ctx context.Context, scope S, fn func(context.Context, *RawSession[S]) error) error {
	return r.WithinRawTxOptions(ctx, scope, pgx.TxOptions{}, fn)
}

// WithinRawTxOptions runs fn with a *RawSession[S] under explicit pgx.TxOptions.
func (r *Runner[S]) WithinRawTxOptions(ctx context.Context, scope S, txOpts pgx.TxOptions, fn func(context.Context, *RawSession[S]) error) error {
	return r.WithinRawWith(ctx, scope, txOpts, fn)
}

// WithinSharedOptions is WithinShared with explicit pgx.TxOptions.
func (r *Runner[S]) WithinSharedOptions(ctx context.Context, txOpts pgx.TxOptions, fn func(context.Context, *Shared[S]) error) error {
	return r.WithinSharedWith(ctx, txOpts, fn)
}
